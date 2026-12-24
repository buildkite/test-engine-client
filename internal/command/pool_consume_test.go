//go:build !windows

package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/runner"
	"github.com/buildkite/test-engine-client/v3/internal/runnerexec"
	"github.com/urfave/cli/v3"
)

// TestPoolConsumeJest runs real Jest commands against a fake Scheduler: a new
// command per lease and per local retry round, with muting and accounting.
func TestPoolConsumeJest(t *testing.T) {
	jest, err := filepath.Abs(filepath.Join("..", "runner", "testdata", "node_modules", ".bin", "jest"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, source := range map[string]string{
		"jest.config.js": `module.exports = {}`,
		// Fails on its first run only, so the local retry passes it.
		"flaky.test.js": `const fs = require('fs')
describe('flaky', () => {
  test('passes on retry', () => {
    const marker = __dirname + '/flaky.ran'
    if (!fs.existsSync(marker)) {
      fs.writeFileSync(marker, '')
      throw new Error('first run')
    }
  })
})`,
		"muted.test.js": `describe('muted', () => { test('fails', () => { throw new Error('muted') }) })`,
		// Top-level tests with the same name in two files: retries must match
		// each by file and run it again rather than report it skipped.
		"a.test.js": `test('renders', () => { throw new Error('a') })
test('renders twice', () => {})`,
		"b.test.js":      `test('renders', () => { throw new Error('b') })`,
		"broken.test.js": `boom()`,
		"ok.test.js":     `test('works', () => {})`,
		// A muted failure must not hide an error outside the file's tests.
		"hook.test.js": `describe('muted', () => {
  afterAll(() => { throw new Error('afterAll') })
  test('fails', () => { throw new Error('muted') })
})`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	attempt := func(id, path string) api.LeaseAttempt {
		return api.LeaseAttempt{ID: id, SelectorType: "test_plan_test_case_v1", Selector: plan.TestCase{Format: plan.TestCaseFormatSelector, Value: path}}
	}
	leases := [][]api.LeaseAttempt{
		{attempt("flaky", "flaky.test.js"), attempt("muted", "muted.test.js")},
		{attempt("a", "a.test.js"), attempt("b", "b.test.js")},
		// A file that doesn't load errors only its own attempt.
		{attempt("broken", "broken.test.js"), attempt("ok", "ok.test.js")},
		{attempt("hook", "hook.test.js")},
	}
	cfg := config.New()
	cfg.TestRunner = "jest"
	cfg.ResultPath = filepath.Join(dir, "jest.json")
	cfg.TestCommand = jest + " --runTestsByPath {{testExamples}} --json --testLocationInResults --outputFile {{resultPath}}"
	cfg.RetryCommand = jest + " --runTestsByPath {{testExamples}} --testNamePattern '{{testNamePattern}}' --json --testLocationInResults --outputFile {{resultPath}}"
	completed, uploads, err := consumeTestLeases(t, cfg, leases, "muted", 1)

	want := map[string][]api.AttemptResult{
		"lease-1": {{AttemptID: "flaky", Result: "passed"}, {AttemptID: "muted", Result: "passed"}},
		"lease-2": {{AttemptID: "a", Result: "failed"}, {AttemptID: "b", Result: "failed"}},
		"lease-3": {{AttemptID: "broken", Result: "errored"}, {AttemptID: "ok", Result: "passed"}},
		"lease-4": {{AttemptID: "hook", Result: "errored"}},
	}
	if !reflect.DeepEqual(completed, want) {
		t.Errorf("completed=%v, want %v", completed, want)
	}
	// Each lease runs once and lease 1 and 2 retry their failed tests once;
	// bktec uploads the report of every command.
	if uploads != 6 {
		t.Errorf("uploads=%d, want 6", uploads)
	}
	var coded cli.ExitCoder
	if err == nil || errors.As(err, &coded) || !strings.Contains(err.Error(), "passed attempts: 3; failed attempts: 2; errored attempts: 2") {
		t.Fatalf("err=%v, want an internal error counting every attempt", err)
	}
}

func consumeTestLeases(t *testing.T, cfg config.Config, leases [][]api.LeaseAttempt, mutedScope string, retries int) (map[string][]api.AttemptResult, int, error) {
	t.Helper()
	var mu sync.Mutex
	acquired, uploads := 0, 0
	completed := map[string][]api.AttemptResult{}
	names := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		base := "/v2/organizations/org/test-scheduler/pools/existing"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base:
			fmt.Fprintf(w, `{"id":"existing","state":"consuming","muted_tests":[{"scope":%q,"name":"fails"}]}`, mutedScope)
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases":
			if acquired == len(leases) {
				fmt.Fprint(w, `{"lease":null,"pool":{"state":"consumed"}}`)
				return
			}
			// The Scheduler uses the idempotency key as the lease ID.
			key := r.Header.Get("Idempotency-Key")
			names[key] = fmt.Sprintf("lease-%d", acquired+1)
			lease := api.Lease{ID: key, ExpiresAt: time.Now().Add(time.Minute), Attempts: leases[acquired]}
			acquired++
			_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease, "pool": map[string]string{"state": "consuming"}})
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases/complete":
			var body struct {
				Leases []struct {
					ID       string              `json:"lease_id"`
					Attempts []api.AttemptResult `json:"attempts"`
				} `json:"leases"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Leases) != 1 {
				t.Errorf("completion=%+v err=%v", body, err)
			}
			completed[names[body.Leases[0].ID]] = body.Leases[0].Attempts
			fmt.Fprint(w, `{}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/uploads":
			if r.Header.Get("Authorization") != "Token token=upload-token" {
				t.Errorf("upload authorization=%q", r.Header.Get("Authorization"))
			}
			uploads++
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer server.Close()

	cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug = "existing", "org", "suite"
	cfg.ServerBaseURL, cfg.UploadBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, server.URL, "header.payload.signature", false
	cfg.UploadResults, cfg.UploadToken = true, "upload-token"
	err := PoolConsume(t.Context(), &cfg, "", retries)
	return completed, uploads, err
}

func TestPoolConsumeDoesNotReuseSymlinkedReport(t *testing.T) {
	t.Chdir(t.TempDir())
	report := `{"testResults":[{"name":"a.test.js","status":"passed","assertionResults":[{"title":"works","status":"passed"}]}]}`
	if err := os.WriteFile("previous.json", []byte(report), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("previous.json", "report.json"); err != nil {
		t.Fatal(err)
	}
	cfg := config.New()
	cfg.TestRunner, cfg.ResultPath = "jest", "report.json"
	cfg.TestCommand = `sh -c 'touch ran; exit 1' sh {{resultPath}}`
	leases := [][]api.LeaseAttempt{{{
		ID: "a", SelectorType: "test_plan_test_case_v1", Selector: plan.TestCase{Format: plan.TestCaseFormatSelector, Value: "a.test.js"},
	}}}

	completed, uploads, err := consumeTestLeases(t, cfg, leases, "", 0)

	if want := []api.AttemptResult{{AttemptID: "a", Result: "errored"}}; err == nil || !reflect.DeepEqual(completed["lease-1"], want) {
		t.Errorf("completed=%v err=%v, want errored lease", completed, err)
	}
	if uploads != 0 {
		t.Errorf("uploads=%d, want 0", uploads)
	}
	if _, err := os.Stat("ran"); err != nil {
		t.Errorf("test command did not run: %v", err)
	}
	if _, err := os.Lstat("report.json"); !os.IsNotExist(err) {
		t.Errorf("stat report link: %v, want it removed", err)
	}
	if got, err := os.ReadFile("previous.json"); err != nil || string(got) != report {
		t.Errorf("report target contents=%q err=%v, want %q", got, err, report)
	}
}

func TestPoolConsumeVitest(t *testing.T) {
	vitest, err := filepath.Abs(filepath.Join("..", "runner", "testdata", "node_modules", ".bin", "vitest"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Chdir(dir)
	for name, source := range map[string]string{
		// The nested test fails on its first run only, so the local retry passes
		// it. Its sibling fails if it runs again, so the retry must match the
		// failed test's full name exactly, in Vitest 4 and 5.
		"flaky.test.js": `const fs = require('fs')
describe('cart', () => describe('coupon', () => {
  test('applies', () => {
    if (!fs.existsSync('flaky.ran')) {
      fs.writeFileSync('flaky.ran', '')
      throw Error('first run')
    }
  })
  test('applies twice', () => {
    if (fs.existsSync('sibling.ran')) throw Error('ran again')
    fs.writeFileSync('sibling.ran', '')
  })
}))`,
		"ok.test.js":      `test('same name', () => {})`,
		"failed.test.js":  `test('same name', () => { throw Error('failed') })`,
		"muted.test.js":   `describe('outer', () => describe('inner', () => test('fails', () => { throw Error('muted') })))`,
		"skipped.test.js": `test.skip('later', () => {})`,
		"broken.test.js":  `throw Error('load error')`,
		// A muted failure must not hide an error outside the file's tests.
		"teardown.test.js": `afterAll(() => { throw Error('afterAll') })
describe('outer', () => describe('inner', () => test('fails', () => { throw Error('muted') })))`,
		"unassigned.test.js": `throw Error('outside the lease')`,
	} {
		if err := os.WriteFile(name, []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	attempt := func(id, path string) api.LeaseAttempt {
		return api.LeaseAttempt{ID: id, SelectorType: "test_plan_test_case_v1", Selector: plan.TestCase{Format: plan.TestCaseFormatSelector, Value: path}}
	}
	leases := [][]api.LeaseAttempt{
		{attempt("flaky", "flaky.test.js"), attempt("muted", "./muted.test.js")},
		{attempt("ok", "ok.test.js"), attempt("failed", "failed.test.js"), attempt("skipped", "skipped.test.js")},
		{attempt("broken", "broken.test.js"), attempt("missing", "missing.test.js"), attempt("teardown", "teardown.test.js")},
	}
	cfg := config.New()
	cfg.TestRunner = "vitest"
	cfg.ResultPath = filepath.Join(dir, "vitest.json")
	cfg.TestCommand = vitest + " run --globals {{testExamples}} --reporter=json --outputFile {{resultPath}}"
	cfg.RetryCommand = vitest + " run --globals {{testExamples}} --testNamePattern '{{testNamePattern}}' --reporter=json --outputFile {{resultPath}}"
	completed, uploads, err := consumeTestLeases(t, cfg, leases, "outer inner", 1)

	want := map[string][]api.AttemptResult{
		"lease-1": {{AttemptID: "flaky", Result: "passed"}, {AttemptID: "muted", Result: "passed"}},
		"lease-2": {{AttemptID: "ok", Result: "passed"}, {AttemptID: "failed", Result: "failed"}, {AttemptID: "skipped", Result: "passed"}},
		"lease-3": {{AttemptID: "broken", Result: "errored"}, {AttemptID: "missing", Result: "errored"}, {AttemptID: "teardown", Result: "errored"}},
	}
	if !reflect.DeepEqual(completed, want) {
		t.Errorf("completed=%v, want %v", completed, want)
	}
	// Each lease runs once and lease 1 and 2 retry their failed tests once.
	if uploads != 5 {
		t.Errorf("uploads=%d, want 5", uploads)
	}
	if err == nil || !strings.Contains(err.Error(), "passed attempts: 4; failed attempts: 1; errored attempts: 3") {
		t.Fatalf("err=%v, want every attempt counted", err)
	}
}

// TestPoolConsumePlaywright runs real Playwright commands with two projects
// and a setup project against a fake Scheduler. Each leased file runs in both
// projects, and its attempt accounts for both.
func TestPoolConsumePlaywright(t *testing.T) {
	modules, err := filepath.Abs(filepath.Join("..", "runner", "testdata", "node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(modules, filepath.Join(dir, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "tests"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, source := range map[string]string{
		// Spec files are reported relative to testDir, not the working directory.
		"playwright.config.js": `module.exports = {
  testDir: './tests',
  reporter: [['json', { outputFile: './results.json' }]],
  projects: [
    { name: 'setup', testMatch: /.*\.setup\.js/ },
    { name: 'alpha', dependencies: ['setup'] },
    { name: 'beta', dependencies: ['setup'] },
  ],
}`,
		// Setup runs with every command, whichever files are leased.
		"tests/auth.setup.js": `const { test } = require('@playwright/test')
test('authenticate', () => {
  if (require('fs').existsSync(__dirname + '/../fail-setup')) throw new Error('setup')
})`,
		// Fails in beta on its first run only, so the local retry passes it.
		"tests/flaky.spec.js": `const { test } = require('@playwright/test')
test('passes on retry', ({}, info) => {
  const marker = __dirname + '/../flaky.' + info.project.name
  if (info.project.name === 'beta' && !require('fs').existsSync(marker)) {
    require('fs').writeFileSync(marker, '')
    throw new Error('first run')
  }
})`,
		// Muted only in beta.
		"tests/muted.spec.js": `const { test } = require('@playwright/test')
test('fails', ({}, info) => { if (info.project.name === 'beta') throw new Error('muted') })`,
		"tests/failed.spec.js": `const { test } = require('@playwright/test')
test.describe('group', () => {
  test('fails', ({}, info) => { if (info.project.name === 'alpha') throw new Error('alpha') })
})`,
		// The first test fails on its first run only, which skips the second.
		// The second test never runs until the first passes, so a passing retry
		// of the first must not pass the file.
		"tests/serial.spec.js": `const { test } = require('@playwright/test')
test.describe.serial('serial', () => {
  test('flaky', ({}, info) => {
    const marker = __dirname + '/../serial.' + info.project.name
    if (!require('fs').existsSync(marker)) {
      require('fs').writeFileSync(marker, '')
      throw new Error('first run')
    }
  })
  test('fails', () => { throw new Error('fails') })
})`,
		"tests/broken.spec.js": `boom()`,
		// Fails on its first run only, so it passes only if the run after
		// broken.spec.js fails to load keeps its local retry.
		"tests/flaky-after-broken.spec.js": `const { test } = require('@playwright/test')
test('passes on retry', ({}, info) => {
  const marker = __dirname + '/../flaky-after-broken.' + info.project.name
  if (!require('fs').existsSync(marker)) {
    require('fs').writeFileSync(marker, '')
    throw new Error('first run')
  }
})`,
		// Playwright locates the load error in the helper, which isn't leased.
		"broken-helper.js":     `boom()`,
		"tests/helper.spec.js": `require('../broken-helper.js')`,
		// A test skipped on purpose doesn't affect the file's attempt.
		"tests/ok.spec.js": `const { test } = require('@playwright/test')
test('works', () => {})
test.skip('not yet', () => {})`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	attempt := func(id, path string) api.LeaseAttempt {
		return api.LeaseAttempt{ID: id, SelectorType: "test_plan_test_case_v1", Selector: plan.TestCase{Format: plan.TestCaseFormatSelector, Value: path}}
	}
	leases := [][]api.LeaseAttempt{
		{attempt("flaky", "tests/flaky.spec.js"), attempt("muted", "tests/muted.spec.js"), attempt("serial", "tests/serial.spec.js")},
		// A failure in one project fails the test's attempt.
		{attempt("failed", "tests/failed.spec.js"), attempt("ok", "tests/ok.spec.js")},
		// Playwright runs no tests when a file doesn't load, so the other files
		// run again without it.
		{attempt("broken", "tests/broken.spec.js"), attempt("ok-after-broken", "tests/ok.spec.js"), attempt("flaky-after-broken", "tests/flaky-after-broken.spec.js")},
		// A load error outside the leased files errors them all.
		{attempt("helper", "tests/helper.spec.js"), attempt("ok-after-helper", "tests/ok.spec.js")},
		// A failed setup skips the tests that depend on it.
		{attempt("ok-after-setup", "tests/ok.spec.js")},
	}
	var mu sync.Mutex
	acquired := 0
	completed := map[string][]api.AttemptResult{}
	names := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		base := "/v2/organizations/org/test-scheduler/pools/existing"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base:
			fmt.Fprint(w, `{"id":"existing","state":"consuming","muted_tests":[{"scope":" beta muted.spec.js fails","name":"fails"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases":
			if acquired == len(leases) {
				fmt.Fprint(w, `{"lease":null,"pool":{"state":"consumed"}}`)
				return
			}
			if acquired == 4 {
				if err := os.WriteFile(filepath.Join(dir, "fail-setup"), nil, 0600); err != nil {
					t.Error(err)
				}
			}
			// The Scheduler uses the idempotency key as the lease ID.
			key := r.Header.Get("Idempotency-Key")
			names[key] = fmt.Sprintf("lease-%d", acquired+1)
			lease := api.Lease{ID: key, ExpiresAt: time.Now().Add(time.Minute), Attempts: leases[acquired]}
			acquired++
			_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease, "pool": map[string]string{"state": "consuming"}})
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases/complete":
			var body struct {
				Leases []struct {
					ID       string              `json:"lease_id"`
					Attempts []api.AttemptResult `json:"attempts"`
				} `json:"leases"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Leases) != 1 {
				t.Errorf("completion=%+v err=%v", body, err)
			}
			completed[names[body.Leases[0].ID]] = body.Leases[0].Attempts
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer server.Close()

	cfg := config.New()
	cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug, cfg.TestRunner = "existing", "org", "suite", "playwright"
	cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
	cfg.ResultPath = filepath.Join(dir, "results.json")
	cfg.TestCommand = filepath.Join(modules, ".bin", "playwright") + " test"
	err = PoolConsume(context.Background(), &cfg, "", 1)

	want := map[string][]api.AttemptResult{
		"lease-1": {{AttemptID: "flaky", Result: "passed"}, {AttemptID: "muted", Result: "passed"}, {AttemptID: "serial", Result: "errored"}},
		"lease-2": {{AttemptID: "failed", Result: "failed"}, {AttemptID: "ok", Result: "passed"}},
		"lease-3": {{AttemptID: "broken", Result: "errored"}, {AttemptID: "ok-after-broken", Result: "passed"}, {AttemptID: "flaky-after-broken", Result: "passed"}},
		"lease-4": {{AttemptID: "helper", Result: "errored"}, {AttemptID: "ok-after-helper", Result: "errored"}},
		"lease-5": {{AttemptID: "ok-after-setup", Result: "errored"}},
	}
	if !reflect.DeepEqual(completed, want) {
		t.Errorf("completed=%v, want %v", completed, want)
	}
	if err == nil || !strings.Contains(err.Error(), "passed attempts: 5; failed attempts: 1; errored attempts: 5") {
		t.Fatalf("err=%v, want every attempt counted", err)
	}
}

// TestPoolConsumePytest runs real pytest commands against a fake Scheduler,
// with buildkite-test-collector's JSON report and with JUnit XML.
func TestPoolConsumePytest(t *testing.T) {
	if err := exec.Command("python", "-c", "import pytest, buildkite_test_collector").Run(); err != nil {
		t.Skip("pytest and buildkite-test-collector Python packages are not installed")
	}
	for _, tc := range []struct{ name, report, scope string }{
		{"json", "--json={{resultPath}}", "tests/test_%s.py"},
		// JUnit XML reports the scope as the classname.
		{"junit", "--junit-xml={{resultPath}}", "tests.test_%s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "tests"), 0700); err != nil {
				t.Fatal(err)
			}
			for name, source := range map[string]string{
				// Node IDs are relative to pytest's rootdir.
				"pytest.ini": "[pytest]\n",
				// Fails on its first run only, so the local retry of its node ID passes it.
				"tests/test_flaky.py": `import os, pytest
@pytest.mark.parametrize("v", [1, 2])
def test_param(v):
    marker = os.path.join(os.path.dirname(__file__), "..", "flaky.ran")
    if v == 2 and not os.path.exists(marker):
        open(marker, "w").close()
        assert False
`,
				"tests/test_muted.py":  "def test_fails():\n    assert False\n",
				"tests/test_failed.py": "class TestGroup:\n    def test_fails(self):\n        assert False\n",
				"tests/test_broken.py": "boom()\n",
				"tests/test_ok.py":     "def test_works():\n    pass\n",
				// A leased test runs with the test command, not the retry command.
				"tests/test_example.py": "import os\ndef test_leased():\n    assert 'BKTEC_RETRY' not in os.environ\n",
				// JUnit XML reports a module-level skip without a classname.
				"tests/test_skipped.py": "import pytest\npytest.skip('not yet', allow_module_level=True)\n",
				// Fails on its first run only, then pytest is interrupted, which
				// errors the file even though the retry passes.
				"tests/test_exit.py": `import os, pytest
def test_flaky():
    marker = os.path.join(os.path.dirname(__file__), "..", "exit.ran")
    if not os.path.exists(marker):
        open(marker, "w").close()
        assert False
def test_exit():
    pytest.exit("interrupted")
`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(dir)

			attempt := func(id, path string) api.LeaseAttempt {
				return api.LeaseAttempt{ID: id, SelectorType: "test_plan_test_case_v1", Selector: plan.TestCase{Format: plan.TestCaseFormatSelector, Value: path}}
			}
			example := api.LeaseAttempt{ID: "example", SelectorType: "test_plan_test_case_v1", Selector: plan.TestCase{
				Format: plan.TestCaseFormatExample, Identifier: "tests/test_example.py::test_leased", Path: "tests/test_example.py::test_leased",
				Scope: fmt.Sprintf(tc.scope, "example"), Name: "test_leased",
			}}
			leases := [][]api.LeaseAttempt{
				{attempt("flaky", "tests/test_flaky.py"), attempt("muted", "./tests/test_muted.py")},
				{attempt("failed", "tests/test_failed.py"), attempt("ok", "tests/test_ok.py"), attempt("skipped", "tests/test_skipped.py")},
				// pytest runs no tests after a collection error.
				{attempt("broken", "tests/test_broken.py"), attempt("ok-after-broken", "tests/test_ok.py")},
				{example},
				{attempt("exit", "tests/test_exit.py")},
			}
			var mu sync.Mutex
			acquired := 0
			completed := map[string][]api.AttemptResult{}
			names := map[string]string{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				base := "/v2/organizations/org/test-scheduler/pools/existing"
				switch {
				case r.Method == http.MethodGet && r.URL.Path == base:
					fmt.Fprintf(w, `{"id":"existing","state":"consuming","muted_tests":[{"scope":%q,"name":"test_fails"}]}`, fmt.Sprintf(tc.scope, "muted"))
				case r.Method == http.MethodPost && r.URL.Path == base+"/leases":
					if acquired == len(leases) {
						fmt.Fprint(w, `{"lease":null,"pool":{"state":"consumed"}}`)
						return
					}
					// The Scheduler uses the idempotency key as the lease ID.
					key := r.Header.Get("Idempotency-Key")
					names[key] = fmt.Sprintf("lease-%d", acquired+1)
					lease := api.Lease{ID: key, ExpiresAt: time.Now().Add(time.Minute), Attempts: leases[acquired]}
					acquired++
					_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease, "pool": map[string]string{"state": "consuming"}})
				case r.Method == http.MethodPost && r.URL.Path == base+"/leases/complete":
					var body struct {
						Leases []struct {
							ID       string              `json:"lease_id"`
							Attempts []api.AttemptResult `json:"attempts"`
						} `json:"leases"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Leases) != 1 {
						t.Errorf("completion=%+v err=%v", body, err)
					}
					completed[names[body.Leases[0].ID]] = body.Leases[0].Attempts
					fmt.Fprint(w, `{}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusNotFound)
				}
			}))
			defer server.Close()

			cfg := config.New()
			cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug, cfg.TestRunner = "existing", "org", "suite", "pytest"
			cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
			cfg.ResultPath = filepath.Join(dir, "results")
			cfg.TestCommand = "python -m pytest -p no:cacheprovider {{testExamples}} " + tc.report
			cfg.RetryCommand = "env BKTEC_RETRY=1 " + cfg.TestCommand
			err := PoolConsume(context.Background(), &cfg, "", 1)

			want := map[string][]api.AttemptResult{
				"lease-1": {{AttemptID: "flaky", Result: "passed"}, {AttemptID: "muted", Result: "passed"}},
				"lease-2": {{AttemptID: "failed", Result: "failed"}, {AttemptID: "ok", Result: "passed"}, {AttemptID: "skipped", Result: "passed"}},
				"lease-3": {{AttemptID: "broken", Result: "errored"}, {AttemptID: "ok-after-broken", Result: "errored"}},
				"lease-4": {{AttemptID: "example", Result: "passed"}},
				"lease-5": {{AttemptID: "exit", Result: "errored"}},
			}
			if !reflect.DeepEqual(completed, want) {
				t.Errorf("completed=%v, want %v", completed, want)
			}
			if err == nil || !strings.Contains(err.Error(), "passed attempts: 5; failed attempts: 1; errored attempts: 3") {
				t.Fatalf("err=%v, want every attempt counted", err)
			}
		})
	}
}

func TestRunPoolCommandRequiresUsableReport(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		wantStatus   string
		wroteReport  bool
	}{
		{"report with failures", `printf '%s' '{"testResults":[{"name":"a.test.js","status":"failed","assertionResults":[{"status":"failed","title":"t","ancestorTitles":[]}]}]}' > "$2"; exit 1`, "completed", true},
		{"no report", `exit 0`, "errored", false},
		// Like bktec run, Jest failing outside its tests, such as on a coverage
		// threshold, fails even when every test passed.
		{"non-zero exit without failures", `printf '%s' '{"testResults":[{"name":"a.test.js","status":"passed","assertionResults":[{"status":"passed","title":"t","ancestorTitles":[]}]}]}' > "$2"; exit 1`, "errored", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resultPath := filepath.Join(t.TempDir(), "jest.json")
			// A previous lease's report must not be reused.
			if err := os.WriteFile(resultPath, []byte(`{"testResults":[]}`), 0600); err != nil {
				t.Fatal(err)
			}
			testRunner := runner.NewJest(runner.RunnerConfig{
				TestCommand: fmt.Sprintf("sh -c %q sh {{testExamples}} {{resultPath}}", tc.script),
				ResultPath:  resultPath,
			})
			batch := runnerexec.Batch{ID: "b_1", Tests: []plan.TestCase{{Format: plan.TestCaseFormatSelector, Value: "a.test.js"}}}
			got, wroteReport := runPoolCommand(context.Background(), testRunner, batch, false)
			if got.Status != tc.wantStatus {
				t.Fatalf("status=%q, want %q", got.Status, tc.wantStatus)
			}
			if wroteReport != tc.wroteReport {
				t.Errorf("wrote report=%t, want %t", wroteReport, tc.wroteReport)
			}
		})
	}
}

// Playwright only stops its webServer on SIGINT, so commands are interrupted
// rather than terminated.
func TestRunPoolProcessInterruptsCommand(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "interrupted")
	cmd := exec.Command("sh", "-c", `trap 'touch "$1"; exit 1' INT; while :; do sleep 0.1; done`, "sh", marker)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = runPoolProcess(ctx, cmd)
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("command was not interrupted with SIGINT")
	}
}

// A wrapper such as npx exits on SIGTERM while the test runner it started
// keeps running, so stopping a command must stop its descendants too.
func TestRunPoolProcessStopsDescendants(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "still-running")
	cmd := exec.Command("sh", "-c", `(sleep 1; touch "$1") & wait`, "sh", marker)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := runPoolProcess(ctx, cmd); err == nil {
		t.Fatal("stopped command exited cleanly")
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("descendant kept running after the command was stopped")
	}
}
