package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJestDependenciesWithoutFreshReport(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("BUILDKITE_TEST_ENGINE_UPLOAD_DEPENDENCIES", "1")
	t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_RECORD_DIR", "records")
	require.NoError(t, os.WriteFile("run.js", []byte(`
const fs = require('fs'), path = require('path')
const file = path.resolve('example.spec.js')
const dir = process.env.BUILDKITE_TEST_ENGINE_DEPENDENCY_RECORD_DIR
fs.mkdirSync(dir, {recursive: true})
fs.writeFileSync(path.join(dir, 'example.json'), JSON.stringify({version: 1, test_file: file, partial_run: false}))
if (process.env.FAIL) process.exit(1)
fs.writeFileSync(process.argv[2], JSON.stringify({testResults: [{name: file, status: 'passed',
  assertionResults: [{title: 'example', status: 'passed'}]}]}))
`), 0600))
	j := NewJest(RunnerConfig{TestCommand: "node run.js {{resultPath}}", ResultPath: "report.json"})
	cases := []plan.TestCase{{Path: "example.spec.js"}}
	file := filepath.Join(root, "example.spec.js")

	passing := NewRunResult(nil)
	require.NoError(t, j.Run(passing, cases, false))
	require.Equal(t, TestStatusPassed, passing.Dependencies[file].Result)

	t.Setenv("FAIL", "1")
	failed := NewRunResult(nil)
	require.Error(t, j.Run(failed, cases, false))
	assert.Equal(t, RunStatusUnknown, failed.Status())
	require.Contains(t, failed.Dependencies, file)
	assert.Equal(t, TestStatusUnknown, failed.Dependencies[file].Result)
	assert.Contains(t, failed.Dependencies[file].IncompleteReasons(), "no_record")
}

func TestJestDependencyMutedFailures(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("BUILDKITE_TEST_ENGINE_UPLOAD_DEPENDENCIES", "1")
	require.NoError(t, os.WriteFile("run.js", []byte(`
const retry = process.argv[3] === '--testNamePattern'
const testResults = []
function run(file, status, muted, other) {
  const assertionResults = [{title: 'example', ancestorTitles: ['quiet'], status: muted}]
  if (other) assertionResults.push({title: 'example', ancestorTitles: ['loud'], status: other})
  testResults.push({name: require('path').resolve(file), status, assertionResults})
}
if (!retry) {
  run('muted.js', 'failed', 'failed')
  run('hook.js', 'failed', 'passed')
  run('mixed.js', 'failed', 'failed', 'failed')
  run('missed.js', 'failed', 'failed', 'failed')
  // A duplicate title overwrites the unmuted failure in RunResult.
  run('duplicate.js', 'failed', 'failed', 'failed')
  testResults.at(-1).assertionResults.push({title: 'example', ancestorTitles: ['loud'], status: 'passed'})
} else {
  run('mixed.js', 'passed', 'pending', 'passed')
  run('missed.js', 'failed', 'failed', 'pending')
}
const numRuntimeErrorTestSuites = retry ? 0 : Number(process.env.RUNTIME_ERRORS)
require('fs').writeFileSync(process.argv[2], JSON.stringify({testResults, numRuntimeErrorTestSuites}))
`), 0600))
	j := NewJest(RunnerConfig{
		TestCommand:      "node run.js {{resultPath}} {{testExamples}}",
		RetryTestCommand: "node run.js {{resultPath}} --testNamePattern {{testNamePattern}}",
		ResultPath:       "result.json",
	})
	root, err := os.Getwd()
	require.NoError(t, err)
	cases := []plan.TestCase{
		{Path: "muted.js"}, {Path: "hook.js"}, {Path: "mixed.js"}, {Path: "missed.js"}, {Path: "duplicate.js"},
	}
	for _, tc := range []struct {
		runtimeErrors string
		want          TestStatus
	}{
		{"1", TestStatusPassed}, // Only hook.js failed outside its tests.
		{"2", TestStatusFailed}, // Jest didn't identify the second hook failure.
	} {
		t.Setenv("RUNTIME_ERRORS", tc.runtimeErrors)
		r := NewRunResult([]plan.TestCase{{Scope: "quiet", Name: "example"}})
		check := func(file string, want TestStatus) {
			t.Helper()
			d := r.Dependencies[filepath.Join(root, file)]
			assert.Equal(t, want, d.Result, file)
			assert.True(t, d.FailedOnAnyAttempt, file)
		}
		require.NoError(t, j.Run(r, cases, false))
		check("muted.js", tc.want)
		check("mixed.js", TestStatusFailed)
		check("hook.js", TestStatusFailed)
		check("duplicate.js", TestStatusFailed)
		require.NoError(t, j.Run(r, r.FailedTests(), true))
		check("muted.js", tc.want)
		check("mixed.js", tc.want)
		check("missed.js", TestStatusFailed)
		check("hook.js", TestStatusFailed)
		check("duplicate.js", TestStatusFailed)
	}
}

