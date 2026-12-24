package command

import (
	"slices"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/runner"
	"github.com/buildkite/test-engine-client/v3/internal/runnerexec"
	"github.com/buildkite/test-engine-client/v3/internal/runnerplugin"
)

// poolResults is lease-local: runner batches never contain Scheduler IDs.
type poolResults struct {
	attempts     []api.LeaseAttempt
	reported     []map[string]runner.ReportedTest
	broken       []bool
	reportErrors []bool
	muted        []plan.TestCase
}

type poolReportedTest struct {
	test  runner.ReportedTest
	entry plan.TestCase
}

func newPoolResults(attempts []api.LeaseAttempt, muted []plan.TestCase) *poolResults {
	r := &poolResults{attempts: attempts, muted: muted, reported: make([]map[string]runner.ReportedTest, len(attempts)), broken: make([]bool, len(attempts)), reportErrors: make([]bool, len(attempts))}
	for i := range attempts {
		r.reported[i] = map[string]runner.ReportedTest{}
	}
	return r
}

func (r *poolResults) isMuted(test plan.TestCase) bool {
	for _, m := range r.muted {
		if m.Name == test.Name && m.Scope == test.Scope {
			return true
		}
	}
	return false
}

// absorb maps every reported test to exactly one dispatched case. Retry owners
// retain original attempt indices. Report-level errors are sticky, but do not
// suppress retries of failed tests. When the runner ran no tests because some of
// the dispatched files failed to load, it returns the other dispatched tests and
// their owners to run again without them.
func (r *poolResults) absorb(tests []plan.TestCase, owners []int, retry bool, result runnerexec.Result) ([]plan.TestCase, []int) {
	bad := func() {
		for _, i := range owners {
			r.broken[i] = true
		}
	}
	if result.Status != "completed" {
		bad()
		return nil, nil
	}
	report, handler, err := runner.ParsePoolReport(result.ReportFormat, result.Report)
	if err != nil {
		bad()
		return nil, nil
	}
	if report.ErrorsOutsideTests {
		for _, i := range owners {
			r.reportErrors[i] = true
		}
	}
	erroredFile := make([]bool, len(tests))
	allMatched := true
	for _, file := range report.ErroredFiles {
		matched := false
		for i, dispatched := range tests {
			if handler.MatchesFile(dispatched, file) {
				r.reportErrors[owners[i]] = true
				erroredFile[i] = true
				matched = true
			}
		}
		allMatched = allMatched && matched
		// Like a reported test, an errored file that wasn't dispatched breaks the
		// batch, unless a name-filtered retry ran it.
		if !matched && !retry {
			bad()
		}
	}
	if report.ErroredFilesStoppedRun && len(report.ErroredFiles) > 0 && allMatched {
		var rerun []plan.TestCase
		var rerunOwners []int
		for i, test := range tests {
			if !erroredFile[i] {
				rerun = append(rerun, test)
				rerunOwners = append(rerunOwners, owners[i])
			}
		}
		return rerun, rerunOwners
	}
	seen := make([]bool, len(tests))
	keys := map[string]bool{}
results:
	for _, test := range report.Tests {
		key := test.Key()
		if key == "" || keys[key] {
			bad()
			continue
		}
		keys[key] = true
		match, related := -1, -1
		for i, dispatched := range tests {
			switch handler.MatchTest(dispatched, test, retry) {
			case runnerplugin.DirectMatch:
				if match != -1 {
					bad()
					continue results
				}
				match = i
			case runnerplugin.RelatedMatch:
				if related == -1 {
					related = owners[i]
				}
			}
		}
		switch {
		case match >= 0:
			// A skipped retry can't clear the original failure.
			if !retry || test.Status != runner.TestStatusSkipped {
				seen[match] = true
				r.reported[owners[match]][key] = test
			}
		case related >= 0:
			if test.Status != runner.TestStatusSkipped {
				r.reported[related][key] = test
			}
		case report.UnselectedTests:
			// A failed prerequisite can cause all its dependents to skip.
			if test.Status == runner.TestStatusFailed {
				for _, i := range owners {
					r.reportErrors[i] = true
				}
			}
		case !retry:
			// Only retry filters may include unrelated tests.
			bad()
		}
	}
	for i, test := range tests {
		if !seen[i] && (test.Format == plan.TestCaseFormatExample || report.RequireFileResults) {
			r.broken[owners[i]] = true
		}
	}
	return nil, nil
}

func (r *poolResults) retries() ([]plan.TestCase, []int) {
	var tests []plan.TestCase
	var owners []int
	// Sort below, rather than expose map iteration order to the runner.
	for i := range r.attempts {
		keys := make([]string, 0, len(r.reported[i]))
		for key := range r.reported[i] {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			test := r.reported[i][key]
			if test.Status == runner.TestStatusFailed && !r.isMuted(test.TestCase) {
				caseResult := test.TestCase
				caseResult.Format = plan.TestCaseFormatExample
				tests = append(tests, caseResult)
				owners = append(owners, i)
			}
		}
	}
	return tests, owners
}

func (r *poolResults) final() []api.AttemptResult {
	results := make([]api.AttemptResult, len(r.attempts))
	for i, a := range r.attempts {
		status := "passed"
		if r.reportErrors[i] {
			status = "errored"
		}
		for _, test := range r.reported[i] {
			if test.Status == runner.TestStatusFailed && !r.isMuted(test.TestCase) {
				status = "failed"
			}
		}
		if r.broken[i] {
			status = "errored"
		}
		results[i] = api.AttemptResult{AttemptID: a.ID, Result: status}
	}
	return results
}

// settled returns the native example states and errored Scheduler attempts
// after local retries and muting have been applied. Callers can use the native
// states for job-level reporting without conflating examples with attempts.
func (r *poolResults) settled() ([]poolReportedTest, []api.LeaseAttempt) {
	var tests []poolReportedTest
	var errored []api.LeaseAttempt
	final := r.final()
	for i, result := range final {
		for _, test := range r.reported[i] {
			if !r.isMuted(test.TestCase) {
				tests = append(tests, poolReportedTest{test: test, entry: r.attempts[i].Selector})
			}
		}
		if result.Result == "errored" {
			errored = append(errored, r.attempts[i])
		}
	}
	return tests, errored
}
