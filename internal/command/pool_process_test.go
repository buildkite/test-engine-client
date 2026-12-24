//go:build !windows

package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/runnerexec"
	"github.com/buildkite/test-engine-client/v3/internal/version"
	"github.com/urfave/cli/v3"
)

func TestPoolPersistentChild(t *testing.T) {
	mode := os.Getenv("BKTEC_POOL_TEST_CHILD")
	if mode == "" {
		return
	}
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", os.Getenv(runnerexec.SocketEnv))
	}}}
	session := ""
	request := func(method, path string, body []byte) []byte {
		req, err := http.NewRequest(method, "http://runner"+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Bktec-Session", session)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 400 {
			t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
		}
		if strings.Contains(string(raw), "scheduler-secret") {
			t.Fatal("Scheduler attempt ID crossed protocol")
		}
		return raw
	}
	formats := `["file","example"]`
	switch mode {
	case "unsupported":
		formats = `["selector"]`
	case "unsupported retry":
		formats = `["file"]`
	case "fallback":
		formats = `["selector"]`
	}
	if mode == "stdin" {
		// Record how much of bktec's stdin reached this runner process. Pool
		// exec must start the runner with /dev/null stdin, so reading stdin
		// returns EOF immediately even when bktec's own stdin has content.
		n, err := io.Copy(io.Discard, os.Stdin)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv("BKTEC_POOL_TEST_STDIN"), []byte(fmt.Sprint(n)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	raw := request("POST", "/v1/sessions", []byte(`{"instance_id":"once","capabilities":{"selector_formats":`+formats+`}}`))
	var registration runnerexec.SessionResponse
	if err := json.Unmarshal(raw, &registration); err != nil {
		t.Fatal(err)
	}
	session = registration.SessionID
	batches := 0
	for {
		var response runnerexec.PullResponse
		if err := json.Unmarshal(request("POST", "/v1/batches", []byte(`{}`)), &response); err != nil {
			t.Fatal(err)
		}
		switch response.Type {
		case "wait":
			time.Sleep(time.Millisecond)
		case "done":
			if mode == "shutdown crash" {
				os.Exit(19)
			}
			if mode == "success" && batches != 3 {
				t.Fatalf("batches=%d", batches)
			}
			time.Sleep(20 * time.Millisecond)
			if err := os.WriteFile(os.Getenv("BKTEC_POOL_TEST_FLUSH"), []byte("flushed"), 0600); err != nil {
				t.Fatal(err)
			}
			return
		case "batch":
			batches++
			if mode == "fallback" {
				// Node 0 of 2 runs only its share of the sorted local split.
				if tests := response.Batch.Tests; batches > 1 || len(tests) != 1 || tests[0].Format != plan.TestCaseFormatSelector || tests[0].Value != "a" {
					t.Fatalf("batch %d tests=%+v", batches, tests)
				}
			}
			if mode == "crash" {
				os.Exit(19)
			}
			if mode == "delete" {
				request("DELETE", "/v1/sessions/"+session, []byte(`{"reason":"leaving"}`))
				return
			}
			if mode == "timeout" {
				time.Sleep(time.Minute)
				return
			}
			status := "passed"
			if mode != "pass" && mode != "unmapped" && mode != "fallback" && (batches == 1 || mode == "failure") {
				status = "failed"
			}
			id := "a[1]"
			if mode == "unmapped" {
				id = "other[1]"
			}
			report := poolReport(fmt.Sprintf(`[{"id":%q,"file_path":"./a","status":%q}]`, id, status), 1, 0)
			raw, _ := json.Marshal(report)
			request("POST", "/v1/batches/"+response.Batch.ID+"/results", raw)
		}
	}
}

func TestPoolPersistentProcess(t *testing.T) {
	for _, mode := range []string{"success", "failure", "crash", "delete", "timeout", "unsupported", "unsupported retry"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s := newPoolSource(cancel)
			acquisitions, completed, released := 0, 0, 0
			f := &fakePoolScheduler{
				acquire: func(context.Context) (api.LeaseResponse, error) {
					acquisitions++
					r := api.LeaseResponse{}
					r.Pool.State = "consumed"
					if acquisitions <= 2 {
						lease := testLease()
						lease.Attempts[0].ID = "scheduler-secret"
						if mode == "unsupported retry" {
							lease.Attempts = append(lease.Attempts, api.LeaseAttempt{
								ID: "scheduler-passed", SelectorType: "test_plan_test_case_v1",
								Selector: plan.TestCase{Format: "file", Path: "b"},
							})
						}
						r.Lease = &lease
						r.Pool.State = "consuming"
					}
					return r, nil
				},
				release: func() error { released++; return nil },
				complete: func(_ context.Context, results []api.AttemptResult) error {
					completed++
					if mode == "unsupported retry" {
						want := []api.AttemptResult{{AttemptID: "scheduler-secret", Result: "errored"}, {AttemptID: "scheduler-passed", Result: "passed"}}
						if len(results) != len(want) || results[0] != want[0] || results[1] != want[1] {
							t.Errorf("results=%v want %v", results, want)
						}
						return nil
					}
					want := "passed"
					if mode == "failure" {
						want = "failed"
					}
					if mode == "crash" || mode == "delete" || mode == "timeout" {
						want = "errored"
					}
					if mode == "unsupported" {
						want = "errored"
					}
					if results[0].Result != want {
						t.Errorf("result=%v want %s", results, want)
					}
					return nil
				},
			}
			done := make(chan struct{})
			go func() { defer close(done); s.work(ctx, f, api.Pool{ID: "pool"}, 1) }()
			flush := filepath.Join(t.TempDir(), "flushed")
			cmd := exec.Command(os.Args[0], "-test.run=^TestPoolPersistentChild$")
			cmd.Env = append(os.Environ(), "BKTEC_POOL_TEST_CHILD="+mode, "BKTEC_POOL_TEST_FLUSH="+flush)
			var output bytes.Buffer
			cmd.Stdout = &output
			cmd.Stderr = &output
			// The race runtime adds a one-second process-exit delay.
			err := runnerexec.Run(ctx, cmd, s, runnerexec.Options{StartupTimeout: 2 * time.Second, BatchTimeout: 150 * time.Millisecond, ShutdownTimeout: 2 * time.Second})
			cancel()
			<-done
			if mode == "success" || mode == "failure" {
				if err != nil {
					t.Fatalf("runner: %v %s", err, &output)
				}
				if _, e := os.Stat(flush); e != nil {
					t.Fatal("returned before collector flush")
				}
				if completed != 2 || released != 0 {
					t.Fatal(completed, released)
				}
				if (s.outcome() != nil) != (mode == "failure") {
					t.Fatalf("verdict=%v", s.outcome())
				}
				if mode == "success" && s.passedAttempts != 2 {
					t.Fatalf("passed attempts=%d, want 2", s.passedAttempts)
				}
				if mode == "failure" && s.outcome().Error() != "pool execution: passed attempts: 0; failed attempts: 2; errored attempts: 0" {
					t.Fatalf("failed attempts not distinguished: %v", s.outcome())
				}
			} else {
				if err == nil {
					t.Fatal("missing lifecycle error")
				}
				if mode == "unsupported" || mode == "unsupported retry" {
					if completed != 1 || released != 0 {
						t.Fatal("undispatched accounting", released, completed)
					}
					if acquisitions != 1 {
						t.Fatalf("unsupported lease acquisitions=%d, want 1", acquisitions)
					}
				} else if completed != 1 || released != 0 {
					t.Fatal("dispatched accounting", released, completed)
				}
			}
		})
	}
}

