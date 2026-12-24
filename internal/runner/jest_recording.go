package runner

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

func recordsJestDependencies(runner TestRunner, cmd *exec.Cmd) bool {
	return runner.Name() == "Jest" && slices.Contains(cmd.Env, "BUILDKITE_TEST_ENGINE_UPLOAD_DEPENDENCIES=1")
}

// Ask Jest to resolve presets, dynamic configs and projects. Never run an
// arbitrary wrapper twice: it may ignore --showConfig and execute the suite.
func addJestRecorderRuntime(cmd *exec.Cmd) {
	args := cmd.Args
	name := filepath.Base(args[0])
	direct := name == "jest" || (name == "npx" && len(args) > 1 && args[1] == "jest")
	hasRuntime := slices.ContainsFunc(args, func(arg string) bool { return arg == "--runtime" || strings.HasPrefix(arg, "--runtime=") })
	if !direct || hasRuntime || slices.Contains(args, "--") {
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
		fmt.Fprintln(os.Stderr, "bktest: install buildkite-test-collector 1.18.0 or later to record Jest dependencies")
		return
	}
	cmd.Args = append(cmd.Args, "--runtime=buildkite-test-collector/jest/runtime")
}

// A previous job's full record must never cover a missing or filtered run.
func setJestRecordDir(cmd *exec.Cmd) string {
	const key = "BUILDKITE_TEST_ENGINE_DEPENDENCY_RECORD_DIR"
	base := os.Getenv(key)
	if base == "" {
		base = "tmp/jest-depmap/records"
	}
	// The recorder creates the directory when it writes its first record.
	dir, err := filepath.Abs(filepath.Join(base, "attempt-"+rand.Text()))
	if err != nil {
		return ""
	}
	cmd.Env = environmentWithOverrides(cmd.Env, map[string]string{key: dir})
	return dir
}
