package runner

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
)

func TestCustom_NewCustom_MissingTestCommand(t *testing.T) {
	{
		_, err := NewCustom(RunnerConfig{
			TestCommand:      "",
			TestFilePattern:  "tests/**/test_*.sh",
			RetryTestCommand: "",
		})

		if err == nil || err.Error() != "test command must be provided for custom runner" {
			t.Errorf("NewCustom() error = %v, want %q", err, "test command must be provided for custom runner")
		}
	}
}

func TestCustom_NewCustom_MissingTestFilePattern(t *testing.T) {
	{
		_, err := NewCustom(RunnerConfig{
			TestCommand:      "bin/test",
			TestFilePattern:  "",
			RetryTestCommand: "",
		})

		if err == nil || err.Error() != "test file pattern must be provided for custom runner" {
			t.Errorf("NewCustom() error = %v, want %q", err, "test file pattern must be provided for custom runner")
		}
	}
}

func TestCustom_NewCustom_SelectorListWithoutTestFilePattern(t *testing.T) {
	// When splitting by a provided selector list, test file discovery is
	// skipped, so an empty TestFilePattern should be allowed.
	_, err := NewCustom(RunnerConfig{
		TestCommand:      "bin/test",
		TestFilePattern:  "",
		SelectorListPath: "selectors.txt",
	})

	if err != nil {
		t.Errorf("NewCustom() error = %v, want nil", err)
	}
}

func TestCustom_DiscoverTestTargets(t *testing.T) {
	changeCwd(t, "./testdata/custom")
	custom, err := NewCustom(RunnerConfig{
		TestCommand:     "bats {{testExamples}}",
		TestFilePattern: "tests/*.bats",
	})

	if err != nil {
		t.Fatalf("Failed to create Custom runner: %v", err)
	}

	got, err := custom.DiscoverTestTargets()
	if err != nil {
		t.Errorf("Custom.DiscoverTestTargets() error = %v", err)
	}

	want := []string{
		"tests/failed_test.bats",
		"tests/flaky_test.bats",
		"tests/happy_test.bats",
	}

	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("Custom.DiscoverTestTargets() diff (-got +want):\n%s", diff)
	}
}

func TestCustom_DiscoverTestTargets_SelectorSplittingFallsBackToFilePatternMatching(t *testing.T) {
	changeCwd(t, "./testdata/custom")
	custom, err := NewCustom(RunnerConfig{
		TestCommand:     "bats {{testExamples}}",
		TestFilePattern: "tests/*.bats",
	})

	if err != nil {
		t.Fatalf("Failed to create Custom runner: %v", err)
	}

	got, err := custom.DiscoverTestTargets()
	if err != nil {
		t.Errorf("Custom.DiscoverTestTargets() error = %v", err)
	}

	want := []string{
		"tests/failed_test.bats",
		"tests/flaky_test.bats",
		"tests/happy_test.bats",
	}

	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("Custom.DiscoverTestTargets() diff (-got +want):\n%s", diff)
	}
}

func TestCustom_CommandNameAndArgs(t *testing.T) {
	testCases := []plan.TestCase{{Path: "tests/test_a.sh"}, {Path: "tests/test_b.sh"}}

	commands := []struct {
		command  string
		wantName string
		wantArgs []string
	}{
		{
			command:  "bin/test -- {{testExamples}}",
			wantName: "bin/test",
			wantArgs: []string{"--", "tests/test_a.sh", "tests/test_b.sh"},
		},
		{
			command:  "rake test TEST_FILES='{{testExamples}}'",
			wantName: "rake",
			wantArgs: []string{"test", "TEST_FILES=tests/test_a.sh tests/test_b.sh"},
		},
	}

	for _, tc := range commands {

		custom, err := NewCustom(RunnerConfig{
			TestCommand:     tc.command,
			TestFilePattern: "tests/**/test_*.sh",
		})

		if err != nil {
			t.Fatalf("Failed to create Custom runner: %v", err)
		}

		gotName, gotArgs, err := custom.CommandNameAndArgs(testCases, false)
		if err != nil {
			t.Errorf("Custom.cmdNameAndArgs(%q, testCases) error = %v", tc.command, err)
		}

		if gotName != tc.wantName {
			t.Errorf("Custom.cmdNameAndArgs(%q, testCases) name = %v, want %v", tc.command, gotName, tc.wantName)
		}

		if diff := cmp.Diff(gotArgs, tc.wantArgs); diff != "" {
			t.Errorf("Custom.cmdNameAndArgs(%q, testCases) args diff (-got +want):\n%s", tc.command, diff)
		}
	}
}

