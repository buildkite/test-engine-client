package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/buildkite/test-engine-client/v3/internal/debug"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/runnerplugin"
	"github.com/buildkite/test-engine-client/v3/internal/runners"
	"github.com/urfave/cli/v3"
)

// PluginRunner runs a built-in handler in process. Only the host sees the
// upload token and environment overrides for the supervised test command.
type PluginRunner struct {
	newHandler     func() runnerplugin.Handler
	info           runnerplugin.ConfigureResponse
	uploadToken    string
	testProcessEnv map[string]string
}

func newBuiltin(name string, request runnerplugin.ConfigureRequest) (*PluginRunner, error) {
	newHandler, ok := runners.Builtin[name]
	if !ok {
		return nil, fmt.Errorf("unsupported value for BUILDKITE_TEST_ENGINE_TEST_RUNNER: runner value %q is invalid, possible values are 'rspec', 'jest', 'vitest', 'cypress', 'playwright', 'pytest', 'gotest', 'cucumber', or 'custom'", name)
	}
	info, err := newHandler().Configure(request)
	if err != nil {
		if name == "pytest" {
			return nil, cli.Exit("Error: "+err.Error(), 1)
		}
		return nil, err
	}
	return &PluginRunner{newHandler: newHandler, info: info}, nil
}

type RunnerConfig = runnerplugin.Config
type SupportedFeatures = runnerplugin.Features

func (p *PluginRunner) UploadToken() string                       { return p.uploadToken }
func (p *PluginRunner) testProcessEnvironment() map[string]string { return p.testProcessEnv }
func (p *PluginRunner) LocationPrefix() string                    { return p.info.Config.LocationPrefix }
func (p *PluginRunner) ResultFilePath() string                    { return p.info.Config.ResultPath }
func (p *PluginRunner) Name() string                              { return p.info.Name }
func (p *PluginRunner) ResultFormat() string                      { return p.info.ResultFormat }
func (p *PluginRunner) SupportedFeatures() SupportedFeatures      { return p.info.Features }

func (p *PluginRunner) BatchReportFormat() string {
	if p.info.BatchReportFormat != "" {
		return p.info.BatchReportFormat
	}
	return p.ResultFormat()
}

func (p *PluginRunner) DiscoverTestTargets() ([]string, error) {
	pattern, exclude := p.info.Config.TestFilePattern, p.info.Config.TestFileExcludePattern
	if h, ok := p.newHandler().(runnerplugin.TargetDiscoverer); ok {
		response, err := h.DiscoverTargets(runnerplugin.DiscoverTargetsRequest{Config: p.info.Config})
		if err != nil || response.Pattern == "" {
			return response.Targets, err
		}
		pattern, exclude = response.Pattern, response.ExcludePattern
	}
	debug.Println("Discovering test files with include pattern:", pattern, "exclude pattern:", exclude)
	files, err := discoverTestFiles(pattern, exclude)
	debug.Println("Discovered", len(files), "files")
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no files found with pattern %q and exclude pattern %q", pattern, exclude)
	}
	return files, nil
}

func (p *PluginRunner) GetExamples(files []string) ([]plan.TestCase, error) {
	h, ok := p.newHandler().(runnerplugin.ExampleDiscoverer)
	if !ok {
		return nil, fmt.Errorf("runner %q does not implement example discovery", p.Name())
	}
	response, err := h.DiscoverExamples(runnerplugin.DiscoverExamplesRequest{
		Config: p.info.Config, ResultFormat: p.ResultFormat(), Files: files,
	})
	return response.TestCases, err
}

func (p *PluginRunner) prepareAttempt(tests []plan.TestCase, retry bool) (runnerplugin.PrepareAttemptResponse, error) {
	prepared, err := p.newHandler().PrepareAttempt(runnerplugin.PrepareAttemptRequest{
		Config: p.info.Config, RetryNames: p.info.RetryNames, TestCases: tests, Retry: retry,
	})
	if err == nil && len(prepared.Argv) == 0 {
		return prepared, fmt.Errorf("runner %q prepared an empty command", p.Name())
	}
	return prepared, err
}

