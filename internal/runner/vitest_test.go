package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/google/go-cmp/cmp"
	"github.com/kballard/go-shellquote"
	"github.com/stretchr/testify/require"
)

func TestNewVitest(t *testing.T) {
	cases := []struct {
		input RunnerConfig
		want  RunnerConfig
	}{
		// default
		{
			input: RunnerConfig{},
			want: RunnerConfig{
				TestCommand:            "npx vitest run {{testExamples}} --reporter=default --reporter=json --outputFile {{resultPath}}",
				TestFilePattern:        "**/{__tests__/**/*,*.spec,*.test}.{ts,js,tsx,jsx}",
				TestFileExcludePattern: "",
				RetryTestCommand:       "npx vitest run --testNamePattern '{{testNamePattern}}' --reporter=default --reporter=json --outputFile {{resultPath}}",
			},
		},
		// custom
		{
			input: RunnerConfig{
				TestCommand:            "yarn vitest run --reporter=json --outputFile {{resultPath}}",
				TestFilePattern:        "src/**/*.spec.ts",
				TestFileExcludePattern: "src/e2e/**/*.spec.ts",
				RetryTestCommand:       "yarn vitest run --testNamePattern '{{testNamePattern}}' --reporter=json --outputFile {{resultPath}}",
			},
			want: RunnerConfig{
				TestCommand:            "yarn vitest run --reporter=json --outputFile {{resultPath}}",
				TestFilePattern:        "src/**/*.spec.ts",
				TestFileExcludePattern: "src/e2e/**/*.spec.ts",
				RetryTestCommand:       "yarn vitest run --testNamePattern '{{testNamePattern}}' --reporter=json --outputFile {{resultPath}}",
			},
		},
	}

	for _, c := range cases {
		got := NewVitest(c.input)
		if diff := cmp.Diff(got.RunnerConfig, c.want, cmp.AllowUnexported(RunnerConfig{})); diff != "" {
			t.Errorf("NewVitest(%v) diff (-got +want):\n%s", c.input, diff)
		}
	}
}

func TestVitestDiscoverTestTargets(t *testing.T) {
	changeCwd(t, "./testdata/vitest")
	vitest := NewVitest(RunnerConfig{})

	got, err := vitest.DiscoverTestTargets()
	if err != nil {
		t.Errorf("Vitest.DiscoverTestTargets() error = %v", err)
	}

	want := []string{
		"failure.spec.js",
		"skipped.spec.js",
		"spells/expelliarmus.spec.js",
		"split/failing_each.spec.ts",
		"split/loop_skip.spec.ts",
		"split/only_skipped.spec.ts",
		"split/shapes.spec.ts",
		"split/top_level.spec.ts",
	}

	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("Vitest.DiscoverTestTargets() diff (-got +want):\n%s", diff)
	}
}

func TestVitestCommandNameAndArgs_WithInterpolationPlaceholder(t *testing.T) {
	testCases := []plan.TestCase{{Path: "src/user.spec.ts"}, {Path: "src/billing.spec.ts"}}
	testCommand := "vitest run {{testExamples}} --reporter=json --outputFile {{resultPath}}"

	vitest := NewVitest(RunnerConfig{
		TestCommand: testCommand,
		ResultPath:  "vitest.json",
	})

	gotName, gotArgs, err := vitest.CommandNameAndArgs(testCases, false)
	if err != nil {
		t.Errorf("CommandNameAndArgs(%v, %q) error = %v", testCases, testCommand, err)
	}

	wantName := "vitest"
	wantArgs := []string{"run", "src/billing.spec.ts", "src/user.spec.ts", "--reporter=json", "--outputFile", "vitest.json"}

	if diff := cmp.Diff(gotName, wantName); diff != "" {
		t.Errorf("CommandNameAndArgs(%v, %q) diff (-got +want):\n%s", testCases, testCommand, diff)
	}
	if diff := cmp.Diff(gotArgs, wantArgs); diff != "" {
		t.Errorf("CommandNameAndArgs(%v, %q) diff (-got +want):\n%s", testCases, testCommand, diff)
	}
}

func TestVitestRetryCommandNameAndArgs_HappyPath(t *testing.T) {
	testCases := []plan.TestCase{
		{Scope: "this", Name: "will fail", Path: "src/user.spec.ts"},
		{Scope: "this", Name: "other one will fail", Path: "src/billing.spec.ts"},
	}
	retryTestCommand := "vitest run --testNamePattern '{{testNamePattern}}' --reporter=json --outputFile {{resultPath}}"

	vitest := NewVitest(RunnerConfig{
		RetryTestCommand: retryTestCommand,
		ResultPath:       "vitest.json",
	})

	gotName, gotArgs, err := vitest.CommandNameAndArgs(testCases, true)
	if err != nil {
		t.Errorf("CommandNameAndArgs(%v, %v) error = %v", testCases, true, err)
	}

	wantName := "vitest"
	wantArgs := []string{"run", "--testNamePattern", "^(this will fail|this other one will fail)$", "--reporter=json", "--outputFile", "vitest.json"}

	if diff := cmp.Diff(gotName, wantName); diff != "" {
		t.Errorf("CommandNameAndArgs(%v, %q) diff (-got +want):\n%s", testCases, retryTestCommand, diff)
	}
	if diff := cmp.Diff(gotArgs, wantArgs); diff != "" {
		t.Errorf("CommandNameAndArgs(%v, %q) diff (-got +want):\n%s", testCases, retryTestCommand, diff)
	}
}

