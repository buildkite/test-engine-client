// Package runnerplugin defines the operations bktest calls on built-in runners.
//
// bktest owns orchestration: Test Engine requests, plans, retries, muting,
// process supervision and the job's exit status. A plugin owns framework
// knowledge: its defaults, which targets and examples exist, which command
// runs a set of test cases, and what a finished command's exit status and
// report mean. bktest runs the command a plugin prepares itself, so signal
// forwarding and output streaming are the same for every plugin.
package runnerplugin

import "github.com/buildkite/test-engine-client/v3/internal/plan"

// Config is the runner configuration. Configure receives what the user set,
// where an empty value means unset, and returns it with the plugin's defaults
// applied. Every later request carries the returned configuration.
type Config struct {
	TestCommand            string
	RetryTestCommand       string
	TestFilePattern        string
	TestFileExcludePattern string
	ResultPath             string
	LocationPrefix         string
	TagFilters             string
	SelectorListPath       string
	// PersistentRunner is set by `bktest pool run -- <runner>`, where a
	// persistent runner process runs the tests instead of the test command.
	PersistentRunner bool
}

type TestCase = plan.TestCase

const (
	FormatExample  = plan.TestCaseFormatExample
	FormatSelector = plan.TestCaseFormatSelector
)

type TestStatus string

// Test statuses a plugin can report.
const (
	StatusPassed  TestStatus = "passed"
	StatusFailed  TestStatus = "failed"
	StatusSkipped TestStatus = "skipped"
	// StatusNotRun is a test that was expected to run but did not, such as a
	// test skipped because an earlier test in its serial group failed.
	StatusNotRun  TestStatus = "not_run"
	StatusUnknown TestStatus = "unknown"
)

// Features are the bktest features the runner supports.
type Features struct {
	SplitByFile     bool
	SplitByExample  bool
	SplitBySelector bool
	FilterTestFiles bool
	FilterTestByTag bool
	AutoRetry       bool
	Mute            bool
	Skip            bool
}

type ConfigureRequest struct {
	Config Config
	// FilterRetriesByFile asks the default retry command to include the
	// supplied files so a name match needn't search the whole suite.
	FilterRetriesByFile bool
}

type ConfigureResponse struct {
	// Name is shown in bktest's output, such as "RSpec".
	Name string
	// Config is the request's configuration with the plugin's defaults.
	Config   Config
	Features Features
	// ResultFormat is the format bktest uploads the report at the result
	// path with when result uploads are enabled, or empty for none.
	ResultFormat string
	// BatchReportFormat is the format ParseBatchReport reads the report at
	// the result path with, when it differs from ResultFormat.
	BatchReportFormat string
	// BatchFailureExitCode, when set, is the only nonzero command exit
	// that failed tests in a batch report can explain.
	BatchFailureExitCode int
	// RetryNames keeps framework-specific names across attempts without
	// changing the test identity used by the plan or collector.
	RetryNames map[string][]string
}

type DiscoverTargetsRequest struct {
	Config Config
}

// DiscoverTargetsResponse has either the targets, or file patterns that
// bktest finds files with, using its own matcher.
type DiscoverTargetsResponse struct {
	Targets        []string
	Pattern        string
	ExcludePattern string
}

type DiscoverExamplesRequest struct {
	Config       Config
	ResultFormat string
	Files        []string
}

type DiscoverExamplesResponse struct {
	TestCases []TestCase
}

type PrepareAttemptRequest struct {
	Config     Config
	RetryNames map[string][]string
	TestCases  []TestCase
	// Retry is set when the test cases are failed tests being retried.
	Retry bool
}

type PrepareAttemptResponse struct {
	// Argv is the command bktest runs, without a shell.
	Argv []string
	// StdoutPath asks bktest to also write the command's stdout to this
	// file, such as `go test -json` output that is the report.
	StdoutPath string
}

type InterpretAttemptRequest struct {
	Config       Config
	ResultFormat string
	RetryNames   map[string][]string
	TestCases    []TestCase
	Retry        bool
	ExitCode     int
	// Error describes why the command failed, if it did.
	Error error
}

