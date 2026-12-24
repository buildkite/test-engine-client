package command

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/runner"
	"github.com/buildkite/test-engine-client/v3/internal/runnerexec"
)

func poolReport(examples string, count, loadErrors int) runnerexec.Result {
	return runnerexec.Result{Status: "completed", ReportFormat: "rspec-json", Report: json.RawMessage(fmt.Sprintf(`{"examples":%s,"summary":{"example_count":%d,"errors_outside_of_examples_count":%d}}`, examples, count, loadErrors))}
}

func TestPoolResultsRetryMappingAndMuting(t *testing.T) {
	tests := []plan.TestCase{{Format: "selector", Value: "spec/a.rb"}, {Format: "selector", Value: "spec/b.rb"}}
	r := newPoolResults([]api.LeaseAttempt{{ID: "a", Selector: tests[0]}, {ID: "b", Selector: tests[1]}}, []plan.TestCase{{Name: "muted", Scope: "B"}})
	r.absorb(tests, []int{0, 1}, false, poolReport(`[
 {"id":"./spec/a.rb[1:2]","file_path":"./spec/a.rb","status":"failed","description":"","full_description":"A "},
 {"id":"spec/a.rb[1:1]","file_path":"spec/a.rb","status":"passed"},
 {"id":"spec/b.rb[1:1]","file_path":"spec/b.rb","status":"failed","description":"muted","full_description":"B muted"},
 {"id":"spec/b.rb[1:2]","file_path":"spec/b.rb","status":"pending"}]`, 4, 0))
	retry, owners := r.retries()
	if len(retry) != 1 || retry[0].Format != "example" || retry[0].Identifier != "spec/a.rb[1:2]" || !reflect.DeepEqual(owners, []int{0}) {
		t.Fatalf("retry=%+v owners=%v", retry, owners)
	}
	r.absorb(retry, owners, true, poolReport(`[{"id":"spec/a.rb[1:2]","file_path":"spec/a.rb","status":"passed","description":"is expected to pass","full_description":"A is expected to pass"}]`, 1, 0))
	if got := r.final(); !reflect.DeepEqual(got, []api.AttemptResult{{AttemptID: "a", Result: "passed"}, {AttemptID: "b", Result: "passed"}}) {
		t.Fatal(got)
	}
}

func TestPoolResultsRSpecRetryDoesNotMatchDifferentIDWithSameName(t *testing.T) {
	test := plan.TestCase{Format: "file", Path: "spec/a.rb"}
	r := newPoolResults([]api.LeaseAttempt{{ID: "a", Selector: test}}, nil)
	r.absorb([]plan.TestCase{test}, []int{0}, false, poolReport(`[{"id":"spec/a.rb[1:1]","file_path":"spec/a.rb","status":"failed","description":"works","full_description":"A works"}]`, 1, 0))
	retry, owners := r.retries()
	r.absorb(retry, owners, true, poolReport(`[{"id":"spec/a.rb[1:2]","file_path":"spec/a.rb","status":"passed","description":"works","full_description":"A works"}]`, 1, 0))
	if got := r.final(); !reflect.DeepEqual(got, []api.AttemptResult{{AttemptID: "a", Result: "errored"}}) {
		t.Fatalf("different example satisfied retry: %v", got)
	}
}

func TestPoolResultsSharedExampleBelongsToOwningSpec(t *testing.T) {
	tests := []plan.TestCase{
		{Format: "file", Path: "spec/specs_with_shared_examples_spec.rb"},
		{Format: "file", Path: "spec/spells/expelliarmus_spec.rb"},
	}
	r := newPoolResults([]api.LeaseAttempt{{ID: "shared", Selector: tests[0]}, {ID: "spell", Selector: tests[1]}}, nil)
	r.absorb(tests, []int{0, 1}, false, poolReport(`[
{"id":"./spec/specs_with_shared_examples_spec.rb[1:1:1]","file_path":"./spec/shared_examples.rb","status":"passed"},
{"id":"./spec/spells/expelliarmus_spec.rb[1:1]","file_path":"./spec/spells/expelliarmus_spec.rb","status":"passed"}]`, 2, 0))
	if got := r.final(); !reflect.DeepEqual(got, []api.AttemptResult{{AttemptID: "shared", Result: "passed"}, {AttemptID: "spell", Result: "passed"}}) {
		t.Fatalf("shared example marked both attempts errored: %v", got)
	}
	r.absorb(tests[:1], []int{0}, false, poolReport(`[{"id":"spec/specs_with_shared_examples_spec.rb.old[1:1]","file_path":"spec/specs_with_shared_examples_spec.rb.old","status":"passed"}]`, 1, 0))
	if r.final()[0].Result != "errored" {
		t.Fatal("matched an unrelated file prefix")
	}
}

