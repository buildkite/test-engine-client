package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Ask Jest to resolve presets, dynamic configs and projects. Never run an
// arbitrary wrapper twice: it may ignore --showConfig and execute the suite.
func configureJestRecording(cmd *exec.Cmd) {
	args := cmd.Args
	for _, arg := range args {
		if arg == "--runtime" || strings.HasPrefix(arg, "--runtime=") {
			return
		}
	}
	name := filepath.Base(args[0])
	direct := name == "jest" || (name == "npx" && len(args) > 1 && args[1] == "jest")
	if !direct || slices.Contains(args, "--") {
		fmt.Fprintln(os.Stderr, "bktest: configure the Jest runtime explicitly for this command to record dependencies")
		return
	}
	// Use the same executable and lookup result as the test run.
	probe := exec.Cmd{
		Path: cmd.Path,
		Err:  cmd.Err,
		Args: append(slices.Clone(args), "--showConfig"),
		Env:  cmd.Env,
	}
	// Config output may contain reporter credentials. Never log it.
	output, err := probe.Output()
	var config struct {
		Configs []struct {
			RootDir string `json:"rootDir"`
			Runtime string `json:"runtime"`
		} `json:"configs"`
	}
	if err != nil || json.Unmarshal(output, &config) != nil || len(config.Configs) == 0 {
		fmt.Fprintln(os.Stderr, "bktest: could not inspect Jest configuration, leaving the runtime unchanged")
		return
	}
	// Older collectors have the OTel runtime but no dependency recorder.
	checkArgs := []string{"-e", `for (const root of process.argv.slice(1)) {
  require.resolve('buildkite-test-collector/jest/runtime', { paths: [root] })
  require.resolve('buildkite-test-collector/jest/dependencyRecorder', { paths: [root] })
}`, "--"}
	// A CLI override applies to every project, even those with a custom runtime.
	for _, project := range config.Configs {
		if project.Runtime != "" || project.RootDir == "" {
			return
		}
		checkArgs = append(checkArgs, project.RootDir)
	}
	check := exec.Command("node", checkArgs...)
	check.Env = cmd.Env
	if check.Run() != nil {
		fmt.Fprintln(os.Stderr, "bktest: install buildkite-test-collector with Jest dependency recording support to record dependencies")
		return
	}
	cmd.Args = append(cmd.Args, "--runtime=buildkite-test-collector/jest/runtime")
}