func TestPoolExecSuppliedConsumedIDSkipsRunnerAndPlanning(t *testing.T) {
	var logs bytes.Buffer
	setDebugEnabled(t, &logs)
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v2/organizations/org/test-scheduler/pools/existing" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		gets++
		_, _ = io.WriteString(w, `{"id":"existing","state":"consumed","muted_tests":[]}`)
	}))
	defer server.Close()

	// Only pool-id is set: any discovery or planning request would fail.
	cfg := config.New()
	cfg.PoolID = "existing"
	cfg.OrganizationSlug = "org"
	cfg.SuiteSlug = "suite"
	cfg.ServerBaseURL = server.URL
	cfg.OIDC = true
	cfg.OIDCLifetime = time.Hour
	cfg.BuildkiteAgentCommand = filepath.Join("..", "config", "mock-buildkite-agent")
	stderr := captureStderr(t)
	err := PoolExec(context.Background(), &cfg, "", []string{filepath.Join(t.TempDir(), "nonexistent-runner")}, 0, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	want := "+++ Buildkite Test Engine Client: Planning\nbktec " + version.Version + "\n\nUsing existing pool\n  ID: existing\n"
	if got := stderr(); got != want {
		t.Fatalf("stderr=%q, want %q", got, want)
	}
	if gets != 1 {
		t.Fatalf("GET count=%d, want one full snapshot for ready pool ID", gets)
	}
	if !strings.Contains(logs.String(), "Pool already consumed; skipping runner") || strings.Contains(logs.String(), "starting runner") {
		t.Fatalf("wrong consumed-pool log: %s", logs.String())
	}
}