func TestVitestRetryCommandNameAndArgs_WithoutInterpolationPlaceholder(t *testing.T) {
	testCases := []plan.TestCase{{Scope: "this", Name: "will fail", Path: "src/user.spec.ts"}}
	retryTestCommand := "vitest run --reporter=json --outputFile {{resultPath}}"

	vitest := NewVitest(RunnerConfig{
		RetryTestCommand: retryTestCommand,
		ResultPath:       "vitest.json",
	})

	_, _, err := vitest.CommandNameAndArgs(testCases, true)

	want := "couldn't find '{{testNamePattern}}' sentinel in retry command"
	if err == nil || err.Error() != want {
		t.Errorf("CommandNameAndArgs() error = %v, want %v", err, want)
	}
}

func TestVitestCommandNameAndArgs_InvalidTestCommand(t *testing.T) {
	testCases := []plan.TestCase{{Path: "src/user.spec.ts"}}
	testCommand := "vitest run --options '{{testExamples}}"

	vitest := NewVitest(RunnerConfig{TestCommand: testCommand})

	_, _, err := vitest.CommandNameAndArgs(testCases, false)
	if !errors.Is(err, shellquote.UnterminatedSingleQuoteError) {
		t.Errorf("CommandNameAndArgs() error = %v, want %v", err, shellquote.UnterminatedSingleQuoteError)
	}
}

// TestVitestRun is an integration test that requires vitest to be installed in
// the testdata fixture (via `yarn install` in internal/runner/testdata, as CI
// does for the other JS runners).
func TestVitestRun(t *testing.T) {
	changeCwd(t, "./testdata/vitest")

	vitest := NewVitest(RunnerConfig{
		TestCommand: "npx vitest run --reporter=json --outputFile {{resultPath}}",
		ResultPath:  "vitest.json",
	})
	t.Cleanup(func() { os.Remove(vitest.ResultPath) })

	testCases := []plan.TestCase{{Path: "./spells/expelliarmus.spec.js"}}
	result := NewRunResult([]plan.TestCase{})
	if err := vitest.Run(result, testCases, false); err != nil {
		t.Errorf("Vitest.Run(%v) error = %v", testCases, err)
	}
	if len(result.tests) != 1 {
		t.Errorf("Vitest.Run(%v) len(RunResult.tests) = %d, want 1", testCases, len(result.tests))
	}
	if result.Status() != RunStatusPassed {
		t.Errorf("Vitest.Run(%v) RunResult.Status = %v, want %v", testCases, result.Status(), RunStatusPassed)
	}
}

// TestVitestRun_TestSkipped guards the Vitest-specific status mapping: Vitest
// reports skipped/todo tests with status "skipped"/"todo", whereas Jest uses
// "pending". Both must map to TestStatusSkipped.
func TestVitestRun_TestSkipped(t *testing.T) {
	changeCwd(t, "./testdata/vitest")

	vitest := NewVitest(RunnerConfig{
		TestCommand: "npx vitest run --reporter=json --outputFile {{resultPath}}",
		ResultPath:  "vitest.json",
	})
	t.Cleanup(func() { os.Remove(vitest.ResultPath) })

	testCases := []plan.TestCase{{Path: "./skipped.spec.js"}}
	result := NewRunResult([]plan.TestCase{})
	if err := vitest.Run(result, testCases, false); err != nil {
		t.Errorf("Vitest.Run(%v) error = %v", testCases, err)
	}
	if result.Status() != RunStatusPassed {
		t.Errorf("Vitest.Run(%v) RunResult.Status = %v, want %v", testCases, result.Status(), RunStatusPassed)
	}

	skipped := result.tests["this will be skipped/for sure/skipped.spec.js"]
	if skipped.Status != TestStatusSkipped {
		t.Errorf("Vitest.Run(%v) skipped test status = %v, want %v", testCases, skipped.Status, TestStatusSkipped)
	}
	todo := result.tests["this will be skipped/todo yeah/skipped.spec.js"]
	if todo.Status != TestStatusSkipped {
		t.Errorf("Vitest.Run(%v) todo test status = %v, want %v", testCases, todo.Status, TestStatusSkipped)
	}
}

func TestVitestRun_TestFailed(t *testing.T) {
	changeCwd(t, "./testdata/vitest")

	vitest := NewVitest(RunnerConfig{
		TestCommand: "npx vitest run --reporter=json --outputFile {{resultPath}}",
		ResultPath:  "vitest.json",
	})
	t.Cleanup(func() { os.Remove(vitest.ResultPath) })

	testCases := []plan.TestCase{{Path: "./failure.spec.js"}}
	result := NewRunResult([]plan.TestCase{})
	vitest.Run(result, testCases, false)

	wantFailedTests := []plan.TestCase{
		{Scope: "this will fail", Name: "for sure", Path: "failure.spec.js"},
	}
	if result.Status() != RunStatusFailed {
		t.Errorf("Vitest.Run(%v) RunResult.Status = %v, want %v", testCases, result.Status(), RunStatusFailed)
	}
	if diff := cmp.Diff(result.FailedTests(), wantFailedTests); diff != "" {
		t.Errorf("Vitest.Run(%v) RunResult.FailedTests() diff (-got +want):\n%s", testCases, diff)
	}
}

