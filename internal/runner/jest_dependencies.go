package runner

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/runnerplugin"
	"github.com/buildkite/test-engine-client/v3/internal/runners/jest"
)

type DependencyReceipt struct {
	Selector string
	Result   TestStatus
	// FailedOnAnyAttempt remains true even when a later retry passes.
	FailedOnAnyAttempt bool
	RecorderVersions
	Files, Globs, Dirs []string
	RecorderMS         float64
	reasons            []string
	full               bool
	fileError          bool
}

type RecorderVersions struct {
	TestRunnerVersion string `json:"test_runner_version"`
	RuntimeVersion    string `json:"runtime_version"`
	RecorderVersion   string `json:"recorder_version"`
}

type FingerprintedReceipt struct {
	DependencyReceipt
	Fingerprints map[string]string
}

// Match the Jest recorder's escaping of literal path components.
var globLiteral = regexp.MustCompile(`[\\*?\[\]{}~]`)

func (s *snapshot) jestGlobals(root string) (map[string]string, bool) {
	if s.repo == nil {
		return nil, false
	}
	keys := []string{"runtime:node"}
	var extra []string
	for _, name := range s.globalEnv {
		extra = append(extra, "env:"+name)
	}
	if files := strings.TrimSpace(os.Getenv("BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_FILES")); files != "" {
		for line := range strings.SplitSeq(files, "\n") {
			name := strings.TrimSpace(line)
			if name == "" {
				continue
			}
			name = strings.TrimPrefix(name, "./")
			if globLiteral.MatchString(name) {
				extra = append(extra, "glob-content:"+name)
			} else {
				extra = append(extra, "file:"+name)
			}
		}
	} else {
		defaults := s.defaultJestFileKeys(root)
		if defaults == nil {
			return nil, false
		}
		keys = append(keys, defaults...)
	}
	keys = uniqueInputs(append(keys, extra...))
	values := s.values(keys)
	unreadableExtra := false
	for _, key := range extra {
		if values[key] == "" || values[key] == "directory" {
			delete(values, key)
			unreadableExtra = true
		}
	}
	if unreadableExtra {
		fmt.Fprintln(os.Stderr, "bktest: could not fingerprint a shared Jest input; check BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_FILES and BUILDKITE_TEST_ENGINE_DEPENDENCY_GLOBAL_ENV. Use a glob for directory contents.")
	}
	return values, len(values) == len(keys)
}

// Jest can load config before the recorder starts. Include the working directory
// and its ancestors up to the checkout root, where a workspace may share a lockfile.
func (s *snapshot) defaultJestFileKeys(root string) []string {
	cwd, err := os.Getwd()
	if err != nil {
		return nil
	}
	dir, err := filepath.Rel(root, cwd)
	if err != nil || !filepath.IsLocal(dir) {
		dir = "."
	}
	keys := []string{
		"glob-content:**/jest.config{,.*}.{js,ts,mjs,cjs,mts,cts,json}",
		"glob-content:**/tsconfig*.json",
	}
	// Babel also resolves configuration relative to each transformed source file.
	patterns := []string{"**/.babelrc*", "**/.babelignore"}
	files := []string{
		"package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock",
		"pnpm-lock.yaml", "bun.lock", "bun.lockb", ".babelrc", ".babelignore",
	}
	for dir = filepath.ToSlash(dir); ; dir = path.Dir(dir) {
		for _, name := range files {
			keys = append(keys, "file:"+path.Join(dir, name))
		}
		base := globLiteral.ReplaceAllString(dir, `\$0`)
		patterns = append(patterns, path.Join(base, "babel.config.*"))
		if dir == "." {
			break
		}
	}
	for _, pattern := range patterns {
		id, matches := s.glob(pattern)
		s.cache["glob:"+pattern] = id
		keys = append(keys, "glob:"+pattern)
		for _, match := range matches {
			keys = append(keys, "file:"+match)
		}
	}
	return keys
}