func TestPoolRetriedJobConsumedPool(t *testing.T) {
	for _, tc := range []struct {
		name         string
		results      string
		wantErr      string
		jobID        string
		jobStatus    int
		retryCount   int
		participated bool
		retryStatus  int
		retryCode    string
		wantInternal bool
	}{
		{name: "no job ID no failures", retryCount: 1, results: `{"passed":3,"failed":0,"errored":0}`},
		{name: "no job ID failed attempts", retryCount: 1, results: `{"passed":3,"failed":2,"errored":0}`, wantErr: "already finished with 2 failed and 0 errored attempts"},
		{name: "no job ID errored attempts", retryCount: 1, results: `{"passed":3,"failed":0,"errored":1}`, wantErr: "already finished with 0 failed and 1 errored attempts"},
		{name: "unrelated failures", retryCount: 1, jobID: "job", jobStatus: 200},
		{name: "non-retried participant", jobID: "job", jobStatus: 200, participated: true, wantErr: "participated in a terminal"},
		{name: "participated", retryCount: 1, jobID: "job", jobStatus: 200, participated: true, wantErr: "participated in a terminal"},
		{name: "retry of retry", retryCount: 2, jobID: "job", jobStatus: 200, participated: true, wantErr: "participated in a terminal"},
		{name: "job API unavailable", retryCount: 1, jobID: "job", jobStatus: 404, retryStatus: 404, results: `{"passed":3,"failed":2,"errored":0}`, wantErr: "already finished with 2 failed and 0 errored attempts"},
		{name: "pool keeps no retry record", retryCount: 1, jobID: "job", jobStatus: 200, retryStatus: 409, retryCode: "RETRY_UNSUPPORTED", participated: true, wantErr: "participated in a terminal"},
		{name: "retry window closed", retryCount: 1, jobID: "job", jobStatus: 200, retryStatus: 409, retryCode: "RETRY_WINDOW_CLOSED"},
		{name: "unexpected retry refusal", retryCount: 1, jobID: "job", jobStatus: 200, retryStatus: 409, retryCode: "LEASE_INVALID", wantErr: "Scheduler returned HTTP 409", wantInternal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing":
					_, _ = io.WriteString(w, `{"id":"existing","state":"consumed","muted_tests":[]}`)
				case r.Method == http.MethodGet && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing/metrics":
					if tc.jobStatus == 200 {
						t.Error("job outcome must not depend on pool-wide metrics")
					}
					_, _ = io.WriteString(w, `{"pool":{"id":"existing","state":"consumed","drained":true},"attempts":{"total":5,"results":`+tc.results+`}}`)
				case r.Method == http.MethodGet && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing/jobs/job":
					w.WriteHeader(tc.jobStatus)
					fmt.Fprintf(w, `{"pool":{"id":"existing","state":"consumed"},"job":{"id":"job","participated_in_terminal_failure":%t}}`, tc.participated)
				case r.Method == http.MethodPost && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing/leases/retry":
					if tc.jobID == "" || tc.retryCount == 0 {
						t.Error("only retried jobs with a job ID ask for retry leases")
					}
					if tc.retryStatus != 0 {
						w.WriteHeader(tc.retryStatus)
						fmt.Fprintf(w, `{"message":"refused","code":%q}`, tc.retryCode)
						return
					}
					// Nothing of this job's chain is left to rerun.
					_, _ = io.WriteString(w, `{"lease":null,"pool":{"id":"existing","state":"consumed"}}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			for _, mode := range []string{"persistent", "per-command"} {
				t.Run(mode, func(t *testing.T) {
					cfg := config.New()
					cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug, cfg.JobRetryCount = "existing", "org", "suite", tc.retryCount
					cfg.JobID = tc.jobID
					cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
					cfg.TestRunner, cfg.TestCommand = "jest", filepath.Join(t.TempDir(), "nonexistent-runner")
					cfg.ResultPath = filepath.Join(t.TempDir(), "jest.json")
					var err error
					if mode == "persistent" {
						err = PoolExec(context.Background(), &cfg, "", []string{cfg.TestCommand}, 0, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second})
					} else {
						err = PoolConsume(context.Background(), &cfg, "", 0)
					}
					if tc.wantErr == "" {
						if err != nil {
							t.Fatal(err)
						}
						return
					}
					var exit cli.ExitCoder
					if tc.wantInternal {
						if err == nil || errors.As(err, &exit) || !strings.Contains(err.Error(), tc.wantErr) {
							t.Fatalf("err=%v, want internal error containing %q", err, tc.wantErr)
						}
						return
					}
					if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("err=%v, want exit 1 containing %q", err, tc.wantErr)
					}
				})
			}
		})
	}
}

// A retried job reruns its chain's failures as new attempts on the original
// pool and completes them like any lease. Its outcome waits until the pool is
// consumed again, since another job's retry may still recover an entry.
func TestPoolExecRetriedJobRecordsRetryAttempts(t *testing.T) {
	consuming := `{"pool":{"id":"existing","state":"consuming"},"job":{"id":"job","participated_in_terminal_failure":true}}`
	for _, tc := range []struct {
		name      string
		poolState string
		mode      string
		jobChecks []string
		wantCode  int
		want      []string
	}{
		{
			name: "retry passes while another retry is open", poolState: "consumed", mode: "pass",
			jobChecks: []string{consuming, `{"pool":{"id":"existing","state":"consumed"},"job":{"id":"job","participated_in_terminal_failure":false}}`},
			want:      []string{"retry lease 1", "complete 1 passed", "retry none", "job consuming", "job consumed"},
		},
		{
			name: "retry fails", poolState: "consumed", mode: "failure",
			jobChecks: []string{`{"pool":{"id":"existing","state":"consumed"},"job":{"id":"job","participated_in_terminal_failure":true}}`},
			wantCode:  1,
			want:      []string{"retry lease 1", "complete 1 failed", "retry none", "job consumed"},
		},
		{
			name: "original run still active", poolState: "consuming", mode: "pass",
			jobChecks: []string{`{"pool":{"id":"existing","state":"consumed"},"job":{"id":"job","participated_in_terminal_failure":false}}`},
			want:      []string{"retry original run active", "lease 1", "complete 1 passed", "lease none", "retry lease 2", "complete 2 passed", "retry none", "job consumed"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			leases := 0
			originalRunOver := tc.poolState == "consumed"
			record := func(r string) { mu.Lock(); requests = append(requests, r); mu.Unlock() }
			lease := func(w http.ResponseWriter, r *http.Request, kind string) {
				var body map[string]int
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["lease_ttl_seconds"] != 180 || len(body) != 1 {
					t.Errorf("lease body=%v err=%v", body, err)
				}
				key := r.Header.Get("Idempotency-Key")
				if key == "" {
					t.Error("lease request without an idempotency key")
				}
				leases++
				record(fmt.Sprintf("%s %d", kind, leases))
				// Rails' projected pool state can lag behind a granted retry lease.
				state := "consuming"
				if kind == "retry lease" {
					state = "consumed"
				}
				fmt.Fprintf(w, `{"lease":{"id":%q,"expires_at":%q,"attempts":[{"id":"attempt-%d","selector_type":"test_plan_test_case_v1","selector":{"format":"file","path":"a"}}]},"pool":{"id":"existing","state":%q}}`, key, time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano), leases, state)
			}
			granted, jobChecks := 0, 0
			originalCompleted := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				base := "/v2/organizations/org/test-scheduler/pools/existing"
				switch {
				case r.Method == http.MethodGet && r.URL.Path == base:
					fmt.Fprintf(w, `{"id":"existing","state":%q,"muted_tests":[]}`, tc.poolState)
				case r.Method == http.MethodPost && r.URL.Path == base+"/leases/retry":
					switch {
					case !originalRunOver:
						record("retry original run active")
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, `{"message":"lease work from POST leases instead","code":"ORIGINAL_RUN_ACTIVE"}`)
					case granted == 0:
						granted++
						lease(w, r, "retry lease")
					default:
						record("retry none")
						fmt.Fprint(w, `{"lease":null,"pool":{"id":"existing","state":"consuming"}}`)
					}
				case r.Method == http.MethodPost && r.URL.Path == base+"/leases":
					if originalRunOver {
						t.Error("ordinary lease after the original run")
					}
					if leases == 0 {
						lease(w, r, "lease")
						return
					}
					// Prefetch runs alongside completion. The pool can't report
					// consumed until the original attempt has completed.
					select {
					case <-originalCompleted:
					case <-r.Context().Done():
						return
					}
					originalRunOver = true
					record("lease none")
					fmt.Fprint(w, `{"lease":null,"pool":{"id":"existing","state":"consumed"}}`)
				case r.Method == http.MethodPost && r.URL.Path == base+"/leases/heartbeat":
					fmt.Fprintf(w, `{"leases":[{"lease_id":"x","expires_at":%q}]}`, time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
				case r.Method == http.MethodPost && r.URL.Path == base+"/leases/complete":
					var body struct {
						Leases []struct {
							Attempts []api.AttemptResult `json:"attempts"`
						} `json:"leases"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Leases) != 1 || len(body.Leases[0].Attempts) != 1 {
						t.Errorf("completion=%+v err=%v", body, err)
						return
					}
					attempt := body.Leases[0].Attempts[0]
					record(fmt.Sprintf("complete %s %s", strings.TrimPrefix(attempt.AttemptID, "attempt-"), attempt.Result))
					if tc.poolState == "consuming" && attempt.AttemptID == "attempt-1" {
						close(originalCompleted)
					}
					fmt.Fprint(w, `{"leases":[]}`)
				case r.Method == http.MethodGet && r.URL.Path == base+"/jobs/job":
					response := tc.jobChecks[min(jobChecks, len(tc.jobChecks)-1)]
					jobChecks++
					if strings.Contains(response, `"consuming"`) {
						record("job consuming")
					} else {
						record("job consumed")
					}
					fmt.Fprint(w, response)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusNotFound)
				}
			}))
			defer server.Close()
			t.Setenv("BKTEC_POOL_TEST_CHILD", tc.mode)
			t.Setenv("BKTEC_POOL_TEST_FLUSH", filepath.Join(t.TempDir(), "flushed"))
			cfg := config.New()
			cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug = "existing", "org", "suite"
			cfg.JobID, cfg.JobRetryCount = "job", 1
			cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
			err := PoolExec(context.Background(), &cfg, "", []string{os.Args[0], "-test.run=^TestPoolPersistentChild$"}, 0, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second})
			var coded cli.ExitCoder
			if tc.wantCode == 0 && err != nil {
				t.Fatalf("err=%v", err)
			}
			if tc.wantCode != 0 && (!errors.As(err, &coded) || coded.ExitCode() != tc.wantCode || !strings.Contains(err.Error(), "participated in a terminal")) {
				t.Fatalf("err=%v, want exit %d", err, tc.wantCode)
			}
			mu.Lock()
			defer mu.Unlock()
			// A prefetch can ask for the next retry lease before completing the
			// current one, so only the final empty retry lease may move, and only
			// before the job check.
			withoutNone := func(rs []string) []string {
				return slices.DeleteFunc(slices.Clone(rs), func(r string) bool { return r == "retry none" })
			}
			firstCheck := slices.IndexFunc(requests, func(r string) bool { return strings.HasPrefix(r, "job ") })
			if !slices.Equal(withoutNone(requests), withoutNone(tc.want)) || len(requests) != len(tc.want) || slices.Index(requests, "retry none") > firstCheck {
				t.Errorf("requests=%q\nwant      %q", requests, tc.want)
			}
		})
	}
}