func TestVitestRun_RetryIgnoresSkippedResultsForTestsNotRetried(t *testing.T) {
	workDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd() error = %v", err)
	}

	testFile := filepath.Join(workDir, "multi.spec.js")
	tempDir := t.TempDir()
	firstReportPath := filepath.Join(tempDir, "first.json")
	retryReportPath := filepath.Join(tempDir, "retry.json")
	resultPath := filepath.Join(tempDir, "vitest.json")

	firstReport := fmt.Sprintf(`{
  "testResults": [{
    "name": %q,
    "status": "failed",
    "assertionResults": [
      {"status": "passed", "title": "passes", "ancestorTitles": ["multi"]},
      {"status": "failed", "title": "fails", "ancestorTitles": ["multi"]}
    ]
  }]
}`, testFile)
	retryReport := fmt.Sprintf(`{
  "testResults": [{
    "name": %q,
    "status": "failed",
    "assertionResults": [
      {"status": "skipped", "title": "passes", "ancestorTitles": ["multi"]},
      {"status": "failed", "title": "fails", "ancestorTitles": ["multi"]}
    ]
  }]
}`, testFile)

	if err := os.WriteFile(firstReportPath, []byte(firstReport), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) error = %v", firstReportPath, err)
	}
	if err := os.WriteFile(retryReportPath, []byte(retryReport), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) error = %v", retryReportPath, err)
	}

	vitest := NewVitest(RunnerConfig{
		TestCommand:      shellquote.Join("sh", "-c", `cp "$1" "$2"`, "sh", firstReportPath, "{{resultPath}}"),
		RetryTestCommand: shellquote.Join("sh", "-c", `cp "$1" "$2"`, "sh", retryReportPath, "{{resultPath}}", "{{testNamePattern}}"),
		ResultPath:       resultPath,
	})

	result := NewRunResult([]plan.TestCase{})
	testCases := []plan.TestCase{{Path: "multi.spec.js"}}
	require.ErrorContains(t, vitest.Run(result, testCases, false), "Vitest finished with failed tests")

	failedTests := result.FailedTests()
	wantFailedTests := []plan.TestCase{{Scope: "multi", Name: "fails", Path: "multi.spec.js"}}
	if diff := cmp.Diff(failedTests, wantFailedTests); diff != "" {
		t.Fatalf("Vitest.Run(%v, retry=false) FailedTests() diff (-got +want):\n%s", testCases, diff)
	}

	require.ErrorContains(t, vitest.Run(result, failedTests, true), "Vitest finished with failed tests")

	passedTest := result.tests[testIdentifier(plan.TestCase{Scope: "multi", Name: "passes", Path: "multi.spec.js"})]
	if passedTest.Status != TestStatusPassed {
		t.Errorf("Vitest.Run(%v, retry=true) passed test status = %v, want %v", failedTests, passedTest.Status, TestStatusPassed)
	}
	if passedTest.ExecutionCount != 1 {
		t.Errorf("Vitest.Run(%v, retry=true) passed test execution count = %d, want 1", failedTests, passedTest.ExecutionCount)
	}

	failedTest := result.tests[testIdentifier(plan.TestCase{Scope: "multi", Name: "fails", Path: "multi.spec.js"})]
	if failedTest.Status != TestStatusFailed {
		t.Errorf("Vitest.Run(%v, retry=true) failed test status = %v, want %v", failedTests, failedTest.Status, TestStatusFailed)
	}
	if failedTest.ExecutionCount != 2 {
		t.Errorf("Vitest.Run(%v, retry=true) failed test execution count = %d, want 2", failedTests, failedTest.ExecutionCount)
	}
}

func TestVitestRun_RetryNamePattern(t *testing.T) {
	testFile, err := filepath.Abs("multi.spec.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		ancestors []string
		title     string
		scope     string
		matches   []string
		misses    []string
	}{
		{
			name:      "nested suites with spaces and regex characters",
			ancestors: []string{"outer suite [1]", "inner suite (2)"},
			title:     "works with a+b?", scope: "outer suite [1] inner suite (2)",
			matches: []string{"outer suite [1] inner suite (2) works with a+b?", "outer suite [1] > inner suite (2) > works with a+b?"},
			misses:  []string{"outer > suite [1] > inner > suite (2) > works with a+b?", "outer suite 1 > inner suite 2 > works with ab"},
		},
		{
			name: "no scope", title: "works [1]", matches: []string{"works [1]"},
			misses: []string{" works [1]", " > works [1]", "works 1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			reportPath := filepath.Join(dir, "vitest.json")
			// fullName stays space-separated even when Vitest 5 matches names with " > ".
			report := map[string]any{"testResults": []any{map[string]any{
				"name": testFile, "assertionResults": []any{map[string]any{
					"status": "failed", "title": tc.title, "ancestorTitles": tc.ancestors, "fullName": tc.matches[0],
				}},
			}}}
			data, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(reportPath, data, 0600); err != nil {
				t.Fatal(err)
			}
			vitest := NewVitest(RunnerConfig{TestCommand: "true {{resultPath}}", ResultPath: reportPath})
			result := NewRunResult(nil)
			require.ErrorContains(t, vitest.Run(result, []plan.TestCase{{Path: "multi.spec.js"}}, false), "Vitest finished with failed tests")
			failed := result.FailedTests()
			want := []plan.TestCase{{Scope: tc.scope, Name: tc.title, Path: "multi.spec.js"}}
			if diff := cmp.Diff(want, failed); diff != "" {
				t.Fatalf("collector identities changed (-want +got):\n%s", diff)
			}
			_, args, err := vitest.CommandNameAndArgs(failed, true)
			if err != nil {
				t.Fatal(err)
			}
			pattern := regexp.MustCompile(args[slices.Index(args, "--testNamePattern")+1])
			for _, name := range tc.matches {
				if !pattern.MatchString(name) {
					t.Errorf("pattern %q does not match %q", pattern, name)
				}
				for _, unrelated := range []string{"prefix " + name, name + " suffix"} {
					if pattern.MatchString(unrelated) {
						t.Errorf("pattern %q matches unrelated test %q", pattern, unrelated)
					}
				}
			}
			for _, name := range tc.misses {
				if pattern.MatchString(name) {
					t.Errorf("pattern %q matches unrelated test %q", pattern, name)
				}
			}
		})
	}
}

