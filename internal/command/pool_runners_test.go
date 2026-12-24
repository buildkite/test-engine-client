package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/runnerexec"
)

// Use the real lease client with a virtual clock for polling and retries.
type poolTransport func(*http.Request) (int, string)

func (f poolTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	status, body := f(r)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestPoolIdlePoll(t *testing.T) {
	const exit = `{"lease":null,"pool":{"id":"pool","state":"consuming"},"worker_action":"exit"}`
	const wait = `{"lease":null,"pool":{"id":"pool","state":"consuming"}}`
	for _, tc := range []struct {
		name        string
		firstStatus int
		firstBody   string
		secondBody  string
		wantDelay   time.Duration
	}{
		{"no action", 200, wait, exit, 7 * time.Second},
		{"rate limited then stale exit", 429, `{"reset":30,"worker_action":"exit"}`, exit, 37 * time.Second},
		{"partial response then no action", 200, `{"worker_action":"exit","pool":{"state":1}}`, wait, 7 * time.Second},
		{"older scheduler", 422, `{"message":"request body may contain only lease_ttl_seconds"}`, wait, 7 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old := http.DefaultTransport
				defer func() { http.DefaultTransport = old }()
				calls := 0
				http.DefaultTransport = poolTransport(func(r *http.Request) (int, string) {
					calls++
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					want := map[string]any{"lease_ttl_seconds": float64(180)}
					if tc.firstStatus != 422 || calls == 1 {
						want["job_idle"], want["parallel_job_index"] = true, float64(4)
					}
					if !reflect.DeepEqual(body, want) {
						t.Errorf("poll %d: %v, want %v", calls, body, want)
					}
					switch calls {
					case 1:
						return tc.firstStatus, tc.firstBody
					case 2:
						return 200, tc.secondBody
					default:
						return 200, `{"lease":null,"pool":{"state":"consumed"}}`
					}
				})
				client := api.NewClient(api.ClientConfig{ServerBaseURL: "https://example.org", LeaseTTLSeconds: 180})
				job := &idleScheduler{Client: client, index: 4, exit: make(chan struct{})}
				start := time.Now()
				err := runPoolRunners(t.Context(), job, api.Pool{ID: "pool", State: "consuming"}, 0, 0, 3, leaseLog, pollUntilDone, nil)
				if elapsed := time.Since(start); err != nil || elapsed < tc.wantDelay || elapsed >= tc.wantDelay+time.Second {
					t.Fatalf("elapsed %s, calls %d, err %v", elapsed, calls, err)
				}
			})
		})
	}
}

func pollUntilDone(ctx context.Context, s *poolSource) error {
	s.Connected()
	for ctx.Err() == nil {
		batch, reason, err := s.Next()
		if err != nil || reason != "" {
			return err
		}
		if batch != nil {
			if err := s.Dispatched(*batch); err != nil {
				return err
			}
			passBatch(s, *batch)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return ctx.Err()
}

func TestPoolIdleExitWaitsForPrefetchAndReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := http.DefaultTransport
		defer func() { http.DefaultTransport = old }()
		var reported atomic.Int32
		polls := 0
		var exited time.Time
		http.DefaultTransport = poolTransport(func(r *http.Request) (int, string) {
			if strings.HasSuffix(r.URL.Path, "/complete") {
				time.Sleep(9 * time.Second)
				reported.Add(1)
				return 200, `{}`
			}
			polls++
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			idle := polls == 1 || reported.Load() == 2
			if (body["job_idle"] == true) != idle || (!idle && len(body) != 1) {
				t.Errorf("poll %d after %d reports: %v", polls, reported.Load(), body)
			}
			if polls <= 2 {
				return 200, fmt.Sprintf(`{"worker_action":"exit","pool":{"state":"consuming"},"lease":{"id":%q,"expires_at":%q,"attempts":[{"id":"a","selector_type":"test_plan_test_case_v1","selector":{"format":"file","path":"a"}}]}}`, r.Header.Get("Idempotency-Key"), time.Now().Add(time.Minute).Format(time.RFC3339))
			}
			if idle {
				exited = time.Now()
			}
			return 200, `{"lease":null,"worker_action":"exit","pool":{"state":"consuming"}}`
		})
		client := api.NewClient(api.ClientConfig{ServerBaseURL: "https://example.org"})
		job := &idleScheduler{Client: client, exit: make(chan struct{})}
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		run := func(ctx context.Context, s *poolSource) error {
			// Let the first runner prefetch the second lease before its peer polls.
			if s.runner == 1 {
				time.Sleep(time.Second)
			}
			return pollUntilDone(ctx, s)
		}
		err := runPoolRunners(ctx, job, api.Pool{ID: "pool", State: "consuming"}, 0, 0, 2, leaseLog, run, nil)
		if err != nil || reported.Load() != 2 || time.Since(exited) > time.Second {
			t.Fatalf("reports=%d, delay after exit=%s, err=%v", reported.Load(), time.Since(exited), err)
		}
	})
}