// A retry lease acquired before the runner starts goes back to the pool when
// the runner never takes it, instead of holding the pool until it expires.
func TestPoolExecReleasesRetryLeaseWhenRunnerNeverStarts(t *testing.T) {
	var leased, released []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "/v2/organizations/org/test-scheduler/pools/existing"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base:
			fmt.Fprint(w, `{"id":"existing","state":"consumed","muted_tests":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases/retry":
			leased = append(leased, r.Header.Get("Idempotency-Key"))
			fmt.Fprintf(w, `{"lease":{"id":%q,"expires_at":%q,"attempts":[{"id":"attempt","selector_type":"test_plan_test_case_v1","selector":{"format":"file","path":"a"}}]},"pool":{"id":"existing","state":"consuming"}}`, leased[0], time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases/release":
			var body struct {
				Leases []struct {
					ID string `json:"id"`
				} `json:"leases"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Leases) != 1 {
				t.Errorf("release=%+v err=%v", body, err)
				return
			}
			released = append(released, body.Leases[0].ID)
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer server.Close()
	cfg := config.New()
	cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug = "existing", "org", "suite"
	cfg.JobID, cfg.JobRetryCount = "job", 1
	cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
	err := PoolExec(context.Background(), &cfg, "", []string{"sleep", "60"}, 0, runnerexec.Options{StartupTimeout: 200 * time.Millisecond, ShutdownTimeout: time.Second})
	if err == nil || !strings.Contains(err.Error(), "runner startup timeout") {
		t.Fatalf("err=%v, want runner startup timeout", err)
	}
	if len(leased) != 1 || !slices.Equal(released, leased) {
		t.Fatalf("released=%q, want the unused retry lease", released)
	}
}