func TestVitestRun_UnreadableFirstReportPreservesCommandResult(t *testing.T) {
	for _, report := range []string{"missing", "invalid"} {
		for _, exitCode := range []int{0, 7} {
			t.Run(fmt.Sprintf("%s/exit%d", report, exitCode), func(t *testing.T) {
				reportPath := filepath.Join(t.TempDir(), "vitest.json")
				script := `rm -f "$1"`
				if report == "invalid" {
					script = `printf 'invalid JSON' > "$1"`
				}
				script += fmt.Sprintf("; exit %d", exitCode)
				vitest := NewVitest(RunnerConfig{
					TestCommand: shellquote.Join("sh", "-c", script, "sh", "{{resultPath}}"),
					ResultPath:  reportPath,
				})
				result := NewRunResult(nil)
				err := vitest.Run(result, []plan.TestCase{{Path: "multi.spec.js"}}, false)
				if exitCode == 0 {
					require.NoError(t, err)
				} else {
					var exitErr *exec.ExitError
					require.ErrorAs(t, err, &exitErr)
					require.Equal(t, exitCode, exitErr.ExitCode())
				}
				require.Empty(t, result.FailedTests())
			})
		}
	}
}

func TestVitestRun_RetryMustPassToClearFailure(t *testing.T) {
	testFile, err := filepath.Abs("multi.spec.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"skipped", "pending", "todo", "omitted", "passed"} {
		t.Run(status, func(t *testing.T) {
			reportPath := filepath.Join(t.TempDir(), "vitest.json")
			vitest := NewVitest(RunnerConfig{
				TestCommand: "true {{resultPath}}", RetryTestCommand: "true {{resultPath}} {{testNamePattern}}",
				ResultPath: reportPath,
			})
			result := NewRunResult(nil)
			testCase := plan.TestCase{Scope: "suite", Name: "fails", Path: "multi.spec.js"}
			for _, attempt := range []struct {
				status string
				retry  bool
			}{{"failed", false}, {status, true}} {
				assertions := fmt.Sprintf(`[{"status":%q,"title":"fails","ancestorTitles":["suite"]}]`, attempt.status)
				if attempt.status == "omitted" {
					assertions = "[]"
				}
				report := fmt.Sprintf(`{"testResults":[{"name":%q,"assertionResults":%s}]}`, testFile, assertions)
				if err := os.WriteFile(reportPath, []byte(report), 0600); err != nil {
					t.Fatal(err)
				}
				err := vitest.Run(result, []plan.TestCase{testCase}, attempt.retry)
				if attempt.status == "passed" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "Vitest finished with failed tests")
				}
			}
			wantStatus := RunStatusFailed
			wantFailedTests := []plan.TestCase{testCase}
			if status == "passed" {
				wantStatus = RunStatusPassed
				wantFailedTests = nil
			}
			if got := result.Status(); got != wantStatus {
				t.Errorf("retry %s: status = %s, want %s", status, got, wantStatus)
			}
			if diff := cmp.Diff(wantFailedTests, result.FailedTests()); diff != "" {
				t.Errorf("retry %s: FailedTests() diff (-want +got):\n%s", status, diff)
			}
		})
	}
}

func TestVitestGetExamplesAndUnsplitFiles(t *testing.T) {
	changeCwd(t, "./testdata/vitest")

	vitest := NewVitest(RunnerConfig{})
	files := []string{"./split/shapes.spec.ts", "split/top_level.spec.ts", "split/only_skipped.spec.ts", "split/loop_skip.spec.ts"}
	examples, unsplitFiles, err := vitest.GetExamplesAndUnsplitFiles(files)
	if err != nil {
		t.Fatalf("Vitest.GetExamplesAndUnsplitFiles(%v) error = %v", files, err)
	}

	example := func(line int, scope, name string) plan.TestCase {
		path := fmt.Sprintf("split/shapes.spec.ts:%d", line)
		return plan.TestCase{Format: plan.TestCaseFormatExample, Identifier: path, Path: path, Scope: scope, Name: name}
	}
	wantExamples := []plan.TestCase{
		example(5, "shapes nested", "is deep"),
		example(10, "shapes", "row 1"),
		example(15, "shapes", "loop a"),
		example(20, "shapes compares a", "b"),
	}
	if diff := cmp.Diff(examples, wantExamples); diff != "" {
		t.Errorf("Vitest.GetExamplesAndUnsplitFiles(%v) examples diff (-got +want):\n%s", files, diff)
	}

	wantUnsplit := []string{"split/top_level.spec.ts", "split/only_skipped.spec.ts", "split/loop_skip.spec.ts"}
	if diff := cmp.Diff(unsplitFiles, wantUnsplit); diff != "" {
		t.Errorf("Vitest.GetExamplesAndUnsplitFiles(%v) unsplit files diff (-got +want):\n%s", files, diff)
	}
}

// fakeVitest writes an executable named vitest that runs script, and returns a
// test command that invokes it.
func fakeVitest(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vitest")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return path + " run {{testExamples}} --outputFile {{resultPath}}"
}

func captureOutput(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	dir := t.TempDir()
	outFile, err := os.Create(filepath.Join(dir, "stdout"))
	require.NoError(t, err)
	errFile, err := os.Create(filepath.Join(dir, "stderr"))
	require.NoError(t, err)
	origOut, origErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outFile, errFile
	defer func() { os.Stdout, os.Stderr = origOut, origErr }()
	fn()
	outData, err := os.ReadFile(outFile.Name())
	require.NoError(t, err)
	errData, err := os.ReadFile(errFile.Name())
	require.NoError(t, err)
	return string(outData), string(errData)
}