func TestPoolResultsMatchCanonicalFileSelectors(t *testing.T) {
	for _, test := range []plan.TestCase{
		{Format: "file", Path: "./spec/a_spec.rb"},
		{Format: "selector", Value: "./spec/a_spec.rb"},
	} {
		r := newPoolResults([]api.LeaseAttempt{{ID: "attempt", Selector: test}}, nil)
		r.absorb([]plan.TestCase{test}, []int{0}, false, poolReport(`[{"id":"./spec/a_spec.rb[1:1]","file_path":"./spec/a_spec.rb","status":"passed"}]`, 1, 0))
		if got := r.final(); !reflect.DeepEqual(got, []api.AttemptResult{{AttemptID: "attempt", Result: "passed"}}) {
			t.Fatalf("%s target with ./ prefix did not match canonical report selector: %v", test.Format, got)
		}
	}
}

func TestPoolResultMatchesExampleByLocationWithID(t *testing.T) {
	test := plan.TestCase{Format: "example", Path: "spec/a_spec.rb:7"}
	r := newPoolResults([]api.LeaseAttempt{{ID: "attempt", Selector: test}}, nil)
	r.absorb([]plan.TestCase{test}, []int{0}, false, poolReport(`[{"id":"./spec/a_spec.rb[1:2]","file_path":"./spec/a_spec.rb","line_number":7,"status":"failed"}]`, 1, 0))
	if got := r.final(); !reflect.DeepEqual(got, []api.AttemptResult{{AttemptID: "attempt", Result: "failed"}}) {
		t.Fatalf("file:line selector did not match reported example: %v", got)
	}
}

func TestPoolResultMatchesExampleByTestEngineIdentity(t *testing.T) {
	test := plan.TestCase{Format: "example", Identifier: "./spec/a_spec.rb[1:2]", Path: "./spec/a_spec.rb[1:2]", Scope: "A", Name: "works"}
	r := newPoolResults([]api.LeaseAttempt{{ID: "attempt", Selector: test}}, nil)
	r.absorb([]plan.TestCase{test}, []int{0}, false, poolReport(`[{"id":"spec/a_spec.rb[2:3]","file_path":"spec/a_spec.rb","status":"failed","description":"works","full_description":"A works"}]`, 1, 0))
	if got := r.final(); !reflect.DeepEqual(got, []api.AttemptResult{{AttemptID: "attempt", Result: "failed"}}) {
		t.Fatalf("canonical scope and name did not match example with a different runner identifier: %v", got)
	}
}