func TestCustom_Run(t *testing.T) {
	changeCwd(t, "./testdata/custom")
	custom, err := NewCustom(RunnerConfig{
		TestCommand:     "bats {{testExamples}}",
		TestFilePattern: "tests/**/*.bats",
	})

	if err != nil {
		t.Fatalf("Failed to create Custom runner: %v", err)
	}

	testCases := []plan.TestCase{
		{Path: "./tests/happy_test.bats"},
	}

	result := NewRunResult([]plan.TestCase{})
	err = custom.Run(result, testCases, false)

	if err != nil {
		t.Errorf("Custom.Run(%v) error = %v", testCases, err)
	}
	if result.Status() != RunStatusUnknown {
		t.Errorf("Custom.Run(%v) RunResult.Status = %v, want %v", testCases, result.Status(), RunStatusUnknown)
	}
}

func TestCustom_Run_TestFailedWithoutResult(t *testing.T) {
	changeCwd(t, "./testdata/custom")
	custom, err := NewCustom(RunnerConfig{
		TestCommand:     "bats {{testExamples}}",
		TestFilePattern: "tests/**/*.bats",
	})

	if err != nil {
		t.Fatalf("Failed to create Custom runner: %v", err)
	}

	testCases := []plan.TestCase{
		{Path: "./tests/failed_test.bats"},
	}
	result := NewRunResult([]plan.TestCase{})
	err = custom.Run(result, testCases, false)

	if result.Status() != RunStatusUnknown {
		t.Errorf("Custom.Run() RunResult.Status = %v, want %v", result.Status(), RunStatusUnknown)
	}

	exitError := new(exec.ExitError)
	assert.ErrorAs(t, err, &exitError)
}

func TestCustom_Run_TestFailedWithXMLResult(t *testing.T) {
	changeCwd(t, "./testdata/custom")
	tmpDir := t.TempDir()

	custom, err := NewCustom(RunnerConfig{
		TestCommand:     fmt.Sprintf("bats --report-formatter junit --output %s {{testExamples}}", tmpDir),
		TestFilePattern: "tests/**/*.bats",
		ResultPath:      filepath.Join(tmpDir, "report.xml"),
	})

	if err != nil {
		t.Fatalf("Failed to create Custom runner: %v", err)
	}

	testCases := []plan.TestCase{
		{Path: "./tests/failed_test.bats"},
	}
	result := NewRunResult([]plan.TestCase{})
	err = custom.Run(result, testCases, false)

	exitError := new(exec.ExitError)
	assert.ErrorAs(t, err, &exitError)

	if result.Status() != RunStatusFailed {
		t.Errorf("Custom.Run() RunResult.Status = %v, want %v", result.Status(), RunStatusFailed)
	}

	if len(result.tests) != 1 {
		t.Errorf("Custom.Run() len(RunResult.tests) = %d, want %d", len(result.tests), 1)
	}
}

func TestCustom_Run_TestFailedWithJSONResult(t *testing.T) {
	changeCwd(t, "./testdata/custom")
	resultPath := filepath.Join(t.TempDir(), "report.json")
	custom, err := NewCustom(RunnerConfig{
		TestCommand:     fmt.Sprintf(`sh -c 'cp test-result.json "$1" && shift && exec bats "$@"' sh %q {{testExamples}}`, resultPath),
		TestFilePattern: "tests/**/*.bats",
		ResultPath:      resultPath,
	})

	if err != nil {
		t.Fatalf("Failed to create Custom runner: %v", err)
	}

	testCases := []plan.TestCase{
		{Path: "./tests/happy_test.bats"},
		{Path: "./tests/failed_test.bats"},
	}
	result := NewRunResult([]plan.TestCase{})
	err = custom.Run(result, testCases, false)

	exitError := new(exec.ExitError)
	assert.ErrorAs(t, err, &exitError)

	if result.Status() != RunStatusFailed {
		t.Errorf("Custom.Run() RunResult.Status = %v, want %v", result.Status(), RunStatusFailed)
	}

	if len(result.tests) != 2 {
		t.Errorf("Custom.Run() len(RunResult.tests) = %d, want %d", len(result.tests), 2)
	}
}

func TestCustom_ResultFormat(t *testing.T) {
	cases := []struct {
		resultPath string
		want       string
	}{
		{"", ""},
		{"results.json", "json"},
		{"results.xml", "junit"},
		{"./path/to/results.xml", "junit"},
	}
	for _, tc := range cases {
		custom, _ := NewCustom(RunnerConfig{
			TestCommand:     "echo",
			TestFilePattern: "*.sh",
			ResultPath:      tc.resultPath,
		})
		if got := custom.ResultFormat(); got != tc.want {
			t.Errorf("ResultFormat(%q) = %q, want %q", tc.resultPath, got, tc.want)
		}
	}
}