func TestVitestGetExamples_ListFailureRunsFilesWhole(t *testing.T) {
	for _, tc := range []struct {
		name    string
		script  string
		wantErr string
	}{
		{name: "list exits with an error", script: "echo 'Error: broken on import'; exit 1", wantErr: "broken on import"},
		{name: "list writes no test list", script: "echo 'collection failed'", wantErr: "vitest list wrote no test list"},
		{name: "no vitest in the test command", wantErr: "couldn't find vitest in test command"},
		{
			name: "collection pass fails",
			script: `if [ "$1" = run ]; then echo 'Error: globalSetup failed'; exit 1; fi
for arg in "$@"; do case "$arg" in --json=*) json="${arg#--json=}" ;; esac; done
printf '[{"name":"suite > works","file":"%s/a.test.ts","location":{"line":3}}]' "$(pwd -P)" > "$json"`,
			wantErr: "globalSetup failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCommand := "yarn test {{testExamples}}"
			if tc.script != "" {
				testCommand = fakeVitest(t, tc.script)
			}
			vitest := NewVitest(RunnerConfig{TestCommand: testCommand})
			files := []string{"a.test.ts", "b.test.ts"}

			_, _, err := vitest.listExamples(files)
			require.ErrorContains(t, err, tc.wantErr)

			// Planning output on stdout can be a pipeline upload, so the warning must stay off it.
			stdout, stderr := captureOutput(t, func() {
				examples, unsplit, err := vitest.GetExamplesAndUnsplitFiles(files)
				require.NoError(t, err)
				require.Empty(t, examples)
				require.Equal(t, files, unsplit)
			})
			require.Empty(t, stdout)
			require.Contains(t, stderr, "running slow Vitest files whole (2)")
		})
	}
}

func TestVitestGetExamples_RetriesWithoutStaticParseOption(t *testing.T) {
	argsLog := filepath.Join(t.TempDir(), "args.log")
	// Mimics Vitest 3, which rejects --no-static-parse, then lists and collects normally.
	script := fmt.Sprintf(`echo "$@" >> %q
for arg in "$@"; do
  case "$arg" in
    --no-static-parse) echo 'CACError: Unknown option `+"`--staticParse`"+`' >&2; exit 1 ;;
    --json=*) json="${arg#--json=}" ;;
  esac
  [ "$prev" = --outputFile ] && report="$arg"
  prev="$arg"
done
if [ "$1" = run ]; then
  printf '{"testResults":[{"name":"%%s/a.test.ts","assertionResults":[{"location":{"line":3}}]}]}' "$(pwd -P)" > "$report"
else
  printf '[{"name":"suite > works","file":"%%s/a.test.ts","location":{"line":3}}]' "$(pwd -P)" > "$json"
fi`, argsLog)
	vitest := NewVitest(RunnerConfig{TestCommand: fakeVitest(t, script)})

	examples, unsplit, err := vitest.listExamples([]string{"a.test.ts"})
	require.NoError(t, err)
	require.Empty(t, unsplit)
	require.Equal(t, []plan.TestCase{{Format: plan.TestCaseFormatExample, Identifier: "a.test.ts:3", Path: "a.test.ts:3", Scope: "suite", Name: "works"}}, examples)

	data, err := os.ReadFile(argsLog)
	require.NoError(t, err)
	calls := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, calls, 3)
	require.Contains(t, calls[0], "--no-static-parse")
	require.NotContains(t, calls[1], "--no-static-parse")
	require.Contains(t, calls[2], "--testNamePattern=a^")
}

func TestVitestGetExamplesAndUnsplitFiles_SymlinkedCheckout(t *testing.T) {
	target, err := filepath.Abs("./testdata/vitest")
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	changeCwd(t, link)
	// os.Getwd returns the symlinked path only when PWD names it, as a shell sets it.
	t.Setenv("PWD", link)

	examples, unsplit, err := NewVitest(RunnerConfig{}).GetExamplesAndUnsplitFiles([]string{"split/shapes.spec.ts"})
	require.NoError(t, err)
	require.Empty(t, unsplit)
	require.Len(t, examples, 4)

	vitest := NewVitest(RunnerConfig{
		TestCommand: "npx vitest run {{testExamples}} --reporter=json --outputFile {{resultPath}}",
		ResultPath:  filepath.Join(t.TempDir(), "vitest.json"),
	})
	result := NewRunResult(nil)
	require.NoError(t, vitest.Run(result, examples[:1], false))
	var recorded []string
	for id := range result.tests {
		recorded = append(recorded, id)
	}
	require.Equal(t, []string{"shapes nested/is deep/split/shapes.spec.ts"}, recorded)
}