// fakeBatchScheduler records shared heartbeats as "heartbeats <ids...>".
type fakeBatchScheduler struct {
	fakePoolScheduler
	heartbeats func([]string) error
}

func (f *fakeBatchScheduler) HeartbeatLeases(_ context.Context, _ string, ids []string) (map[string]api.LeaseHeartbeat, error) {
	sorted := slices.Sorted(slices.Values(ids))
	f.record("heartbeats " + joinIDs(sorted))
	if f.heartbeats != nil {
		if err := f.heartbeats(sorted); err != nil {
			return nil, err
		}
	}
	result := map[string]api.LeaseHeartbeat{}
	for _, id := range ids {
		result[id] = api.LeaseHeartbeat{ExpiresAt: time.Now().Add(10 * time.Minute)}
	}
	return result, nil
}

func joinIDs(ids []string) string {
	s := ""
	for i, id := range ids {
		if i > 0 {
			s += ","
		}
		s += id
	}
	return s
}

func acquireLeases(t *testing.T, r *runnerScheduler, f *fakeBatchScheduler, ids ...string) {
	t.Helper()
	next := slices.Clone(ids)
	f.acquire = func(context.Context) (api.LeaseResponse, error) {
		var response api.LeaseResponse
		response.Pool.State = "consuming"
		lease := testLease()
		lease.ID, next = next[0], next[1:]
		response.Lease = &lease
		return response, nil
	}
	for range ids {
		if _, err := r.AcquireLease(context.Background(), "pool"); err != nil {
			t.Fatal(err)
		}
	}
	f.calls = nil
}

func TestRunnerSchedulerRenewsTheJobsLeasesTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeBatchScheduler{fakePoolScheduler: fakePoolScheduler{complete: func(context.Context, []api.AttemptResult) error { return nil }}}
		r := newRunnerScheduler(f)
		acquireLeases(t, r, f, "a", "b", "c")
		ctx := context.Background()

		for _, id := range []string{"a", "b", "c"} {
			if heartbeat, err := r.HeartbeatLease(ctx, "pool", id); err != nil || !heartbeat.ExpiresAt.After(time.Now()) {
				t.Fatalf("heartbeat %s = %+v, %v", id, heartbeat, err)
			}
		}
		// A completed lease leaves the shared heartbeat, so it can't fail the others'.
		if err := r.CompleteLease(ctx, "pool", "c", nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(sharedHeartbeatTTL)
		if _, err := r.HeartbeatLease(ctx, "pool", "b"); err != nil {
			t.Fatal(err)
		}

		want := []string{"heartbeats a,b,c", "complete c", "heartbeats a,b"}
		if got := f.recorded(); !slices.Equal(got, want) {
			t.Fatalf("calls = %q, want %q", got, want)
		}
	})
}

func TestRunnerSchedulerRenewsShortLeasesBeforeExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeBatchScheduler{}
		r := newRunnerScheduler(f)
		acquireLeases(t, r, f, "a", "b")
		// Another runner renewed both leases for 30 seconds.
		r.leases["b"] = sharedHeartbeat{api.LeaseHeartbeat{ExpiresAt: time.Now().Add(30 * time.Second)}, time.Now()}
		time.Sleep(10 * time.Second)
		if _, err := r.HeartbeatLease(context.Background(), "pool", "b"); err != nil {
			t.Fatal(err)
		}
		if got := f.recorded(); !slices.Equal(got, []string{"heartbeats a,b"}) {
			t.Fatalf("expected a fresh batch renewal, got %q", got)
		}
	})
}

func TestRunnerSchedulerRenewsAloneWhenASharedHeartbeatFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lost := &api.LeaseHTTPError{Status: 404}
		f := &fakeBatchScheduler{heartbeats: func(ids []string) error {
			if slices.Contains(ids, "b") {
				return lost
			}
			return nil
		}}
		f.heartbeat = func(_ context.Context, id string) (api.LeaseHeartbeat, error) {
			if id == "b" {
				return api.LeaseHeartbeat{}, lost
			}
			return api.LeaseHeartbeat{ExpiresAt: time.Now().Add(10 * time.Minute)}, nil
		}
		r := newRunnerScheduler(f)
		acquireLeases(t, r, f, "a", "b", "c")
		ctx := context.Background()

		// b is lost: a renews alone, b reports its own loss and leaves the
		// shared heartbeat, and c renews together with a again.
		if _, err := r.HeartbeatLease(ctx, "pool", "a"); err != nil {
			t.Fatalf("a: %v", err)
		}
		if _, err := r.HeartbeatLease(ctx, "pool", "b"); !errors.Is(err, lost) {
			t.Fatalf("b: %v, want %v", err, lost)
		}
		if _, err := r.HeartbeatLease(ctx, "pool", "c"); err != nil {
			t.Fatalf("c: %v", err)
		}

		want := []string{
			"heartbeats a,b,c", "heartbeat a",
			"heartbeats a,b,c", "heartbeat b",
			"heartbeats a,c",
		}
		if got := f.recorded(); !slices.Equal(got, want) {
			t.Fatalf("calls = %q, want %q", got, want)
		}
	})
}

func TestRunnerSchedulerSharesEmptyLeaseResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := "consuming"
		f := &fakeBatchScheduler{}
		f.acquire = func(context.Context) (api.LeaseResponse, error) {
			var response api.LeaseResponse
			response.Pool.State = state
			return response, nil
		}
		r := newRunnerScheduler(f)
		ctx := context.Background()

		for range 3 {
			response, err := r.AcquireLease(ctx, "pool")
			if err != nil || response.Lease != nil || response.Pool.State != "consuming" {
				t.Fatalf("acquire = %+v, %v", response, err)
			}
		}
		// Runners that poll while a slow request is in flight reuse its answer.
		time.Sleep(sharedEmptyLeaseTTL)
		slow := f.acquire
		f.acquire = func(ctx context.Context) (api.LeaseResponse, error) {
			time.Sleep(time.Second)
			return slow(ctx)
		}
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				if response, err := r.AcquireLease(ctx, "pool"); err != nil || response.Pool.State != "consuming" {
					t.Errorf("acquire = %+v, %v", response, err)
				}
			})
		}
		wg.Wait()
		time.Sleep(sharedEmptyLeaseTTL)
		state = "consumed"
		// A consumed pool is final, so each runner sees it rather than a reused answer.
		for range 2 {
			if response, _ := r.AcquireLease(ctx, "pool"); response.Pool.State != "consumed" {
				t.Fatalf("state = %q, want consumed", response.Pool.State)
			}
		}

		want := []string{"acquire none", "acquire none", "acquire none", "acquire none"}
		if got := f.recorded(); !slices.Equal(got, want) {
			t.Fatalf("calls = %q, want %q", got, want)
		}
	})
}