func (p *PluginRunner) CommandNameAndArgs(tests []plan.TestCase, retry bool) (string, []string, error) {
	prepared, err := p.prepareAttempt(tests, retry)
	if err != nil {
		return "", []string{}, err
	}
	return prepared.Argv[0], prepared.Argv[1:], nil
}

var ErrClearResultFile = errors.New("failed to remove the previous test report")

func (p *PluginRunner) ClearResultFile(keepSymlink bool) error {
	path := p.ResultFilePath()
	if path == "" || p.BatchReportFormat() == "" {
		return nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			if keepSymlink {
				fmt.Fprintf(os.Stderr, "Buildkite Test Engine Client: Warning: report path %q is a symlink; leaving it in place. Point bktest directly at the report file to avoid stale results.\n", path)
				return nil
			}
		} else if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %q is not a regular file", ErrClearResultFile, path)
		}
		err = os.Remove(path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrClearResultFile, err)
	}
	return nil
}

func (p *PluginRunner) Run(result *RunResult, tests []plan.TestCase, retry bool) error {
	if err := p.ClearResultFile(true); err != nil {
		return err
	}
	prepared, err := p.prepareAttempt(tests, retry)
	if err != nil {
		return fmt.Errorf("failed to build command: %w", err)
	}
	cmd := commandWithEnvironment(p, prepared.Argv[0], prepared.Argv[1:])
	if recordsJestDependencies(p, cmd) {
		addJestRecorderRuntime(cmd)
		dir := setJestRecordDir(cmd)
		defer result.collectJestDependencies(dir, tests, retry, p.info.Config.ResultPath, cmd.Args[1:])
	}
	cmdErr := runPreparedCommand(cmd, prepared.StdoutPath)
	h, ok := p.newHandler().(runnerplugin.AttemptInterpreter)
	if !ok {
		return cmdErr
	}
	request := runnerplugin.InterpretAttemptRequest{
		Config: p.info.Config, ResultFormat: p.ResultFormat(), RetryNames: p.info.RetryNames,
		TestCases: tests, Retry: retry, Error: cmdErr,
	}
	var exitErr *exec.ExitError
	if errors.As(cmdErr, &exitErr) {
		request.ExitCode = exitErr.ExitCode()
	}
	interpreted, err := h.InterpretAttempt(request)
	for _, message := range interpreted.Messages {
		fmt.Println(message)
	}
	for _, test := range interpreted.Tests {
		key := test.Key
		if key == "" {
			key = testIdentifier(test.TestCase)
		}
		result.recordTestResultWithKey(key, test.TestCase, test.Status)
	}
	if interpreted.RunError != nil {
		result.error = interpreted.RunError
	}
	for _, file := range interpreted.ErroredFiles {
		result.recordErroredFile(file)
	}
	if err != nil {
		return err
	}
	// Playwright can leave the other files unrun after a load failure.
	// Finish those files, retaining the first command's failure if they pass.
	if len(interpreted.Rerun) > 0 {
		if err := p.Run(result, interpreted.Rerun, retry); err != nil {
			return err
		}
	}
	if interpreted.FailedTestsMessage != "" && cmdErr == nil && len(result.FailedTests()) > 0 {
		return cli.Exit(interpreted.FailedTestsMessage, 1)
	}
	return cmdErr
}

func runPreparedCommand(cmd *exec.Cmd, stdoutPath string) error {
	if stdoutPath == "" {
		return runAndForwardSignal(cmd)
	}
	file, err := os.Create(stdoutPath)
	if err != nil {
		return err
	}
	defer file.Close()
	return runAndForwardSignalWithOutput(cmd, io.MultiWriter(os.Stdout, file), os.Stderr)
}