func TestExamplesFromVitestList(t *testing.T) {
	workDir, err := realWorkDir()
	if err != nil {
		t.Fatal(err)
	}
	abs := func(path string) string { return filepath.Join(workDir, path) }
	at := func(line int) *vitestLocation { return &vitestLocation{Line: line} }
	example := func(path, scope, name string) plan.TestCase {
		return plan.TestCase{Format: plan.TestCaseFormatExample, Identifier: path, Path: path, Scope: scope, Name: name}
	}

	for _, tc := range []struct {
		name         string
		files        []string
		entries      []vitestListEntry
		testsPerLine map[string]int
		wantExample  []plan.TestCase
		wantUnsplit  []string
		wantErr      string
	}{
		{
			name:  "maps titles to scope and name",
			files: []string{"a.test.ts"},
			entries: []vitestListEntry{
				{Name: "outer > inner > works", File: abs("a.test.ts"), Location: at(3)},
				{Name: "outer > also works", File: abs("a.test.ts"), Location: at(7)},
			},
			wantExample: []plan.TestCase{
				example("a.test.ts:3", "outer inner", "works"),
				example("a.test.ts:7", "outer", "also works"),
			},
		},
		{
			name:  "keeps one example per line across rows and projects",
			files: []string{"a.test.ts"},
			entries: []vitestListEntry{
				{Name: "suite > row 1", File: abs("a.test.ts"), Location: at(3)},
				{Name: "suite > row 2", File: abs("a.test.ts"), Location: at(3)},
				{Name: "suite > other", File: abs("a.test.ts"), Location: at(9)},
				{Name: "suite > row 1", File: abs("a.test.ts"), Location: at(3)},
				{Name: "suite > other", File: abs("a.test.ts"), Location: at(9)},
			},
			wantExample: []plan.TestCase{
				example("a.test.ts:3", "suite", "row 1"),
				example("a.test.ts:9", "suite", "other"),
			},
		},
		{
			name:  "keeps a file with a top-level test whole",
			files: []string{"a.test.ts", "./b.test.ts"},
			entries: []vitestListEntry{
				{Name: "suite > works", File: abs("a.test.ts"), Location: at(3)},
				{Name: "suite > works", File: abs("b.test.ts"), Location: at(3)},
				{Name: "top level", File: abs("b.test.ts"), Location: at(9)},
			},
			wantExample: []plan.TestCase{example("a.test.ts:3", "suite", "works")},
			wantUnsplit: []string{"./b.test.ts"},
		},
		{
			name:        "keeps a file without listed tests whole",
			files:       []string{"a.test.ts", "skipped.test.ts"},
			entries:     []vitestListEntry{{Name: "suite > works", File: abs("a.test.ts"), Location: at(3)}},
			wantExample: []plan.TestCase{example("a.test.ts:3", "suite", "works")},
			wantUnsplit: []string{"skipped.test.ts"},
		},
		{
			name:  "keeps a file whole when its path also matches another file",
			files: []string{"t/a.test.ts", "b.test.ts"},
			entries: []vitestListEntry{
				{Name: "suite > works", File: abs("t/a.test.ts"), Location: at(3)},
				{Name: "suite > works", File: abs("pkg/T/a.test.ts"), Location: at(3)},
				{Name: "suite > works", File: abs("b.test.ts"), Location: at(3)},
			},
			wantExample: []plan.TestCase{example("b.test.ts:3", "suite", "works")},
			wantUnsplit: []string{"t/a.test.ts"},
		},
		{
			name:  "keeps a file whole when its path matches another requested file",
			files: []string{"t/a.test.ts", "pkg/t/a.test.ts"},
			entries: []vitestListEntry{
				{Name: "suite > works", File: abs("t/a.test.ts"), Location: at(3)},
				{Name: "suite > works", File: abs("pkg/t/a.test.ts"), Location: at(3)},
			},
			wantExample: []plan.TestCase{example("pkg/t/a.test.ts:3", "suite", "works")},
			wantUnsplit: []string{"t/a.test.ts"},
		},
		{
			name:  "keeps a file with a blank describe title whole",
			files: []string{"empty.test.ts", "space.test.ts", "a.test.ts"},
			entries: []vitestListEntry{
				{Name: "suite > works", File: abs("empty.test.ts"), Location: at(3)},
				{Name: " > in blank describe", File: abs("empty.test.ts"), Location: at(6)},
				{Name: "  > in space describe", File: abs("space.test.ts"), Location: at(4)},
				{Name: "suite > works", File: abs("a.test.ts"), Location: at(3)},
			},
			wantExample: []plan.TestCase{example("a.test.ts:3", "suite", "works")},
			wantUnsplit: []string{"empty.test.ts", "space.test.ts"},
		},
		{
			name:  "keeps a file with a test registered by an import whole",
			files: []string{"shared.test.ts", "a.test.ts"},
			entries: []vitestListEntry{
				{Name: "shared > registered at import", File: abs("shared.test.ts")},
				{Name: "shared > local", File: abs("shared.test.ts"), Location: at(5)},
				{Name: "suite > works", File: abs("a.test.ts"), Location: at(3)},
			},
			wantExample: []plan.TestCase{example("a.test.ts:3", "suite", "works")},
			wantUnsplit: []string{"shared.test.ts"},
		},
		{
			name:  "keeps a file whole when a skipped test shares a listed line",
			files: []string{"loop.test.ts", "a.test.ts"},
			entries: []vitestListEntry{
				{Name: "loop > case 1", File: abs("loop.test.ts"), Location: at(4)},
				{Name: "loop > case 2", File: abs("loop.test.ts"), Location: at(4)},
				{Name: "suite > works", File: abs("a.test.ts"), Location: at(3)},
			},
			testsPerLine: map[string]int{"loop.test.ts:4": 3, "a.test.ts:3": 1},
			wantExample:  []plan.TestCase{example("a.test.ts:3", "suite", "works")},
			wantUnsplit:  []string{"loop.test.ts"},
		},
		{
			name:  "keeps a file whole when its path matches below a project root",
			files: []string{"packages/app/utils.test.ts", "a.test.ts"},
			entries: []vitestListEntry{
				{Name: "suite > works", File: abs("packages/app/utils.test.ts"), Location: at(3)},
				{Name: "suite > works", File: abs("packages/app/src/date-utils.test.ts"), Location: at(3)},
				{Name: "suite > works", File: abs("a.test.ts"), Location: at(3)},
			},
			wantExample: []plan.TestCase{example("a.test.ts:3", "suite", "works")},
			wantUnsplit: []string{"packages/app/utils.test.ts"},
		},
		{
			name:    "requires locations",
			files:   []string{"a.test.ts"},
			entries: []vitestListEntry{{Name: "suite > works", File: abs("a.test.ts")}},
			wantErr: "split by example requires Vitest 3 or later",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			examples, unsplit, err := examplesFromVitestList(tc.entries, tc.files, tc.testsPerLine)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if diff := cmp.Diff(examples, tc.wantExample); diff != "" {
				t.Errorf("examples diff (-got +want):\n%s", diff)
			}
			if diff := cmp.Diff(unsplit, tc.wantUnsplit); diff != "" {
				t.Errorf("unsplit files diff (-got +want):\n%s", diff)
			}
		})
	}
}