func TestPoolResultsConservativeReports(t *testing.T) {
	for _, tc := range []struct {
		name, examples string
		count, loads   int
		format         plan.TestCaseFormat
		want           string
	}{
		{"empty file", "[]", 0, 0, "file", "passed"},
		{"empty example", "[]", 0, 0, "example", "errored"},
		{"load error", "[]", 0, 1, "file", "errored"},
		{"unmapped", `[{"id":"other[1]","file_path":"other","status":"passed"}]`, 1, 0, "file", "errored"},
		{"unknown status", `[{"id":"a[1]","file_path":"a","status":"unknown"}]`, 1, 0, "file", "errored"},
		{"failure", `[{"id":"a[1]","file_path":"a","status":"failed"}]`, 1, 0, "file", "failed"},
		{"failure and load error", `[{"id":"a[1]","file_path":"a","status":"failed"}]`, 1, 1, "file", "failed"},
		{"incomplete summary", "[]", 1, 0, "file", "errored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			test := plan.TestCase{Format: tc.format, Path: "a"}
			r := newPoolResults([]api.LeaseAttempt{{ID: "attempt", Selector: test}}, nil)
			r.absorb([]plan.TestCase{test}, []int{0}, false, poolReport(tc.examples, tc.count, tc.loads))
			if got := r.final()[0].Result; got != tc.want {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
	for _, raw := range []string{`{}`, `{"examples":null,"summary":{}}`, `null`, `{"examples":[]} `, `{"examples":[],"summary":{}}`} {
		r := newPoolResults([]api.LeaseAttempt{{ID: "attempt"}}, nil)
		r.absorb([]plan.TestCase{{Format: "file", Path: "a"}}, []int{0}, false, runnerexec.Result{Status: "completed", ReportFormat: "rspec-json", Report: json.RawMessage(raw)})
		if r.final()[0].Result != "errored" {
			t.Fatalf("accepted %s", raw)
		}
	}
	r := newPoolResults([]api.LeaseAttempt{{ID: "attempt"}}, nil)
	r.absorb([]plan.TestCase{{Format: "file", Path: "a"}}, []int{0}, false, runnerexec.Result{Status: "completed", ReportFormat: "unrecognized", Report: json.RawMessage(`{"examples":[],"summary":{"example_count":0}}`)})
	if r.final()[0].Result != "errored" {
		t.Fatal("unsupported report format was treated as a passing empty file")
	}
}

func TestPoolLoadErrorStillRetriesFailureWithPathFallback(t *testing.T) {
	test := plan.TestCase{Format: "file", Path: "a"}
	r := newPoolResults([]api.LeaseAttempt{{ID: "original", Selector: test}}, nil)
	r.absorb([]plan.TestCase{test}, []int{0}, false, poolReport(`[{"file_path":"./a","line_number":12,"status":"failed"}]`, 1, 1))
	retry, owners := r.retries()
	if len(retry) != 1 || retry[0].Identifier != "" || retry[0].Path != "a:12" || retry[0].Format != "example" {
		t.Fatal(retry)
	}
	r.absorb(retry, owners, true, poolReport(`[{"file_path":"a","line_number":12,"status":"passed"}]`, 1, 0))
	if r.final()[0].Result != "errored" {
		t.Fatal("load error was hidden by passing retry")
	}
}

func TestPoolSummaryReportsOnlyFinalFailuresAndErroredAttempts(t *testing.T) {
	tests := []plan.TestCase{
		{Format: "file", Path: "spec/a_spec.rb"},
		{Format: "file", Path: "spec/b_spec.rb"},
		{Format: "example", Identifier: "spec/missing_spec.rb[1:1]", Path: "spec/missing_spec.rb[1:1]", Scope: "Missing", Name: "example"},
		{Format: "example", Identifier: "spec/example_spec.rb[1:1]", Path: "spec/example_spec.rb[1:1]", Scope: "Example", Name: "fails"},
	}
	r := newPoolResults([]api.LeaseAttempt{
		{ID: "file-attempt", Selector: tests[0]},
		{ID: "another-file-attempt", Selector: tests[1]},
		{ID: "missing-attempt", Selector: tests[2]},
		{ID: "example-attempt", Selector: tests[3]},
	}, []plan.TestCase{{Scope: "Suite", Name: "muted"}})
	r.absorb(tests, []int{0, 1, 2, 3}, false, poolReport(`[
{"id":"spec/a_spec.rb[1:1]","file_path":"spec/a_spec.rb","line_number":10,"status":"failed","description":"passes on retry","full_description":"Suite passes on retry"},
{"id":"spec/a_spec.rb[1:2]","file_path":"spec/a_spec.rb","line_number":20,"status":"failed","description":"still fails","full_description":"Suite still fails"},
{"id":"spec/a_spec.rb[1:3]","file_path":"spec/a_spec.rb","line_number":30,"status":"failed","description":"muted","full_description":"Suite muted"},
{"id":"spec/b_spec.rb[1:1]","file_path":"spec/b_spec.rb","line_number":35,"status":"failed","description":"another failure","full_description":"Suite another failure"},
{"id":"spec/example_spec.rb[1:1]","file_path":"spec/example_spec.rb","line_number":40,"status":"failed","description":"fails","full_description":"Example fails"}]`, 5, 0))
	retries, owners := r.retries()
	if len(retries) != 4 {
		t.Fatalf("retries=%v, want four unmuted examples", retries)
	}
	r.absorb(retries, owners, true, poolReport(`[
{"id":"spec/a_spec.rb[1:1]","file_path":"spec/a_spec.rb","line_number":10,"status":"passed","description":"passes on retry","full_description":"Suite passes on retry"},
{"id":"spec/a_spec.rb[1:2]","file_path":"spec/a_spec.rb","line_number":20,"status":"failed","description":"still fails","full_description":"Suite still fails"},
{"id":"spec/b_spec.rb[1:1]","file_path":"spec/b_spec.rb","line_number":35,"status":"failed","description":"another failure","full_description":"Suite another failure"},
{"id":"spec/example_spec.rb[1:1]","file_path":"spec/example_spec.rb","line_number":40,"status":"failed","description":"fails","full_description":"Example fails"}]`, 4, 0))

	source := newPoolSource(func() {})
	source.recordSettled(r)
	source.recordSettled(r) // replayed/repeated batches must not duplicate output
	var output bytes.Buffer
	printPoolSummary(&output, []*poolSource{source}, errors.New("pool failed"))
	got := output.String()
	for _, want := range []string{
		"+++ ========== Buildkite Test Engine Pool Summary ==========",
		"❌ Failed Entries:",
		"- spec/a_spec.rb:",
		"  - Suite still fails (spec/a_spec.rb:20)",
		"\n\n- spec/b_spec.rb:\n  - Suite another failure (spec/b_spec.rb:35)",
		"\n\n- Example fails (spec/example_spec.rb:40)\n",
		"🚨 Errored Attempts:",
		"- spec/missing_spec.rb[1:1] (attempt missing-attempt)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"passes on retry", "Suite muted"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("summary contains final non-failure %q:\n%s", unwanted, got)
		}
	}
	if strings.Count(got, "Suite still fails") != 1 {
		t.Errorf("summary duplicated repeated failure:\n%s", got)
	}
}

func TestPoolSummaryKeepsSameNamedExamplesWithDifferentRunnableIDs(t *testing.T) {
	tests := []runner.ReportedTest{
		{TestCase: plan.TestCase{Identifier: "spec/a_spec.rb[1:1]", Path: "spec/a_spec.rb[1:1]", Scope: "Suite", Name: "same name"}, Selector: "spec/a_spec.rb"},
		{TestCase: plan.TestCase{Identifier: "spec/a_spec.rb[1:2]", Path: "spec/a_spec.rb[1:2]", Scope: "Suite", Name: "same name"}, Selector: "spec/a_spec.rb"},
	}
	if tests[0].Key() == tests[1].Key() {
		t.Fatal("distinct runnable examples share a summary key")
	}
}

func TestPoolSummaryUsesOwningIdentifierForSharedExample(t *testing.T) {
	shared := runner.ReportedTest{
		TestCase: plan.TestCase{Identifier: "spec/owning_spec.rb[1:1]", Path: "spec/owning_spec.rb[1:1]", Scope: "Shared", Name: "works"},
		Selector: "spec/owning_spec.rb",
		Location: "spec/shared_examples.rb:12",
	}
	if got, want := reportedTestDescription(shared), "Shared works (spec/owning_spec.rb[1:1])"; got != want {
		t.Fatalf("description=%q, want %q", got, want)
	}
	shared.Location = ""
	if got, want := reportedTestDescription(shared), "Shared works (spec/owning_spec.rb[1:1])"; got != want {
		t.Fatalf("description without location=%q, want %q", got, want)
	}
}

func TestPoolTokenRefresh(t *testing.T) {
	calls := 0
	provider := refreshingPoolToken("", func(context.Context) (string, error) {
		calls++
		if calls == 3 {
			return "", errors.New("mint failed")
		}
		return []string{"first", "second"}[calls-1], nil
	}, 20*time.Millisecond)
	ctx := context.Background()
	first, _ := provider(ctx)
	cached, _ := provider(ctx)
	if first != "first" || cached != "first" || calls != 1 {
		t.Fatal("cache not used")
	}
	time.Sleep(15 * time.Millisecond)
	next, _ := provider(ctx)
	if next != "second" {
		t.Fatal(next)
	}
	time.Sleep(15 * time.Millisecond)
	if token, err := provider(ctx); token != "" || err == nil {
		t.Fatal("served stale token")
	}
}

func testPoolJWT(expires time.Time) string {
	return "header." + base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, expires.Unix()))) + ".signature"
}

func TestSuppliedPoolTokenInitialAndRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		initial := testPoolJWT(time.Now().Add(120 * time.Second))
		calls := 0
		provider := refreshingPoolToken(initial, func(context.Context) (string, error) {
			calls++
			return "new-token", nil
		}, time.Hour)
		ctx := context.Background()
		if got, _ := provider(ctx); got != initial {
			t.Fatal("supplied JWT was not used first")
		}
		if got, _ := provider(ctx); got != initial || calls != 0 {
			t.Fatal("renewed initial JWT too soon")
		}
		time.Sleep(70 * time.Second)
		if got, err := provider(ctx); err != nil || got != "new-token" || calls != 1 {
			t.Fatalf("renewal got %q, calls=%d, err=%v", got, calls, err)
		}
	})
}

func TestSuppliedPoolTokenUnknownExpiryRefreshesAfterInitialRequest(t *testing.T) {
	calls := 0
	provider := refreshingPoolToken("header.payload.signature", func(context.Context) (string, error) {
		calls++
		return "new-token", nil
	}, time.Hour)
	if got, err := provider(context.Background()); got != "header.payload.signature" || err != nil || calls != 0 {
		t.Fatalf("first token=%q, mint calls=%d, err=%v", got, calls, err)
	}
	if got, err := provider(context.Background()); got != "new-token" || err != nil || calls != 1 {
		t.Fatalf("second token=%q, mint calls=%d, err=%v", got, calls, err)
	}
}