// FingerprintJestDependencies snapshots the merged receipts after the last
// attempt. Keep the original records intact, including failures and retries.
func (r *RunResult) FingerprintJestDependencies(root string) map[string]FingerprintedReceipt {
	receipts := make(map[string]FingerprintedReceipt, len(r.Dependencies))
	if len(r.Dependencies) == 0 {
		return receipts
	}
	s := newSnapshot(root)
	defer s.close()
	root, _ = filepath.Abs(root)
	globals, complete := s.jestGlobals(root)
	prefix := strings.TrimSuffix(filepath.ToSlash(root), "/") + "/"
	globPrefix := globLiteral.ReplaceAllString(prefix, `\$0`)
	for _, d := range r.Dependencies {
		var keys []string
		unreadable := !complete || (d.RuntimeVersion != "" && globals["runtime:node"] != d.RuntimeVersion)
		for kind, paths := range map[string][]string{"file:": d.Files, "dir:": d.Dirs} {
			for _, path := range paths {
				name, err := filepath.Rel(root, path)
				if err != nil || !filepath.IsLocal(name) || filepath.Clean(path) != path {
					unreadable = true
					continue
				}
				keys = append(keys, kind+filepath.ToSlash(name))
			}
		}
		for _, pattern := range d.Globs {
			name, ok := strings.CutPrefix(pattern, globPrefix)
			if !ok {
				unreadable = true
				continue
			}
			keys = append(keys, "glob:"+name)
		}
		values := s.values(keys)
		unreadable = unreadable || len(values) != len(keys)
		maps.Copy(values, globals)
		out := FingerprintedReceipt{*d, values}
		if unreadable {
			out.reasons = uniqueInputs(slices.Concat(d.IncompleteReasons(), []string{"unreadable_dependency"}))
		}
		receipts[d.Selector] = out
	}
	return receipts
}

// IncompleteReasons is empty only when at least one execution covered the
// whole file and none of the attempts lost coverage. Result is independent.
func (d *DependencyReceipt) IncompleteReasons() []string {
	if !d.full && len(d.reasons) == 0 {
		return []string{"no_record"}
	}
	return d.reasons
}

type jestRecord struct {
	Version    int
	TestRunner string `json:"test_runner"`
	RecorderVersions
	TestFile           string `json:"test_file"`
	PartialRun         *bool  `json:"partial_run"`
	Files, Globs, Dirs []string
	IncompleteReason   json.RawMessage `json:"incomplete_reason"`
	RecorderMS         float64         `json:"recorder_ms"`
}

// A previous job's full record must never cover a missing or filtered run.
func jestRecordDir(cmd *exec.Cmd) string {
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

// Inline Jest configs can contain credentials and have no file to recheck.
func jestConfigFile(args []string) (string, bool) {
	for i, arg := range args {
		flag, value, ok := strings.Cut(arg, "=")
		if flag != "--config" && flag != "-c" {
			continue
		}
		if !ok && i+1 < len(args) {
			value = args[i+1]
		}
		if value == "" || strings.HasPrefix(strings.TrimSpace(value), "{") {
			return "", false
		}
		file, err := filepath.Abs(value)
		if err != nil {
			return "", false
		}
		info, err := os.Stat(file)
		if err != nil || !info.Mode().IsRegular() {
			return "", false
		}
		return file, true
	}
	return "", true
}

func (r *RunResult) collectJestDependencies(dir string, cases []plan.TestCase, retry bool, reportPath string, args []string) {
	// An unreadable report leaves expected executions missing and incomplete.
	report, _ := jest.ReadReport(reportPath)
	if !retry {
		r.Dependencies = make(map[string]*DependencyReceipt)
	}
	reported := make(map[string]int)
	for _, selector := range runnerplugin.Paths(cases) {
		path, err := filepath.Abs(selector)
		if err != nil {
			continue
		}
		if !retry {
			r.Dependencies[path] = &DependencyReceipt{Selector: selector}
		}
		reported[path] = 0
	}

	for _, d := range r.Dependencies {
		d.Result = TestStatusUnknown
		if d.fileError {
			d.Result = TestStatusFailed
		}
	}
	knownFailures := r.setDependencyResults()

	// Jest retries by name and can visit other files in the original plan.
	runtimeErrors := 0
	var failedFiles []*DependencyReceipt
	for _, file := range report.TestResults {
		path := filepath.Clean(file.FileName)
		reported[path]++
		if file.Status != "failed" {
			continue
		}
		failed, unmatched := false, false
		for _, a := range file.AssertionResults {
			if a.Status != "failed" {
				continue
			}
			failed = true
			if !knownFailures[jestAssertion{path, strings.Join(a.AncestorTitles, " "), a.Title}] {
				unmatched = true
				break
			}
		}
		// A hook can fail even when every assertion passed.
		if !failed {
			runtimeErrors++
		}
		if d := r.Dependencies[path]; d != nil {
			failedFiles = append(failedFiles, d)
			d.FailedOnAnyAttempt = true
			d.fileError = d.fileError || !failed || unmatched
		}
	}
	// Jest counts hooks that failed alongside assertions without naming the
	// affected files. A filtered retry can't clear that error.
	for _, d := range failedFiles {
		if d.fileError || report.NumRuntimeErrorTestSuites > runtimeErrors {
			d.fileError = true
			d.Result = TestStatusFailed
		}
	}
	recorded, invalid := r.readJestRecords(dir)
	config, resolved := jestConfigFile(args)
	for path, d := range r.Dependencies {
		count, expected := reported[path]
		if expected {
			if !resolved {
				d.reasons = append(d.reasons, "unreadable_dependency")
			} else if config != "" {
				d.Files = append(d.Files, config)
			}
		}
		if invalid || (expected && count == 0) || count != recorded[path] || report.NumRuntimeErrorTestSuites > runtimeErrors {
			d.reasons = append(d.reasons, "no_record")
		}
		d.Files = uniqueInputs(d.Files)
		d.Globs = uniqueInputs(d.Globs)
		d.Dirs = uniqueInputs(d.Dirs)
		d.reasons = uniqueInputs(d.reasons)
	}
}

func (r *RunResult) readJestRecords(dir string) (counts map[string]int, invalid bool) {
	counts = make(map[string]int)
	entries, err := os.ReadDir(dir)
	invalid = err != nil
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		var record jestRecord
		if err != nil || json.Unmarshal(data, &record) != nil || record.Version != 1 || !filepath.IsAbs(record.TestFile) {
			// We can't safely attribute a corrupt or unknown format to one file.
			invalid = true
			continue
		}
		path := filepath.Clean(record.TestFile)
		if d := r.Dependencies[path]; d != nil {
			counts[path]++
			d.merge(record)
		}
	}
	return counts, invalid
}

