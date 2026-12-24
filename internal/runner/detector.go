package runner

import (
	"fmt"

	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/runnerplugin"
)

func DetectRunner(cfg *config.Config) (*PluginRunner, error) {
	return detectRunner(cfg, runnerplugin.ConfigureRequest{})
}

func DetectPoolRunner(cfg *config.Config) (*PluginRunner, error) {
	return detectRunner(cfg, runnerplugin.ConfigureRequest{FilterRetriesByFile: true})
}

func detectRunner(cfg *config.Config, request runnerplugin.ConfigureRequest) (*PluginRunner, error) {
	request.Config = RunnerConfig{
		LocationPrefix:         cfg.LocationPrefix,
		ResultPath:             cfg.ResultPath,
		RetryTestCommand:       cfg.RetryCommand,
		TagFilters:             cfg.TagFilters,
		TestCommand:            cfg.TestCommand,
		TestFileExcludePattern: cfg.TestFileExcludePattern,
		TestFilePattern:        cfg.TestFilePattern,
		SelectorListPath:       cfg.SelectorListPath,
		PersistentRunner:       cfg.PersistentRunner,
	}
	r, err := newBuiltin(cfg.TestRunner, request)
	if err != nil {
		return nil, err
	}
	r.uploadToken = cfg.UploadToken
	r.testProcessEnv = cfg.TestProcessEnv
	return r, nil
}

// mustBuiltin is for the runners that accept every configuration.
func mustBuiltin(name string, r RunnerConfig) *PluginRunner {
	runner, err := newBuiltin(name, runnerplugin.ConfigureRequest{Config: r})
	if err != nil {
		panic(fmt.Sprintf("configuring the %s runner: %v", name, err))
	}
	return runner
}

func NewRspec(r RunnerConfig) *PluginRunner      { return mustBuiltin("rspec", r) }
func NewJest(r RunnerConfig) *PluginRunner       { return mustBuiltin("jest", r) }
func NewVitest(r RunnerConfig) *PluginRunner     { return mustBuiltin("vitest", r) }
func NewCypress(r RunnerConfig) *PluginRunner    { return mustBuiltin("cypress", r) }
func NewPlaywright(r RunnerConfig) *PluginRunner { return mustBuiltin("playwright", r) }
func NewGoTest(r RunnerConfig) *PluginRunner     { return mustBuiltin("gotest", r) }
func NewCucumber(r RunnerConfig) *PluginRunner   { return mustBuiltin("cucumber", r) }
func NewCustom(r RunnerConfig) (*PluginRunner, error) {
	return newBuiltin("custom", runnerplugin.ConfigureRequest{Config: r})
}
func NewPytest(r RunnerConfig) (*PluginRunner, error) {
	return newBuiltin("pytest", runnerplugin.ConfigureRequest{Config: r})
}