func TestVitestListCommandNameAndArgs(t *testing.T) {
	files := []string{"a.test.ts", "b.test.ts"}
	listFlags := []string{"--includeTaskLocation", "--no-static-parse", "--json=/tmp/list.json"}

	for _, tc := range []struct {
		testCommand string
		want        []string
		wantErr     string
	}{
		{
			testCommand: "npx -p vitest@3 vitest run {{testExamples}}",
			want:        append([]string{"npx", "-p", "vitest@3", "vitest", "list", "a.test.ts", "b.test.ts"}, listFlags...),
		},
		{
			testCommand: "yarn --cwd packages/vitest vitest run {{testExamples}}",
			want:        append([]string{"yarn", "--cwd", "packages/vitest", "vitest", "list", "a.test.ts", "b.test.ts"}, listFlags...),
		},
		{
			testCommand: "node node_modules/vitest/vitest.mjs run {{testExamples}}",
			want:        append([]string{"node", "node_modules/vitest/vitest.mjs", "list", "a.test.ts", "b.test.ts"}, listFlags...),
		},
		{
			testCommand: "npx vitest run {{testExamples}} --static-parse",
			want:        []string{"npx", "vitest", "list", "a.test.ts", "b.test.ts", "--static-parse", "--includeTaskLocation", "--json=/tmp/list.json"},
		},
		{
			testCommand: "npx vitest run {{testExamples}} --reporter=default --reporter=json --outputFile {{resultPath}}",
			want:        append([]string{"npx", "vitest", "list", "a.test.ts", "b.test.ts", "--reporter=default", "--reporter=json", "--outputFile", "/tmp/unused.json"}, listFlags...),
		},
		{
			testCommand: "pnpm exec vitest --project unit",
			want:        append([]string{"pnpm", "exec", "vitest", "list", "--project", "unit", "a.test.ts", "b.test.ts"}, listFlags...),
		},
		{
			testCommand: "./node_modules/.bin/vitest run --config vitest.config.ts {{testExamples}}",
			want:        append([]string{"./node_modules/.bin/vitest", "list", "--config", "vitest.config.ts", "a.test.ts", "b.test.ts"}, listFlags...),
		},
		{
			testCommand: "npx vitest run {{testExamples}} --includeTaskLocation",
			want:        []string{"npx", "vitest", "list", "a.test.ts", "b.test.ts", "--includeTaskLocation", "--no-static-parse", "--json=/tmp/list.json"},
		},
		{
			testCommand: "yarn test {{testExamples}}",
			wantErr:     "couldn't find vitest in test command",
		},
	} {
		t.Run(tc.testCommand, func(t *testing.T) {
			vitest := NewVitest(RunnerConfig{TestCommand: tc.testCommand})
			name, args, err := vitest.listCommandNameAndArgs(files, "/tmp/list.json", "/tmp/unused.json")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if diff := cmp.Diff(append([]string{name}, args...), tc.want); diff != "" {
				t.Errorf("listCommandNameAndArgs() diff (-got +want):\n%s", diff)
			}
		})
	}
}

func TestVitestCommandNameAndArgs_MixedExamplesAndFiles(t *testing.T) {
	vitest := NewVitest(RunnerConfig{ResultPath: "vitest.json"})
	testCases := []plan.TestCase{
		{Path: "split/shapes.spec.ts:15"},
		{Path: "spells/expelliarmus.spec.js"},
		{Path: "split/shapes.spec.ts:5"},
	}

	name, args, err := vitest.CommandNameAndArgs(testCases, false)
	require.NoError(t, err)
	want := []string{"npx", "vitest", "run", "spells/expelliarmus.spec.js", "split/shapes.spec.ts:15", "split/shapes.spec.ts:5", "--reporter=default", "--reporter=json", "--outputFile", "vitest.json"}
	if diff := cmp.Diff(append([]string{name}, args...), want); diff != "" {
		t.Errorf("CommandNameAndArgs(%v) diff (-got +want):\n%s", testCases, diff)
	}
}

func TestVitestRun_ExamplesByLine(t *testing.T) {
	changeCwd(t, "./testdata/vitest")

	resultPath := filepath.Join(t.TempDir(), "vitest.json")
	vitest := NewVitest(RunnerConfig{
		TestCommand: "npx vitest run {{testExamples}} --reporter=json --outputFile {{resultPath}}",
		ResultPath:  resultPath,
	})

	testCases := []plan.TestCase{
		{Path: "split/shapes.spec.ts:10"},
		{Path: "split/shapes.spec.ts:20"},
		{Path: "split/only_skipped.spec.ts"},
		{Path: "spells/expelliarmus.spec.js"},
	}
	result := NewRunResult(nil)
	require.NoError(t, vitest.Run(result, testCases, false))

	got := make(map[string]TestStatus)
	for id, test := range result.tests {
		got[id] = test.Status
	}
	want := map[string]TestStatus{
		"shapes/row 1/split/shapes.spec.ts":                             TestStatusPassed,
		"shapes/row 2/split/shapes.spec.ts":                             TestStatusPassed,
		"shapes/compares a > b/split/shapes.spec.ts":                    TestStatusPassed,
		"only skipped/is skipped/split/only_skipped.spec.ts":            TestStatusSkipped,
		"only skipped/is todo/split/only_skipped.spec.ts":               TestStatusSkipped,
		"expelliarmus/disarms the opponent/spells/expelliarmus.spec.js": TestStatusPassed,
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("Vitest.Run(%v) results diff (-got +want):\n%s", testCases, diff)
	}

	var report struct {
		NumTotalTests   int `json:"numTotalTests"`
		NumPendingTests int `json:"numPendingTests"`
		TestResults     []struct {
			AssertionResults []struct {
				Title string `json:"title"`
			} `json:"assertionResults"`
		} `json:"testResults"`
	}
	data, err := os.ReadFile(resultPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &report))
	require.Equal(t, len(got), report.NumTotalTests)
	require.Equal(t, 1, report.NumPendingTests)
	uploaded := 0
	for _, testResult := range report.TestResults {
		uploaded += len(testResult.AssertionResults)
	}
	require.Equal(t, len(got), uploaded, "report should hold only the tests that were run")
}