type jestAssertion struct{ path, scope, name string }

// A filtered retry's file status alone can hide a failure it didn't rerun.
func (r *RunResult) setDependencyResults() map[jestAssertion]bool {
	root, err := os.Getwd()
	if err != nil {
		return nil
	}
	knownFailures := make(map[jestAssertion]bool)
	for _, test := range r.tests {
		path := filepath.Join(root, test.Path)
		d := r.Dependencies[path]
		if d == nil {
			continue
		}
		switch test.Status {
		case TestStatusFailed:
			d.FailedOnAnyAttempt = true
			knownFailures[jestAssertion{path, test.Scope, test.Name}] = true
			if !test.Muted {
				d.Result = TestStatusFailed
				continue
			}
			fallthrough
		case TestStatusPassed:
			if d.Result != TestStatusFailed {
				d.Result = TestStatusPassed
			}
		case TestStatusSkipped:
			if d.Result == TestStatusUnknown {
				d.Result = TestStatusSkipped
			}
		default:
			d.reasons = append(d.reasons, "no_record")
		}
	}
	return knownFailures
}

func uniqueInputs(inputs []string) []string {
	slices.Sort(inputs)
	return slices.Compact(inputs)
}

func (d *DependencyReceipt) merge(record jestRecord) {
	var reason string
	if json.Unmarshal(record.IncompleteReason, &reason) != nil || (reason == "" && string(record.IncompleteReason) != "null") {
		d.reasons = append(d.reasons, "no_record")
	} else if reason != "" {
		d.reasons = append(d.reasons, reason)
	}
	if record.TestRunner != "jest" || record.PartialRun == nil || record.TestRunnerVersion == "" ||
		record.RuntimeVersion == "" || record.RecorderVersion == "" || record.Dirs == nil || record.Globs == nil ||
		!slices.Contains(record.Files, record.TestFile) || (d.RecorderVersion != "" && d.RecorderVersions != record.RecorderVersions) {
		d.reasons = append(d.reasons, "no_record")
		return
	}
	for _, inputs := range [][]string{record.Files, record.Dirs, record.Globs} {
		for _, path := range inputs {
			if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
				d.reasons = append(d.reasons, "no_record")
				return
			}
		}
	}
	d.RecorderVersions = record.RecorderVersions
	d.RecorderMS += record.RecorderMS
	d.full = d.full || !*record.PartialRun
	d.Files = append(d.Files, record.Files...)
	d.Globs = append(d.Globs, record.Globs...)
	d.Dirs = append(d.Dirs, record.Dirs...)
}