// pytestPool writes a pytest project with one test file per name and serves a
// pool that leases one file at a time. A "crash" test exits its runner, and
// completing the lease of failComplete fails. It returns how many leases were
// taken, each lease's completions, which runner ran each test and the
// runners' error.
func pytestPool(t *testing.T, names []string, failComplete string) (int, map[string][]api.AttemptResult, map[string][]string, error) {
	t.Helper()
	if err := exec.Command("python", "-c", "import pytest, buildkite_test_collector.pytest_runner").Run(); err != nil {
		t.Skip("pytest and buildkite-test-collector Python packages are not installed")
	}
	dir := t.TempDir()
	record := `import os, time
def record(name):
    time.sleep(0.5)
    with open(os.path.join(os.path.dirname(__file__), "..", "workers.log"), "a") as f:
        f.write(f"{os.environ['PYTEST_XDIST_WORKER']}/{os.environ['PYTEST_XDIST_WORKER_COUNT']} {name}\n")
`
	files := map[string]string{"pytest.ini": "[pytest]\n", "tests/record.py": record}
	for _, name := range names {
		body := fmt.Sprintf("from record import record\ndef test_it():\n    record(%q)\n", name)
		switch name {
		case "crash":
			body += "    os._exit(9)\nimport os\n"
		case "flaky":
			body += `    from pathlib import Path
    marker = Path('first-run')
    if not marker.exists():
        marker.touch()
        assert False
`
		}
		files["tests/test_"+name+".py"] = body
	}
	if err := os.Mkdir(filepath.Join(dir, "tests"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, source := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	var mu sync.Mutex
	leased := 0
	completed := map[string][]api.AttemptResult{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		base := "/v2/organizations/org/test-scheduler/pools/existing"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base:
			fmt.Fprint(w, `{"id":"existing","state":"consuming","muted_tests":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases":
			if leased == len(names) {
				fmt.Fprint(w, `{"lease":null,"pool":{"state":"consumed"}}`)
				return
			}
			name := names[leased]
			leased++
			attempts := []api.LeaseAttempt{{ID: name, SelectorType: "test_plan_test_case_v1", Selector: plan.TestCase{Format: plan.TestCaseFormatFile, Path: "tests/test_" + name + ".py"}}}
			lease := api.Lease{ID: r.Header.Get("Idempotency-Key"), ExpiresAt: time.Now().Add(time.Minute), Attempts: attempts}
			_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease, "pool": map[string]string{"state": "consuming"}})
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases/complete":
			var body struct {
				Leases []struct {
					Attempts []api.AttemptResult `json:"attempts"`
				} `json:"leases"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Leases) != 1 || len(body.Leases[0].Attempts) != 1 {
				t.Errorf("completion=%+v err=%v", body, err)
			}
			attempt := body.Leases[0].Attempts[0]
			if attempt.AttemptID == failComplete {
				http.Error(w, `{}`, http.StatusUnprocessableEntity)
				return
			}
			completed[attempt.AttemptID] = append(completed[attempt.AttemptID], attempt)
			fmt.Fprint(w, `{}`)
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases/release":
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
	cfg.RunnerCount = 2
	cfg.TestCommand, cfg.RetryCommand = "unused-test", "unused-retry"
	if err := cfg.ValidateForPoolExec(); err != nil {
		t.Fatal(err)
	}
	err := PoolExec(context.Background(), &cfg, "", []string{"python", "-m", "buildkite_test_collector.pytest_runner", "-p", "no:cacheprovider"}, 1,
		runnerexec.Options{StartupTimeout: 30 * time.Second, ShutdownTimeout: 10 * time.Second})

	log, readErr := os.ReadFile(filepath.Join(dir, "workers.log"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	ran := map[string][]string{}
	for line := range strings.Lines(strings.TrimSpace(string(log))) {
		worker, name, _ := strings.Cut(strings.TrimSpace(line), " ")
		ran[worker] = append(ran[worker], name)
	}
	mu.Lock()
	defer mu.Unlock()
	return leased, completed, ran, err
}

func TestPytestPoolRetriesInWorker(t *testing.T) {
	leased, completed, ran, err := pytestPool(t, []string{"flaky"}, "")
	want := []api.AttemptResult{{AttemptID: "flaky", Result: "passed"}}
	if err != nil || leased != 1 || !slices.Equal(completed["flaky"], want) || len(ran) != 1 {
		t.Fatalf("leased=%d completed=%v workers=%v err=%v", leased, completed, ran, err)
	}
	for _, tests := range ran {
		if !slices.Equal(tests, []string{"flaky", "flaky"}) {
			t.Fatalf("expected the same worker to retry the failed test, got %v", ran)
		}
	}
}

// Each runner leases on its own, so when one crashes, the job's other runners
// keep running the pool and the job fails at the end.
func TestPytestPoolRunnerCount(t *testing.T) {
	names := []string{"a", "crash", "b", "c", "d"}
	_, completed, ran, err := pytestPool(t, names, "")

	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 9 || !strings.Contains(err.Error(), "passed attempts: 4; failed attempts: 0; errored attempts: 1") {
		t.Fatalf("err=%v, want the crashed runner's exit status and every attempt counted", err)
	}
	want := map[string][]api.AttemptResult{}
	for _, name := range names {
		result := "passed"
		if name == "crash" {
			result = "errored"
		}
		want[name] = []api.AttemptResult{{AttemptID: name, Result: result}}
	}
	if !reflect.DeepEqual(completed, want) {
		t.Errorf("completed=%v, want each lease completed once", completed)
	}

	// Each runner is named like an xdist worker, and the one that crashed ran
	// nothing after its crash.
	if len(ran) != 2 || ran["gw0/2"] == nil || ran["gw1/2"] == nil {
		t.Fatalf("workers=%v, want gw0/2 and gw1/2", ran)
	}
	for _, tests := range ran {
		if slices.Contains(tests, "crash") && tests[len(tests)-1] != "crash" {
			t.Errorf("runner ran %v after crashing", tests)
		}
	}
}

// A Scheduler error, such as a lease completion the Scheduler rejects, stops
// every runner in the job instead of only the one whose lease it was.
func TestPytestPoolRunnerCountStopsOnSchedulerError(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	leased, _, _, err := pytestPool(t, names, "a")
	if err == nil || !strings.Contains(err.Error(), "Scheduler returned HTTP 422") {
		t.Fatalf("err=%v, want the rejected completion", err)
	}
	if leased > 4 {
		t.Errorf("leased %d of %d files, want the other runner to stop instead of running the pool", leased, len(names))
	}
}

// Only runners that can name each of their processes run more than one.
func TestPoolExecRejectsRunnerCountForRspec(t *testing.T) {
	cfg := config.New()
	cfg.TestRunner, cfg.RunnerCount = "rspec", 2
	err := PoolExec(context.Background(), &cfg, "", []string{"buildkite-rspec"}, 0, runnerexec.Options{})
	if err == nil || !strings.Contains(err.Error(), "--runner-count above 1 isn't supported for rspec") {
		t.Fatalf("err=%v, want --runner-count rejected for rspec", err)
	}
}