func TestVitestRun_RetriesFailedExampleByLine(t *testing.T) {
	changeCwd(t, "./testdata/vitest")

	resultPath := filepath.Join(t.TempDir(), "vitest.json")
	vitest := NewVitest(RunnerConfig{
		TestCommand:      "npx vitest run {{testExamples}} --reporter=json --outputFile {{resultPath}}",
		RetryTestCommand: "npx vitest run {{testExamples}} --testNamePattern '{{testNamePattern}}' --reporter=json --outputFile {{resultPath}}",
		ResultPath:       resultPath,
	})

	result := NewRunResult(nil)
	require.Error(t, vitest.Run(result, []plan.TestCase{{Path: "split/failing_each.spec.ts:4"}}, false))

	failed := result.FailedTests()
	wantFailed := []plan.TestCase{{Scope: "failing each", Name: "row 2", Path: "split/failing_each.spec.ts"}}
	if diff := cmp.Diff(failed, wantFailed); diff != "" {
		t.Fatalf("FailedTests() diff (-got +want):\n%s", diff)
	}
	if _, ok := result.tests["failing each/passes/split/failing_each.spec.ts"]; ok {
		t.Errorf("Vitest.Run recorded the unselected test %q", "failing each passes")
	}

	require.Error(t, vitest.Run(result, failed, true))

	retried := result.tests["failing each/row 2/split/failing_each.spec.ts"]
	require.Equal(t, TestStatusFailed, retried.Status)
	require.Equal(t, 2, retried.ExecutionCount)
	passed := result.tests["failing each/row 1/split/failing_each.spec.ts"]
	require.Equal(t, TestStatusPassed, passed.Status)
	require.Equal(t, 1, passed.ExecutionCount)
}

func TestDropUnselectedSkippedResults(t *testing.T) {
	workDir, err := realWorkDir()
	if err != nil {
		t.Fatal(err)
	}
	report := fmt.Sprintf(`{
  "numTotalTests": 5,
  "numPendingTests": 3,
  "numTodoTests": 1,
  "testResults": [
    {"name": %q, "assertionResults": [
      {"title": "selected", "status": "passed", "location": {"line": 3}},
      {"title": "skipped on a selected line", "status": "skipped", "location": {"line": 7}},
      {"title": "unselected", "status": "skipped", "location": {"line": 9}},
      {"title": "unselected todo", "status": "todo", "location": {"line": 12}}
    ]},
    {"name": %q, "assertionResults": [
      {"title": "whole file skip", "status": "skipped", "location": {"line": 3}}
    ]}
  ]
}`, filepath.Join(workDir, "lines.test.ts"), filepath.Join(workDir, "whole.test.ts"))

	for _, tc := range []struct {
		name       string
		testCases  []plan.TestCase
		wantTitles []string
		wantCounts [3]int
	}{
		{
			name:       "drops unselected skipped tests in line-filtered files",
			testCases:  []plan.TestCase{{Path: "lines.test.ts:3"}, {Path: "./lines.test.ts:7"}, {Path: "whole.test.ts"}},
			wantTitles: []string{"selected", "skipped on a selected line", "whole file skip"},
			wantCounts: [3]int{3, 2, 0},
		},
		{
			// Vitest runs only the lines of a file that is also given whole.
			name:       "drops unselected tests when the file is also given whole",
			testCases:  []plan.TestCase{{Path: "lines.test.ts:3"}, {Path: "lines.test.ts:7"}, {Path: "lines.test.ts"}},
			wantTitles: []string{"selected", "skipped on a selected line", "whole file skip"},
			wantCounts: [3]int{3, 2, 0},
		},
		{
			name:       "leaves the report alone without line filters",
			testCases:  []plan.TestCase{{Path: "lines.test.ts"}, {Format: plan.TestCaseFormatSelector, Value: "whole.test.ts"}},
			wantTitles: []string{"selected", "skipped on a selected line", "unselected", "unselected todo", "whole file skip"},
			wantCounts: [3]int{5, 3, 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resultPath := filepath.Join(t.TempDir(), "vitest.json")
			require.NoError(t, os.WriteFile(resultPath, []byte(report), 0600))

			require.NoError(t, dropUnselectedSkippedResults(resultPath, tc.testCases))

			var got struct {
				NumTotalTests   int `json:"numTotalTests"`
				NumPendingTests int `json:"numPendingTests"`
				NumTodoTests    int `json:"numTodoTests"`
				TestResults     []struct {
					AssertionResults []struct {
						Title string `json:"title"`
					} `json:"assertionResults"`
				} `json:"testResults"`
			}
			data, err := os.ReadFile(resultPath)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(data, &got))
			var titles []string
			for _, testResult := range got.TestResults {
				for _, assertion := range testResult.AssertionResults {
					titles = append(titles, assertion.Title)
				}
			}
			if diff := cmp.Diff(titles, tc.wantTitles); diff != "" {
				t.Errorf("assertion titles diff (-got +want):\n%s", diff)
			}
			if diff := cmp.Diff([3]int{got.NumTotalTests, got.NumPendingTests, got.NumTodoTests}, tc.wantCounts); diff != "" {
				t.Errorf("counts (total, pending, todo) diff (-got +want):\n%s", diff)
			}
		})
	}
}