func TestSuppliedPoolTokenFilterTestsWhenAgentUnavailable(t *testing.T) {
	const token = "header.payload.signature"
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/v2/analytics/organizations/org/suites/suite/test_plan/filter_tests" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("unexpected authenticated request %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"tests":[]}`)
	}))
	defer server.Close()
	mints := 0
	client := api.NewClient(api.ClientConfig{ServerBaseURL: server.URL, OrganizationSlug: "org", TokenProvider: refreshingPoolToken(token, func(context.Context) (string, error) {
		mints++
		return "", errors.New("Missing agent-access-token")
	}, time.Hour)})
	for range 2 {
		if _, err := client.FilterTests(context.Background(), "suite", api.FilterTestsParams{}); err != nil {
			t.Fatal(err)
		}
	}
	if requests != 2 || mints != 1 {
		t.Fatalf("filter requests=%d agent mints=%d, want 2 and 1", requests, mints)
	}
}

func TestSuppliedPoolTokenExpiredAndAgentUnavailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		initial := testPoolJWT(time.Now().Add(10 * time.Second))
		provider := refreshingPoolToken(initial, func(context.Context) (string, error) {
			return "", errors.New("Missing agent-access-token")
		}, time.Hour)
		if got, err := provider(context.Background()); got != initial || err != nil {
			t.Fatalf("initial token=%q err=%v", got, err)
		}
		time.Sleep(6 * time.Second)
		if got, err := provider(context.Background()); got != initial || err != nil {
			t.Fatalf("valid token after failed refresh=%q err=%v", got, err)
		}
		time.Sleep(5 * time.Second)
		if got, err := provider(context.Background()); got != "" || err == nil || !strings.Contains(err.Error(), "expired and agent refresh failed") {
			t.Fatalf("expired token=%q err=%v", got, err)
		}
	})
}

func TestSuppliedPoolTokenWithoutOIDCExpiresClearly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		initial := testPoolJWT(time.Now().Add(10 * time.Second))
		provider := refreshingPoolToken(initial, nil, 0)
		if got, err := provider(context.Background()); err != nil || got != initial {
			t.Fatal("supplied JWT not used without agent")
		}
		time.Sleep(6 * time.Second)
		if got, err := provider(context.Background()); err != nil || got != initial {
			t.Fatalf("token before expiry: %q, %v", got, err)
		}
		time.Sleep(5 * time.Second)
		if got, err := provider(context.Background()); got != "" || err == nil || !strings.Contains(err.Error(), "expired") {
			t.Fatalf("expired token: %q, %v", got, err)
		}
	})
}

// Playwright reruns a retried test's file:line in every project, so a project
// that fails on the retry fails the attempt, and so does a failure outside the
// lease, such as a setup project's.
func TestPoolResultsPlaywrightRetryRunsEveryProject(t *testing.T) {
	workDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	report := func(tests ...string) runnerexec.Result {
		var specs []string
		for _, test := range tests {
			fields := strings.Fields(test)
			file, project, status := fields[0], fields[1], fields[2]
			specs = append(specs, fmt.Sprintf(`{"title":"t","file":%q,"line":3,"tests":[{"projectName":%q,"status":%q}]}`, file, project, status))
		}
		return runnerexec.Result{Status: "completed", ReportFormat: "playwright-json", Report: json.RawMessage(fmt.Sprintf(`{"config":{"rootDir":%q},"suites":[{"title":"","specs":[%s]}]}`, workDir, strings.Join(specs, ",")))}
	}
	for _, tc := range []struct {
		name  string
		retry runnerexec.Result
		muted []plan.TestCase
		want  string
	}{
		{"failing project passes, another fails", report("a.spec.js alpha unexpected", "a.spec.js beta expected"), nil, "failed"},
		{"another project fails but is muted", report("a.spec.js alpha unexpected", "a.spec.js beta expected"), []plan.TestCase{{Scope: " alpha  t", Name: "t"}}, "passed"},
		{"every project passes", report("a.spec.js alpha expected", "a.spec.js beta expected"), nil, "passed"},
		{"another project cannot satisfy the retry", report("a.spec.js alpha expected"), nil, "errored"},
		{"setup fails", report("auth.setup.js setup unexpected", "a.spec.js alpha expected", "a.spec.js beta expected"), nil, "errored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tests := []plan.TestCase{{Format: plan.TestCaseFormatSelector, Value: "a.spec.js"}}
			r := newPoolResults([]api.LeaseAttempt{{ID: "a", Selector: tests[0]}}, tc.muted)
			r.absorb(tests, []int{0}, false, report("a.spec.js alpha expected", "a.spec.js beta unexpected"))
			retry, owners := r.retries()
			if len(retry) != 1 || retry[0].Scope != " beta  t" {
				t.Fatalf("retry=%+v", retry)
			}
			r.absorb(retry, owners, true, tc.retry)
			if got := r.final()[0].Result; got != tc.want {
				t.Fatalf("result=%s, want %s", got, tc.want)
			}
		})
	}
}

// buildkite-pytest keeps running a batch's other files when one fails to
// collect, so only that file's attempt errors.
func TestPoolResultsPytestCollectionError(t *testing.T) {
	file := func(path string) plan.TestCase { return plan.TestCase{Format: "selector", Value: path} }
	for _, tc := range []struct {
		name, broken string
		leased       plan.TestCase
		want         string
	}{
		{"leased file", "spells/test_broken.py", file("spells/test_broken.py"), "passed"},
		// A split-by-example pool leases a file's tests as examples.
		{"leased example", "spells/test_broken.py", plan.TestCase{Format: "example", Identifier: "spells/test_broken.py::test_one", Path: "spells/test_broken.py::test_one", Scope: "spells/test_broken.py", Name: "test_one"}, "passed"},
		// A package directory's error matches no leased file.
		{"package directory", "spells", file("spells/test_broken.py"), "errored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tests := []plan.TestCase{tc.leased, file("spells/test_ok.py"), file("test_sample.py")}
			r := newPoolResults([]api.LeaseAttempt{{ID: "broken", Selector: tests[0]}, {ID: "ok", Selector: tests[1]}, {ID: "sample", Selector: tests[2]}}, nil)
			r.absorb(tests, []int{0, 1, 2}, false, runnerexec.Result{Status: "completed", ReportFormat: "pytest-json", Report: json.RawMessage(fmt.Sprintf(`[
				{"scope":"","name":%q,"result":"failed","tags":{"test.pytest_collection_error":"true"}},
				{"scope":"spells/test_ok.py","name":"test_one","result":"passed"},
				{"scope":"test_sample.py::TestGroup","name":"test_two","result":"passed"}]`, tc.broken))})
			want := []api.AttemptResult{{AttemptID: "broken", Result: "errored"}, {AttemptID: "ok", Result: tc.want}, {AttemptID: "sample", Result: tc.want}}
			if got := r.final(); !reflect.DeepEqual(got, want) {
				t.Fatalf("results=%v, want %v", got, want)
			}
		})
	}
}