// The empty lease that ends a retried job's original run is followed at once by
// a retry lease, so the worker doesn't stop before rerunning its failures.
func TestJobRetrySchedulerLeasesRetriesWhenOriginalRunEnds(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, strings.TrimPrefix(r.URL.Path, "/v2/organizations/org/test-scheduler/pools/p"))
		switch requests[len(requests)-1] {
		case "/leases/retry":
			if len(requests) == 1 {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"code":"ORIGINAL_RUN_ACTIVE"}`)
				return
			}
			fmt.Fprintf(w, `{"lease":{"id":%q,"expires_at":%q,"attempts":[]},"pool":{"id":"p","state":"consuming"}}`, r.Header.Get("Idempotency-Key"), time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
		case "/leases":
			fmt.Fprint(w, `{"lease":null,"pool":{"id":"p","state":"consumed"}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer server.Close()
	scheduler := &jobRetryScheduler{Client: api.NewClient(api.ClientConfig{ServerBaseURL: server.URL, OrganizationSlug: "org"})}
	response, err := scheduler.AcquireLease(context.Background(), "p")
	if err != nil || response.Lease == nil || response.Pool.State != "consuming" {
		t.Fatalf("response=%+v err=%v, want a retry lease", response, err)
	}
	if want := []string{"/leases/retry", "/leases", "/leases/retry"}; !slices.Equal(requests, want) {
		t.Fatalf("requests=%q, want %q", requests, want)
	}
}

func TestJobRetrySchedulerPollsAfterEmptyLease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pool   string
		legacy bool
	}{
		{"original run ends", `{"id":"p","state":"consumed","retried":false}`, false},
		{"missed consumed", `{"id":"p","state":"consuming","retried":true}`, false},
		{"older server", `{"id":"p","state":"consuming"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			ordinary, polls := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch strings.TrimPrefix(r.URL.Path, "/v2/organizations/org/test-scheduler/pools/p") {
				case "/leases/retry":
					requests = append(requests, "retry")
					if len(requests) == 1 {
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, `{"code":"ORIGINAL_RUN_ACTIVE"}`)
						return
					}
				case "/leases":
					requests = append(requests, "ordinary")
					ordinary++
					if ordinary != 3 {
						fmt.Fprint(w, `{"lease":null,"pool":{"id":"p","state":"consuming"}}`)
						return
					}
				case "":
					requests = append(requests, "show")
					polls++
					if polls <= 2 {
						fmt.Fprint(w, `{"id":"p","state":"consuming","retried":false}`)
					} else {
						fmt.Fprint(w, tc.pool)
					}
					return
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					return
				}
				fmt.Fprintf(w, `{"lease":{"id":%q},"pool":{"id":"p","state":"consuming"}}`, r.Header.Get("Idempotency-Key"))
			}))
			defer server.Close()
			scheduler := &jobRetryScheduler{Client: api.NewClient(api.ClientConfig{ServerBaseURL: server.URL, OrganizationSlug: "org"})}
			acquire := func() *api.Lease {
				t.Helper()
				response, err := scheduler.AcquireLease(t.Context(), "p")
				if err != nil || response.Pool.State != "consuming" {
					t.Fatalf("response=%+v err=%v", response, err)
				}
				return response.Lease
			}
			for range 2 {
				if acquire() != nil {
					t.Fatalf("expected two empty leases, got %v", requests)
				}
			}
			if lease := acquire(); lease == nil || lease.Retry {
				t.Fatalf("expected ordinary work, got %v", requests)
			}
			lease := acquire()
			if tc.legacy {
				if lease != nil {
					t.Fatal("expected an empty lease before probing again")
				}
				lease = acquire()
			}
			want := []string{"retry", "ordinary", "show", "ordinary", "show", "ordinary", "ordinary", "show", "retry"}
			if lease == nil || !lease.Retry || !slices.Equal(requests, want) {
				t.Fatalf("expected retry work after %v, got %v", want, requests)
			}
		})
	}
}

func TestPoolExecUsesDedicatedSchedulerAndReusesSnapshot(t *testing.T) {
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing":
			gets++
			_, _ = io.WriteString(w, `{"id":"existing","state":"consuming","parallelism":4,"muted_tests":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing/leases":
			_, _ = io.WriteString(w, `{"lease":null,"pool":{"id":"existing","state":"consumed"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing/leases/retry":
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"message":"lease work from POST leases instead","code":"ORIGINAL_RUN_ACTIVE"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing/jobs/job" && r.URL.RawQuery == "":
			_, _ = io.WriteString(w, `{"pool":{"id":"existing","state":"consumed"},"job":{"id":"job","participated_in_terminal_failure":false}}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	sharedAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("Scheduler request went to the shared API: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}))
	defer sharedAPI.Close()
	flush := filepath.Join(t.TempDir(), "flushed")
	t.Setenv("BKTEC_POOL_TEST_CHILD", "empty")
	t.Setenv("BKTEC_POOL_TEST_FLUSH", flush)
	cfg := config.New()
	cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug = "existing", "org", "suite"
	cfg.JobID, cfg.JobRetryCount = "job", 1 // An active pool is joined, not rerun locally.
	cfg.ServerBaseURL, cfg.SchedulerBaseURL = sharedAPI.URL, server.URL
	cfg.AccessToken, cfg.OIDC = "header.payload.signature", false
	if err := PoolExec(context.Background(), &cfg, "", []string{os.Args[0], "-test.run=^TestPoolPersistentChild$"}, 0, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if gets != 1 {
		t.Fatalf("GET count=%d, want one full snapshot for consuming pool ID", gets)
	}
}

// TestPoolExecRunnerDoesNotInheritStdin checks that the persistent runner gets
// /dev/null stdin, not bktec's. The runner runs in a background process group
// (Setpgid), and a terminal stdin can stop it with SIGTTOU before it
// handshakes, for example when Python's readline setup changes terminal
// settings.
func TestPoolExecRunnerDoesNotInheritStdin(t *testing.T) {
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing":
			gets++
			_, _ = io.WriteString(w, `{"id":"existing","state":"consuming","parallelism":4,"muted_tests":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing/leases":
			_, _ = io.WriteString(w, `{"lease":null,"pool":{"id":"existing","state":"consumed"}}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	// Give bktec's process a non-empty stdin; the runner must still read
	// nothing from it.
	stdinFile := filepath.Join(t.TempDir(), "bktec-stdin")
	if err := os.WriteFile(stdinFile, []byte("bktec stdin that the runner must not receive\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(stdinFile)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	origStdin := os.Stdin
	os.Stdin = stdin
	defer func() { os.Stdin = origStdin }()

	flush := filepath.Join(t.TempDir(), "flushed")
	stdinRead := filepath.Join(t.TempDir(), "stdin-read")
	t.Setenv("BKTEC_POOL_TEST_CHILD", "stdin")
	t.Setenv("BKTEC_POOL_TEST_FLUSH", flush)
	t.Setenv("BKTEC_POOL_TEST_STDIN", stdinRead)
	cfg := config.New()
	cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug = "existing", "org", "suite"
	cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
	if err := PoolExec(context.Background(), &cfg, "", []string{os.Args[0], "-test.run=^TestPoolPersistentChild$"}, 0, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if gets != 1 {
		t.Fatalf("GET count=%d, want one full snapshot for consuming pool ID", gets)
	}
	raw, err := os.ReadFile(stdinRead)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); got != "0" {
		t.Fatalf("runner read %s bytes from stdin, want 0: bktec's stdin reached the runner", got)
	}
}

func TestPoolExecStartsLeasingWhilePopulating(t *testing.T) {
	var logs bytes.Buffer
	setDebugEnabled(t, &logs)
	leases := setLeaseLog(t)
	gets, acquisitions, completions := 0, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "/v2/organizations/org/test-scheduler/pools/existing"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base:
			gets++
			if gets > 1 {
				t.Error("worker fetched pool again before dispatch")
				http.Error(w, "unexpected pool GET", http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, `{"id":"existing","state":"populating","muted_tests":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases":
			acquisitions++
			switch acquisitions {
			case 1:
				_, _ = io.WriteString(w, `{"lease":null,"pool":{"state":"populating"}}`)
			case 2:
				fmt.Fprintf(w, `{"lease":{"id":%q,"expires_at":%q,"attempts":[{"id":"attempt","selector_type":"test_plan_test_case_v1","selector":{"format":"file","path":"a","estimated_duration":9999},"costs":{"duration_p50_ms":1250}}]},"pool":{"state":"populating"}}`, r.Header.Get("Idempotency-Key"), time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
			default:
				_, _ = io.WriteString(w, `{"lease":null,"pool":{"state":"consumed"}}`)
			}
		case r.Method == http.MethodPost && r.URL.Path == base+"/leases/complete":
			var body struct {
				Leases []struct {
					Attempts []api.AttemptResult `json:"attempts"`
				} `json:"leases"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Leases) != 1 || len(body.Leases[0].Attempts) != 1 || body.Leases[0].Attempts[0].Result != "passed" {
				t.Errorf("unexpected completion: %+v, %v", body, err)
				http.Error(w, "unexpected completion", http.StatusBadRequest)
				return
			}
			completions++
			_, _ = io.WriteString(w, `{"leases":[{"lease_id":"lease","attempts":[{"id":"attempt","result":"passed","completion_status":"completed"}]}]}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer server.Close()
	flush := filepath.Join(t.TempDir(), "flushed")
	t.Setenv("BKTEC_POOL_TEST_CHILD", "pass")
	t.Setenv("BKTEC_POOL_TEST_FLUSH", flush)
	cfg := config.New()
	cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug = "existing", "org", "suite"
	cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
	if err := PoolExec(context.Background(), &cfg, "", []string{os.Args[0], "-test.run=^TestPoolPersistentChild$"}, 0, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	// The third request is the prefetch alongside completion; the fourth is the
	// ordinary request that confirms the pool is consumed.
	if gets != 1 || acquisitions != 4 || completions != 1 {
		t.Fatalf("gets=%d acquisitions=%d completions=%d", gets, acquisitions, completions)
	}
	if want := "Pool batch b_1 estimated duration (known total: 1.25s; unknown: 0)"; !strings.Contains(leases.String(), want) {
		t.Fatalf("lease duration estimates missing: %s", leases.String())
	}
	if !strings.Contains(logs.String(), "Pool batch b_1 entry a estimated duration: 1.25s (p50)") {
		t.Fatalf("entry duration estimate missing from debug output: %s", logs.String())
	}
	if strings.Count(logs.String(), "existing") != 1 || !strings.Contains(logs.String(), "Fetching supplied pool with ID existing") || !strings.Contains(logs.String(), "Pool resolved (state=populating)") || !strings.Contains(logs.String(), "Received batch b_1 result") {
		t.Fatalf("supplied pool ID should appear only at fetch: %s", logs.String())
	}
	start := strings.Index(logs.String(), "starting runner")
	connected := strings.Index(logs.String(), "Persistent runner connected")
	dispatched := strings.Index(logs.String(), "Dispatched pool batch b_1")
	if start < 0 || connected <= start || dispatched <= connected || strings.Count(logs.String(), "Persistent runner connected") != 1 {
		t.Fatalf("expected one handshake log after startup and before dispatch: %s", logs.String())
	}
}

func TestPoolExecDoesNotDispatchWithoutMutedTestsSnapshot(t *testing.T) {
	leaseRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing":
			_, _ = io.WriteString(w, `{"id":"existing","state":"populating"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing/leases":
			leaseRequests++
			http.Error(w, "unexpected lease request", http.StatusBadRequest)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	cfg := config.New()
	cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug = "existing", "org", "suite"
	cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
	err := PoolExec(context.Background(), &cfg, "", []string{filepath.Join(t.TempDir(), "nonexistent-runner")}, 0, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "test pool existing is missing its muted tests snapshot") {
		t.Fatalf("unexpected error: %v", err)
	}
	if leaseRequests != 0 {
		t.Fatalf("lease requests=%d, want 0", leaseRequests)
	}
}

func TestPoolExecSuppliedPlanningIDBecomesConsumedWithoutRunner(t *testing.T) {
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v2/organizations/org/test-scheduler/pools/existing" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		gets++
		if gets <= 2 {
			_, _ = io.WriteString(w, `{"id":"existing","state":"planning"}`)
		} else {
			_, _ = io.WriteString(w, `{"id":"existing","state":"consumed","muted_tests":[]}`)
		}
	}))
	defer server.Close()
	cfg := config.New()
	cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug = "existing", "org", "suite"
	cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
	if err := PoolExec(context.Background(), &cfg, "", []string{filepath.Join(t.TempDir(), "nonexistent-runner")}, 0, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if gets != 3 {
		t.Fatalf("GET count=%d, want resolution and readiness polling", gets)
	}
}

func TestPoolExecSuppliedJWTIsInitialAuth(t *testing.T) {
	for _, oidc := range []bool{false, true} {
		t.Run(fmt.Sprintf("agent-enabled=%t", oidc), func(t *testing.T) {
			token := testPoolJWT(time.Now().Add(5 * time.Minute))
			gets := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gets++
				if r.Header.Get("Authorization") != "Bearer "+token || r.Method != http.MethodGet || r.URL.Path != "/v2/organizations/org/test-scheduler/pools/existing" {
					t.Errorf("unexpected authenticated request: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				_, _ = io.WriteString(w, `{"id":"existing","state":"consumed","muted_tests":[]}`)
			}))
			defer server.Close()
			cfg := config.New()
			cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug = "existing", "org", "suite"
			cfg.ServerBaseURL, cfg.AccessToken = server.URL, token
			cfg.OIDC = oidc
			cfg.BuildkiteAgentCommand = filepath.Join(t.TempDir(), "no-agent")
			if err := PoolExec(context.Background(), &cfg, "", []string{os.Args[0], "-test.run=^TestPoolPersistentChild$"}, 0, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second}); err != nil {
				t.Fatal(err)
			}
			if gets != 1 {
				t.Fatalf("GET count=%d, want one full snapshot for ready pool ID", gets)
			}
		})
	}
}

func TestPoolExecFallsBackToStaticSplitWhenSchedulerUnavailable(t *testing.T) {
	defer func(timeout time.Duration) { poolPlanningTimeout = timeout }(poolPlanningTimeout)
	poolPlanningTimeout = 300 * time.Millisecond
	for _, tc := range []struct {
		name, poolID, pool, wantWarning string
		poolFallback                    bool
	}{
		{"planning failure", "existing", `{"id":"existing","state":"errored","error":{"message":"timing calculation failed"}}`, "Error Plan: Test Scheduler failed to plan test pool existing: timing calculation failed", false},
		{"planning deadline", "existing", `{"id":"existing","state":"planning"}`, "Timeout: Test Scheduler did not finish planning the test pool within 300ms", false},
		// pool plan already fell back, so the worker doesn't contact Test Scheduler.
		{"pool plan fell back", "", "", "Pool Plan Fallback: bktec pool plan did not create a test pool", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaseRequests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v2/organizations/org/test-scheduler/pools/existing":
					_, _ = io.WriteString(w, tc.pool)
				default:
					leaseRequests++
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			files := filepath.Join(t.TempDir(), "files")
			if err := os.WriteFile(files, []byte("b\na\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BKTEC_POOL_TEST_CHILD", "fallback")
			t.Setenv("BKTEC_POOL_TEST_FLUSH", filepath.Join(t.TempDir(), "flushed"))
			cfg := config.New()
			cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug, cfg.TestRunner = tc.poolID, "org", "suite", "rspec"
			cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
			cfg.NodeIndex, cfg.Parallelism, cfg.PoolFallback = 0, 2, tc.poolFallback
			stderr := captureStderr(t)
			if err := PoolExec(context.Background(), &cfg, files, []string{os.Args[0], "-test.run=^TestPoolPersistentChild$"}, 0, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second}); err != nil {
				t.Fatal(err)
			}
			if leaseRequests != 0 {
				t.Fatalf("fallback made %d Scheduler requests after resolution", leaseRequests)
			}
			output := stderr()
			for _, want := range []string{tc.wantWarning, "Using local fallback", "2 test selectors across 2 nodes"} {
				if !strings.Contains(output, want) {
					t.Fatalf("stderr missing %q:\n%s", want, output)
				}
			}
		})
	}
}

func TestPoolExecExitStatusDistinguishesFailedAttemptsAndRunnerErrors(t *testing.T) {
	for _, tc := range []struct {
		name            string
		mode, result    string
		wantCode        int
		jobStatus       int
		jobRetryCount   int
		localRetries    int
		wantJobChecks   int
		completionError bool
		idleExit        bool
		participated    bool
		wantError       string
		wantExplanation bool
	}{
		{name: "no job ID failed", mode: "failure", result: "failed", wantCode: 1},
		{name: "no job ID errored", mode: "unmapped", result: "errored", wantCode: 16, wantError: "errored attempts: 1"},
		{name: "no job ID crash", mode: "crash", result: "errored", wantCode: 19},
		{name: "passed without failures", mode: "pass", result: "passed", jobStatus: 200},
		{name: "passed after local retry", mode: "retry", result: "passed", jobStatus: 200, localRetries: 1},
		{name: "passing original ignores unavailable job API", mode: "pass", result: "passed", jobStatus: 403},
		{name: "passing job retry", mode: "pass", result: "passed", jobStatus: 200, jobRetryCount: 1, wantJobChecks: 1},
		{name: "passing job retry with ancestor failure", mode: "pass", result: "passed", jobStatus: 200, jobRetryCount: 1, participated: true, wantJobChecks: 1, wantCode: 1},
		{name: "local recovery with ancestor failure", mode: "retry", result: "passed", jobStatus: 200, jobRetryCount: 2, localRetries: 1, participated: true, wantJobChecks: 1, wantCode: 1},
		{name: "failed then recovered elsewhere", mode: "failure", result: "failed", jobStatus: 200, wantJobChecks: 1, wantExplanation: true},
		{name: "idle exit after recovery", mode: "failure", result: "failed", jobStatus: 200, idleExit: true, wantExplanation: true},
		{name: "idle exit cannot hide runner failure", mode: "shutdown crash", result: "failed", jobStatus: 200, idleExit: true, wantCode: 19},
		{name: "idle exit cannot hide reporting failure", mode: "pass", result: "passed", jobStatus: 200, idleExit: true, completionError: true, wantCode: 16, wantError: "Scheduler returned HTTP 403"},
		{name: "errored then recovered elsewhere", mode: "unmapped", result: "errored", jobStatus: 200, wantJobChecks: 1, wantExplanation: true},
		{name: "terminal failure", mode: "failure", result: "failed", jobStatus: 200, participated: true, wantJobChecks: 1, wantCode: 1},
		{name: "terminal error", mode: "unmapped", result: "errored", jobStatus: 200, participated: true, wantJobChecks: 1, wantCode: 1},
		{name: "crash still fails", mode: "crash", result: "errored", jobStatus: 200, wantCode: 19},
		{name: "accounting error still fails", mode: "pass", result: "passed", jobStatus: 200, jobRetryCount: 1, completionError: true, wantCode: 16, wantError: "Scheduler returned HTTP 403"},
		{name: "job API unavailable", mode: "failure", result: "failed", jobStatus: 404, wantJobChecks: 1, wantCode: 1},
		{name: "job API forbidden", mode: "pass", result: "passed", jobStatus: 403, jobRetryCount: 1, wantJobChecks: 1, wantCode: 16, wantError: "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acquisitions, completions, jobChecks := 0, 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				base := "/v2/organizations/org/test-scheduler/pools/existing"
				switch {
				case r.Method == http.MethodGet && r.URL.Path == base:
					fmt.Fprint(w, `{"id":"existing","state":"consuming","muted_tests":[]}`)
				case r.Method == http.MethodGet && r.URL.Path == base+"/jobs/job":
					jobChecks++
					if completions != 1 {
						t.Error("checked job outcome before completing its attempts")
					}
					w.WriteHeader(tc.jobStatus)
					fmt.Fprintf(w, `{"pool":{"id":"existing","state":"consumed"},"job":{"id":"job","participated_in_terminal_failure":%t},"message":"forbidden"}`, tc.participated)
				case r.Method == http.MethodPost && r.URL.Path == base+"/leases":
					acquisitions++
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					// The second request prefetches alongside completion.
					if tc.jobRetryCount == 0 && acquisitions != 2 {
						if body["job_idle"] != true || body["parallel_job_index"] != float64(0) {
							t.Errorf("expected idle poll for job zero, got %v", body)
						}
					} else if len(body) != 1 || body["lease_ttl_seconds"] == nil {
						t.Errorf("unexpected prefetch or retry fields: %v", body)
					}
					if acquisitions == 1 {
						fmt.Fprintf(w, `{"lease":{"id":%q,"expires_at":%q,"attempts":[{"id":"attempt","selector_type":"test_plan_test_case_v1","selector":{"format":"file","path":"a"}}]},"pool":{"state":"consuming"}}`, r.Header.Get("Idempotency-Key"), time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
					} else if tc.idleExit && acquisitions <= 3 {
						fmt.Fprint(w, `{"lease":null,"pool":{"id":"existing","state":"consuming"},"worker_action":"exit"}`)
					} else {
						fmt.Fprint(w, `{"lease":null,"pool":{"state":"consumed"}}`)
					}
				case r.Method == http.MethodPost && r.URL.Path == base+"/leases/retry":
					if tc.jobRetryCount == 0 {
						t.Error("original jobs must not ask for retry leases")
					}
					if acquisitions == 0 {
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, `{"message":"lease work from POST leases instead","code":"ORIGINAL_RUN_ACTIVE"}`)
					} else {
						fmt.Fprint(w, `{"lease":null,"pool":{"state":"consumed"}}`)
					}
				case r.Method == http.MethodPost && r.URL.Path == base+"/leases/complete":
					var body struct {
						Leases []struct {
							Attempts []api.AttemptResult `json:"attempts"`
						} `json:"leases"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Leases) != 1 || len(body.Leases[0].Attempts) != 1 || body.Leases[0].Attempts[0].Result != tc.result {
						t.Errorf("completion=%+v err=%v", body, err)
					}
					completions++
					if tc.completionError {
						http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
						return
					}
					fmt.Fprintf(w, `{"leases":[{"lease_id":"lease","attempts":[{"id":"attempt","result":%q,"completion_status":"completed"}]}]}`, tc.result)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusNotFound)
				}
			}))
			defer server.Close()
			t.Setenv("BKTEC_POOL_TEST_CHILD", tc.mode)
			t.Setenv("BKTEC_POOL_TEST_FLUSH", filepath.Join(t.TempDir(), "flushed"))
			cfg := config.New()
			cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug = "existing", "org", "suite"
			cfg.JobRetryCount = tc.jobRetryCount
			if tc.jobStatus != 0 {
				cfg.JobID = "job"
			}
			cfg.ServerBaseURL, cfg.AccessToken, cfg.OIDC = server.URL, "header.payload.signature", false
			logPath := captureJobLog(t, "bktest/pool/exec")
			err := PoolExec(context.Background(), &cfg, "", []string{os.Args[0], "-test.run=^TestPoolPersistentChild$"}, tc.localRetries, runnerexec.Options{StartupTimeout: 2 * time.Second, ShutdownTimeout: 2 * time.Second})
			data, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			wantMarker := tc.result == "failed" && tc.wantCode != 0
			if got := bytes.Contains(data, []byte("state=error:id="+os.Getenv("BKTEST_PROGRAM_STATUS_PARENT_ID"))); got != wantMarker {
				t.Errorf("failed test marker present=%t, want %t; output:\n%s", got, wantMarker, data)
			}
			if got := strings.Contains(string(data), "Test Scheduler confirmed no terminal failures for this worker."); got != tc.wantExplanation {
				t.Errorf("outcome explanation present=%t, want %t; output:\n%s", got, tc.wantExplanation, data)
			}
			if completions != 1 {
				t.Fatalf("completions=%d err=%v", completions, err)
			}
			if jobChecks != tc.wantJobChecks {
				t.Errorf("job checks=%d, want %d", jobChecks, tc.wantJobChecks)
			}
			if tc.idleExit && !tc.completionError && acquisitions != 3 {
				t.Errorf("got %d acquisitions, want grant, prefetch and idle poll", acquisitions)
			}
			var coded cli.ExitCoder
			var child *exec.ExitError
			switch tc.wantCode {
			case 0:
				if err != nil {
					t.Fatalf("job should pass after recovery elsewhere: %v", err)
				}
			case 1:
				if !errors.As(err, &coded) || coded.ExitCode() != tc.wantCode {
					t.Fatalf("failed attempts should exit 1: %v", err)
				}
			case 16:
				if err == nil || errors.As(err, &coded) || errors.As(err, &child) || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected internal error (16): %v", err)
				}
			case 19:
				if !errors.As(err, &child) || child.ExitCode() != tc.wantCode {
					t.Fatalf("runner exit status should be preserved: %v", err)
				}
			}
		})
	}
}

// A runner that never connects mustn't hold a lease that other workers could
// run, so pool exec only requests leases after the runner's handshake.
func TestPoolExecRequestsNoLeaseBeforeRunnerConnects(t *testing.T) {
	acquired := make(chan struct{}, 1)
	f := &fakePoolScheduler{acquire: func(context.Context) (api.LeaseResponse, error) {
		select {
		case acquired <- struct{}{}:
		default:
		}
		lease := testLease()
		r := api.LeaseResponse{Lease: &lease}
		r.Pool.State = "consuming"
		return r, nil
	}}
	opts := runnerexec.Options{StartupTimeout: 500 * time.Millisecond, BatchTimeout: time.Second, ShutdownTimeout: time.Second}
	err := runPool(context.Background(), f, api.Pool{ID: "pool", State: "consuming"}, 0, 0, log.New(io.Discard, "", 0), func(ctx context.Context, source *poolSource) error {
		return runnerexec.Run(ctx, exec.Command("sleep", "60"), source, opts)
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "runner startup timeout") {
		t.Fatalf("err=%v, want runner startup timeout", err)
	}
	select {
	case <-acquired:
		t.Fatalf("requested a lease before the runner connected: %v", f.recorded())
	default:
	}
}