// TestResult is the outcome of one test in an attempt.
type TestResult struct {
	TestCase TestCase
	Status   TestStatus
	// Key identifies the test across attempts. The default is scope, name
	// and path. RSpec uses its example ID because descriptions can repeat.
	Key string
}

// InterpretAttemptResponse reports what happened. bktest decides what to
// retry and how the job ends; the attempt's error stays the command's own.
type InterpretAttemptResponse struct {
	// Messages are printed to bktest's stdout, in order, before the results
	// are recorded.
	Messages []string
	Tests    []TestResult
	// RunError is an error outside the tests, such as a build failure, that
	// retrying the failed tests can't fix. It ends the run with an error.
	RunError error
	// ErroredFiles failed outside their tests, such as files that didn't
	// load. They error the run, but other failed tests are still retried.
	ErroredFiles []string
	// Rerun asks bktest to run these test cases again in the same attempt,
	// such as the files Playwright didn't run because another file failed
	// to load.
	Rerun []TestCase
	// FailedTestsMessage fails the attempt with this message when the
	// command exited 0 but the run has failed tests, as Vitest can.
	FailedTestsMessage string
}

type ParseBatchReportRequest struct {
	// Format is the report's format, such as "rspec-json".
	Format string
	Data   []byte
}

// BatchTest is a test in a pool batch report.
type BatchTest struct {
	TestCase TestCase
	Status   TestStatus
	// Selector is the leased selector the test belongs to, such as its file.
	Selector string
	// Location is the test's file and line, when the report has it.
	Location string
}

// ParseBatchReportResponse contains the results used for pool accounting.
type ParseBatchReportResponse struct {
	Tests []BatchTest
	// ErrorsOutsideTests is set when the report has errors that belong to
	// no test, such as RSpec's errors outside of examples.
	ErrorsOutsideTests bool
	// ErroredFiles are the files that failed outside their tests.
	ErroredFiles []string
	// ErroredFilesStoppedRun is set when the errored files stopped every
	// other test from running, as a Playwright file that fails to load does.
	ErroredFilesStoppedRun bool
	// UnselectedTests is set when the report can include tests the command
	// wasn't asked to run, such as Playwright's setup projects.
	UnselectedTests bool
	// RequireFileResults means a missing file is not evidence of an empty suite.
	RequireFileResults bool
}

// Handler implements the two required operations. The host creates a fresh
// handler for each call and passes any state explicitly.
type Handler interface {
	// Configure applies the plugin's defaults to the configuration and
	// describes the plugin. An error rejects the configuration.
	Configure(ConfigureRequest) (ConfigureResponse, error)
	// PrepareAttempt returns the command that runs the test cases.
	PrepareAttempt(PrepareAttemptRequest) (PrepareAttemptResponse, error)
}

// TargetDiscoverer is implemented by plugins that find their own targets,
// such as Go packages, instead of files that match the file patterns.
type TargetDiscoverer interface {
	DiscoverTargets(DiscoverTargetsRequest) (DiscoverTargetsResponse, error)
}

// ExampleDiscoverer is implemented by plugins that support split by example.
type ExampleDiscoverer interface {
	DiscoverExamples(DiscoverExamplesRequest) (DiscoverExamplesResponse, error)
}

// AttemptInterpreter is implemented by plugins that read a report. Without
// it, only the command's exit status counts and failed tests aren't retried.
type AttemptInterpreter interface {
	InterpretAttempt(InterpretAttemptRequest) (InterpretAttemptResponse, error)
}

// PoolRunner is optional. PoolSupport must work before Configure, including
// during validation when the framework may not be installed.
type PoolRunner interface {
	PoolSupport() PoolSupport
	ParseBatchReport(ParseBatchReportRequest) (ParseBatchReportResponse, error)
	MatchTest(dispatched TestCase, reported BatchTest, retry bool) Match
	MatchesFile(dispatched TestCase, file string) bool
}

// RetryNameRecorder saves names from pool reports for PrepareAttempt.
type RetryNameRecorder interface {
	RecordRetryNames(names map[string][]string, data []byte) error
}