func TestJestDependencyRecords(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("BUILDKITE_TEST_ENGINE_UPLOAD_DEPENDENCIES", "1")
	t.Setenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_RECORD_DIR", "records")
	require.NoError(t, os.WriteFile("package.json", []byte(`{"scripts": {"unit": "node run.js --config custom.cjs"}}`), 0600))
	require.NoError(t, os.WriteFile("run.js", []byte(`
const fs = require('fs'), path = require('path')
const dir = process.env.BUILDKITE_TEST_ENGINE_DEPENDENCY_RECORD_DIR
fs.mkdirSync(dir, {recursive: true})
const retry = process.argv[3] === '--testNamePattern'
const input = path.resolve(retry ? 'second' : 'first')
const testResults = []
function run(file, status, options = {}) {
  const name = path.resolve(file + '.js')
  testResults.push({name, status, assertionResults: file === 'error' ? [] : [
    {title: 'example', status}, {title: 'other', status: retry ? 'pending' : 'passed'}
  ]})
  const record = {version: 1, test_runner: 'jest', test_runner_version: '29.7.0',
    recorder_version: '2', runtime_version: process.versions.node, test_file: name, partial_run: retry,
    files: [name, input], dirs: [input], globs: [input + '/*'], recorder_ms: 1.5,
    incomplete_reason: null, ...options}
  const output = file === 'missing' && retry ? path.dirname(dir) : dir
  fs.writeFileSync(path.join(output, testResults.length + '.json'), JSON.stringify(record))
}
run('a/same', retry ? 'passed' : 'failed')
run('missing', retry ? 'passed' : 'failed')
run('missed', retry ? 'pending' : 'failed')
run('incomplete', retry ? 'passed' : 'failed', {incomplete_reason: retry ? 'worker_thread' : 'child_process'})
run('stable', 'passed')
run('unscheduled', 'passed')
if (process.env.EXTRA_RECORD) fs.writeFileSync(path.join(dir, 'extra.json'), process.env.EXTRA_RECORD)
if (!retry) {
  run('b/same', 'passed', {partial_run: true})
  run('invalid', 'passed', {files: [input]})
  run('absent', 'passed', {partial_run: undefined})
  run('error', 'failed')
}
fs.writeFileSync(process.argv[2], JSON.stringify({testResults}))
`), 0600))
	require.NoError(t, os.WriteFile("custom.cjs", nil, 0600))
	require.NoError(t, os.WriteFile("retry.cjs", nil, 0600))
	j := NewJest(RunnerConfig{
		TestCommand:      "node run.js {{resultPath}} unit {{testExamples}}",
		RetryTestCommand: "node run.js {{resultPath}} --testNamePattern {{testNamePattern}} -c=retry.cjs",
		ResultPath:       "result.json",
	})
	cases := []plan.TestCase{
		{Format: plan.TestCaseFormatSelector, Value: "./a/same.js"}, {Path: "missed.js"},
		{Path: "b/same.js"}, {Path: "missing.js"}, {Path: "incomplete.js"},
		{Path: "invalid.js"}, {Path: "absent.js"}, {Path: "error.js"}, {Path: "unreported.js"},
		{Path: "stable.js"},
	}
	r := NewRunResult(nil)
	root, err := os.Getwd()
	require.NoError(t, err)
	a := filepath.Join(root, "a/same.js")
	require.NoError(t, j.Run(r, cases, false))
	require.Len(t, r.Dependencies, len(cases))
	require.Equal(t, TestStatusFailed, r.Dependencies[a].Result)
	require.True(t, r.Dependencies[a].FailedOnAnyAttempt)
	assert.False(t, r.Dependencies[filepath.Join(root, "stable.js")].FailedOnAnyAttempt)
	require.NoError(t, j.Run(r, r.FailedTests(), true))
	require.Len(t, r.Dependencies, len(cases))
	d := r.Dependencies[a]
	assert.Equal(t, "./a/same.js", d.Selector)
	assert.Equal(t, TestStatusPassed, d.Result)
	assert.True(t, d.FailedOnAnyAttempt)
	for _, failed := range r.FailedTests() {
		assert.NotEqual(t, "a/same.js", failed.Path)
	}
	assert.Empty(t, d.IncompleteReasons())
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	assert.Equal(t, []string{a, filepath.Join(root, "custom.cjs"), first, filepath.Join(root, "retry.cjs"), second}, d.Files)
	assert.Equal(t, []string{first, second}, d.Dirs)
	assert.Equal(t, []string{first + "/*", second + "/*"}, d.Globs)
	assert.Equal(t, []string{"child_process", "worker_thread"}, r.Dependencies[filepath.Join(root, "incomplete.js")].IncompleteReasons())
	assert.Equal(t, TestStatusFailed, r.Dependencies[filepath.Join(root, "error.js")].Result)
	assert.Equal(t, TestStatusFailed, r.Dependencies[filepath.Join(root, "missed.js")].Result)
	assert.Equal(t, TestStatusPassed, r.Dependencies[filepath.Join(root, "missing.js")].Result)
	for _, file := range []string{"error.js", "missed.js", "missing.js", "incomplete.js"} {
		assert.True(t, r.Dependencies[filepath.Join(root, file)].FailedOnAnyAttempt, file)
	}
	stable := r.Dependencies[filepath.Join(root, "stable.js")]
	assert.Equal(t, TestStatusPassed, stable.Result)
	assert.False(t, stable.FailedOnAnyAttempt)
	assert.Empty(t, stable.IncompleteReasons())
	for _, file := range []string{"b/same.js", "missing.js", "invalid.js", "absent.js", "unreported.js"} {
		assert.Equal(t, []string{"no_record"}, r.Dependencies[filepath.Join(root, file)].IncompleteReasons(), file)
	}

	fingerprinted := r.FingerprintJestDependencies(root, "")
	got := fingerprinted[d.Selector]
	assert.Empty(t, got.IncompleteReasons())
	assert.Equal(t, TestStatusPassed, got.Result)
	assert.True(t, got.FailedOnAnyAttempt)
	keys := []string{"runtime:node", "file:a/same.js", "file:first", "file:second", "dir:first", "dir:second", "glob:first/*", "glob:second/*"}
	assert.Subset(t, got.Fingerprints, FingerprintDependencies(root, "", keys))
	assert.Equal(t, d.RuntimeVersion, got.Fingerprints["runtime:node"])
	assert.Equal(t, emptyBlob, got.Fingerprints["file:custom.cjs"])
	assert.Equal(t, emptyBlob, got.Fingerprints["file:retry.cjs"])
	partial := fingerprinted["b/same.js"]
	assert.Equal(t, []string{"no_record"}, partial.IncompleteReasons())

	require.NoError(t, os.Mkdir(first, 0755))
	fingerprinted = r.FingerprintJestDependencies(root, "")
	got = fingerprinted[d.Selector]
	assert.Empty(t, got.IncompleteReasons())
	assert.Equal(t, "directory", got.Fingerprints["file:first"])
	assert.Equal(t, emptyBlob, got.Fingerprints["dir:first"])

	require.NoError(t, os.Remove(first))
	require.NoError(t, os.WriteFile(first, nil, 0600)) // Can't list a regular file.
	fingerprinted = r.FingerprintJestDependencies(root, "")
	incomplete := fingerprinted["incomplete.js"]
	assert.Equal(t, []string{"child_process", "unreadable_dependency", "worker_thread"}, incomplete.IncompleteReasons())
	assert.NotContains(t, incomplete.Fingerprints, "dir:first")
	partial = fingerprinted["b/same.js"]
	assert.Equal(t, []string{"no_record", "unreadable_dependency"}, partial.IncompleteReasons())
	assert.Empty(t, d.IncompleteReasons())

	for _, extra := range []string{`{`, `{"version":2,"test_file":"/unknown.js"}`} {
		t.Setenv("EXTRA_RECORD", extra)
		r := NewRunResult(nil)
		require.NoError(t, j.Run(r, cases, false))
		assert.Equal(t, []string{"no_record"}, r.Dependencies[a].IncompleteReasons(), extra)
	}

	inline := NewJest(RunnerConfig{
		TestCommand: `node run.js {{resultPath}} --config='{"verbose":true}' {{testExamples}}`,
		ResultPath:  "result.json",
	})
	t.Setenv("EXTRA_RECORD", "")
	r = NewRunResult(nil)
	require.NoError(t, inline.Run(r, cases, false))
	assert.Equal(t, []string{"unreadable_dependency"}, r.Dependencies[a].IncompleteReasons())
	assert.Equal(t, []string{a, first}, r.Dependencies[a].Files)
}
