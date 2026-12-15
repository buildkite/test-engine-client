package runner

import "github.com/buildkite/test-engine-client/v3/internal/plan"

type TestRunner interface {
	Run(result *RunResult, testCases []plan.TestCase, retry bool) error
	Name() string
	CommandNameAndArgs(testCases []plan.TestCase, retry bool) (string, []string, error)
	LocationPrefix() string
	SupportedFeatures() SupportedFeatures
	UploadToken() string
	// ResultFormat returns the format identifier for the runner's raw result file
	// (e.g. "rspec-json"), used when uploading results to Test Engine.
	// Returns an empty string if the runner does not support raw result uploads.
	ResultFormat() string
	// ResultFilePath returns the path to the runner's raw result file.
	ResultFilePath() string
}

// MultiProcessRunner is a test runner whose persistent runner can run as
// several processes in one job, each leasing its own tests.
type MultiProcessRunner interface {
	// RunnerProcessEnv returns the environment variables that tell process
	// index of count which one it is.
	RunnerProcessEnv(index, count int) []string
}

type TestTargetDiscoverer interface {
	DiscoverTestTargets() ([]string, error)
}

type ExampleDiscoverer interface {
	GetExamples(files []string) ([]plan.TestCase, error)
}

type TestRunnerWithTargetDiscovery interface {
	TestRunner
	TestTargetDiscoverer
}

var (
	_ TestTargetDiscoverer = (*Custom)(nil)
	_ TestTargetDiscoverer = (*Cucumber)(nil)
	_ TestTargetDiscoverer = (*Cypress)(nil)
	_ TestTargetDiscoverer = (*GoTest)(nil)
	_ TestTargetDiscoverer = (*Jest)(nil)
	_ TestTargetDiscoverer = (*Playwright)(nil)
	_ TestTargetDiscoverer = (*Pytest)(nil)
	_ TestTargetDiscoverer = (*Rspec)(nil)
	_ TestTargetDiscoverer = (*Vitest)(nil)

	_ ExampleDiscoverer = (*Cucumber)(nil)
	_ ExampleDiscoverer = (*Playwright)(nil)
	_ ExampleDiscoverer = (*Pytest)(nil)
	_ ExampleDiscoverer = (*Rspec)(nil)

	_ MultiProcessRunner = (*Pytest)(nil)
)
