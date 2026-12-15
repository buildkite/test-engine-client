package command

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolvePoolConcurrentWorkers(t *testing.T) {
	var mu sync.Mutex
	var accepted []byte
	requests, filters := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/filter_tests"):
			filters++
			files := []api.TestPlanFile{{Path: "./testdata/rspec/spec/fruits/banana_spec.rb"}, {Path: "./testdata/rspec/spec/fruits/fig_spec.rb"}}
			if filters%2 == 0 {
				files[0], files[1] = files[1], files[0]
			}
			json.NewEncoder(w).Encode(map[string]any{"tests": files})
		case r.URL.Path == "/v2/organizations/buildkite/test-scheduler/pools/plan":
			requests++
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			if accepted == nil {
				accepted = body
			} else if !bytes.Equal(accepted, body) {
				w.WriteHeader(http.StatusConflict)
				io.WriteString(w, `{"message":"different planning request"}`)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, `{"id":"shared-pool","state":"planning"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := api.NewClient(api.ClientConfig{ServerBaseURL: server.URL, OrganizationSlug: "buildkite"})
	files := []string{"testdata/rspec/spec/fruits/fig_spec.rb", "testdata/rspec/spec/fruits/cherry_spec.rb", "testdata/rspec/spec/fruits/banana_spec.rb", "testdata/rspec/spec/fruits/apple_spec.rb"}
	var workers sync.WaitGroup
	for i := range 2 {
		list := filepath.Join(t.TempDir(), "files")
		require.NoError(t, os.WriteFile(list, []byte(strings.Join(files, "\n")), 0600))
		files[0], files[3] = files[3], files[0]
		workers.Go(func() {
			cfg := getConfig()
			cfg.PipelineSlug, cfg.PoolKey = "pipeline", "rspec"
			cfg.MaxRetries = i + 4 // Neither retries nor node identity belongs in the planning fingerprint.
			cfg.NodeIndex = i
			cfg.TestCommand = "rspec {{testExamples}}"
			pool, err := ResolvePool(context.Background(), cfg, list, client, false)
			assert.NoError(t, err)
			assert.Equal(t, "shared-pool", pool.ID)
			assert.Equal(t, "planning", pool.State)
		})
	}
	workers.Wait()
	require.Equal(t, 2, requests)
	require.Equal(t, 2, filters)
	require.JSONEq(t, `{
		"suite":"rspec","pipeline":"pipeline","build_id":"123","key":"rspec",
		"plan":{"runner":"rspec","branch":"tet-123-add-branch-name","tests":{
			"selectors":[{"value":"testdata/rspec/spec/fruits/apple_spec.rb"},{"value":"testdata/rspec/spec/fruits/cherry_spec.rb"}],
			"examples":[
				{"identifier":"./testdata/rspec/spec/fruits/banana_spec.rb[1:1]","name":"is yellow","path":"./testdata/rspec/spec/fruits/banana_spec.rb[1:1]","scope":"Banana"},
				{"identifier":"./testdata/rspec/spec/fruits/banana_spec.rb[1:2:1]","name":"is green","path":"./testdata/rspec/spec/fruits/banana_spec.rb[1:2:1]","scope":"Banana when not ripe"},
				{"identifier":"./testdata/rspec/spec/fruits/fig_spec.rb[1:1]","name":"is purple","path":"./testdata/rspec/spec/fruits/fig_spec.rb[1:1]","scope":"Fig"}
			]
		}}
	}`, string(accepted))
}

func TestVitestPoolPlan(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("nested", 0755))
	require.NoError(t, os.WriteFile("nested/one.test.js", nil, 0600))
	require.NoError(t, os.WriteFile("two.test.js", nil, 0600))
	cfg := config.New()
	cfg.TestRunner = "vitest"
	request, err := poolPlanRequest(t.Context(), &cfg, "", &api.Client{})
	require.NoError(t, err)
	require.Equal(t, "vitest", request.Plan.Runner)
	require.Equal(t, []api.TestPlanParamsSelector{{Value: "nested/one.test.js"}, {Value: "two.test.js"}}, request.Plan.Tests.Selectors)
}

func TestResolvePoolPlanningOptions(t *testing.T) {
	for _, tc := range []struct {
		name, lease string
		costs       map[string]int
		maxAttempts int
		retryCount  int
		policy      string
	}{
		{name: "server defaults"},
		{name: "cost only", costs: map[string]int{"duration_p50_ms": 60_000}, lease: `{"costs":{"duration_p50_ms":60000}}`},
		{name: "max attempts only uses server cost default", maxAttempts: 25, lease: `{"max_attempts":25}`},
		{name: "both", costs: map[string]int{"duration_p90_ms": 45_000}, maxAttempts: 12, lease: `{"costs":{"duration_p90_ms":45000},"max_attempts":12}`},
		{name: "one pool retry", retryCount: 1, policy: `{"max_attempts":2,"max_failed":2,"max_passed":1,"parallel_attempts":1}`},
		{name: "pool retries independent of lease size", retryCount: 3, maxAttempts: 12, lease: `{"max_attempts":12}`, policy: `{"max_attempts":4,"max_failed":4,"max_passed":1,"parallel_attempts":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var received map[string]json.RawMessage
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/filter_tests") {
					io.WriteString(w, `{"tests":[]}`)
					return
				}
				require.Equal(t, "/v2/organizations/buildkite/test-scheduler/pools/plan", r.URL.Path)
				require.NoError(t, json.NewDecoder(r.Body).Decode(&received))
				w.WriteHeader(http.StatusAccepted)
				io.WriteString(w, `{"id":"pool-1","state":"planning"}`)
			}))
			defer server.Close()
			cfg := getConfig()
			cfg.ServerBaseURL, cfg.PipelineSlug, cfg.PoolKey = server.URL, "pipeline", "rspec"
			cfg.PoolLeaseCosts, cfg.PoolLeaseMaxAttempts = tc.costs, tc.maxAttempts
			cfg.PoolRetryCount = tc.retryCount
			cfg.MaxRetries = 8
			client := api.NewClient(api.ClientConfig{ServerBaseURL: server.URL, OrganizationSlug: cfg.OrganizationSlug})
			_, err := ResolvePool(context.Background(), cfg, "", client, false)
			require.NoError(t, err)
			if tc.lease == "" {
				require.NotContains(t, received, "lease")
			} else {
				require.JSONEq(t, tc.lease, string(received["lease"]))
			}
			if tc.policy == "" {
				require.NotContains(t, received, "attempt_policy", "local retries must not become Scheduler attempt policy")
			} else {
				require.JSONEq(t, tc.policy, string(received["attempt_policy"]))
			}
		})
	}
}

func TestPoolPlanOutputsWithoutSizingDoNotWait(t *testing.T) {
	for _, output := range []PlanOutput{PlanOutputJSON, PlanOutputPipelineUpload} {
		t.Run(fmt.Sprintf("output=%v", output), func(t *testing.T) {
			var logs bytes.Buffer
			setDebugEnabled(t, &logs)
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/filter_tests") {
					io.WriteString(w, `{"tests":[]}`)
					return
				}
				requests++
				assert.Equal(t, "POST", r.Method, "plan must not poll for readiness")
				w.WriteHeader(202)
				io.WriteString(w, `{"id":"existing","state":"planning"}`)
			}))
			defer server.Close()
			cfg := getConfig()
			cfg.ServerBaseURL = server.URL
			cfg.PipelineSlug, cfg.PoolKey = "pipeline", "rspec"
			var buf bytes.Buffer
			setPlanWriter(t, &buf)
			// Observe the actual child environment and template argument.
			t.Setenv("BUILDKITE_TEST_ENGINE_POOL_ID", "stale-parent-id")
			setPipelineUploadCommand(t, "sh", "-c", `printf '%s:%s' "$BUILDKITE_TEST_ENGINE_POOL_ID" "$0"`)
			require.NoError(t, PoolPlan(context.Background(), cfg, "", output, "pipeline.yml"))
			require.Equal(t, 1, requests)
			filtered := strings.Index(logs.String(), "No filtered selector-backed files found")
			creating := strings.Index(logs.String(), "Creating or reusing pool with key rspec")
			resolved := strings.Index(logs.String(), "Pool existing resolved (state=planning)")
			require.GreaterOrEqual(t, filtered, 0, logs.String())
			require.Greater(t, creating, filtered, logs.String())
			require.Greater(t, resolved, creating, logs.String())
			if output == PlanOutputJSON {
				require.JSONEq(t, `{"BUILDKITE_TEST_ENGINE_POOL_ID":"existing"}`, buf.String())
			} else {
				require.Equal(t, "existing:pipeline.yml", buf.String())
			}
		})
	}
}

func TestPoolPlanDynamicSizingWaitsAndExportsParallelism(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output PlanOutput
		count  int
		want   string
	}{
		{name: "json", output: PlanOutputJSON, count: 42, want: `{"BUILDKITE_TEST_ENGINE_POOL_ID":"dynamic","BUILDKITE_TEST_ENGINE_PARALLELISM":"42"}`},
		{name: "json empty selection", output: PlanOutputJSON, count: 0, want: `{"BUILDKITE_TEST_ENGINE_POOL_ID":"dynamic","BUILDKITE_TEST_ENGINE_PARALLELISM":"0"}`},
		{name: "pipeline upload", output: PlanOutputPipelineUpload, count: 42, want: "dynamic:42:pipeline.yml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var filter api.FilterTestsParams
			post, get := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/filter_tests"):
					require.NoError(t, json.NewDecoder(r.Body).Decode(&filter))
					io.WriteString(w, `{"tests":[]}`)
				case r.Method == http.MethodPost:
					post++
					var request api.PoolPlanParams
					require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					require.Equal(t, 120, request.Plan.MaxParallelism)
					require.Equal(t, 90.0, request.Plan.TargetTime)
					w.WriteHeader(http.StatusAccepted)
					io.WriteString(w, `{"id":"dynamic","state":"planning"}`)
				case r.Method == http.MethodGet:
					get++
					fmt.Fprintf(w, `{"id":"dynamic","state":"consumed","parallelism":%d,"muted_tests":[]}`, tc.count)
				default:
					t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
				}
			}))
			defer server.Close()
			cfg := getConfig()
			cfg.ServerBaseURL, cfg.PipelineSlug, cfg.PoolKey = server.URL, "pipeline", "rspec"
			cfg.MaxParallelism, cfg.TargetTime = 120, 90*time.Second
			var buf bytes.Buffer
			setPlanWriter(t, &buf)
			setPipelineUploadCommand(t, "sh", "-c", `printf '%s:%s:%s' "$BUILDKITE_TEST_ENGINE_POOL_ID" "$BUILDKITE_TEST_ENGINE_PARALLELISM" "$0"`)
			stderr := captureStderr(t)
			require.NoError(t, PoolPlan(context.Background(), cfg, "", tc.output, "pipeline.yml"))
			require.Contains(t, stderr(), fmt.Sprintf("\nPlanning test pool\n  Key: rspec\n  ID: dynamic\n  Waiting for planning to finish...\n  Parallelism: %d (recommended)\n", tc.count))
			require.Equal(t, 120, filter.MaxParallelism)
			require.Equal(t, 90.0, filter.TargetTime)
			require.Equal(t, 1, post)
			require.Equal(t, 1, get)
			if tc.output == PlanOutputJSON {
				require.JSONEq(t, tc.want, buf.String())
			} else {
				require.Equal(t, tc.want, buf.String())
			}
		})
	}
}

func TestPoolPlanDynamicSizingFallsBackToMaxParallelism(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/filter_tests") {
			io.WriteString(w, `{"tests":[]}`)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"id":"dynamic","state":"consuming","muted_tests":[]}`)
	}))
	defer server.Close()
	cfg := getConfig()
	cfg.ServerBaseURL, cfg.PipelineSlug, cfg.PoolKey, cfg.MaxParallelism = server.URL, "pipeline", "rspec", 12
	cfg.SelectionStrategy, cfg.SelectionParams = "xgboost", map[string]string{"duration_proportion_cutoff": "0.5"}
	cfg.PoolLeaseCosts, cfg.PoolLeaseMaxAttempts = map[string]int{"duration_p50_ms": 30_000}, 50
	var buf bytes.Buffer
	setPlanWriter(t, &buf)
	stderr := captureStderr(t)
	require.NoError(t, PoolPlan(context.Background(), cfg, "", PlanOutputJSON, ""))
	require.JSONEq(t, `{"BUILDKITE_TEST_ENGINE_POOL_ID":"dynamic","BUILDKITE_TEST_ENGINE_PARALLELISM":"12"}`, buf.String())
	output := stderr()
	require.Contains(t, output, "+++ Buildkite Test Engine Client: Planning\nbktec "+version.Version+"\n\nRequested\n  Selection strategy: xgboost\n    duration_proportion_cutoff = 0.5\n  Target time: automatic\n  Maximum nodes: 12\n  Pool lease cost: duration_p50_ms=30000\n  Pool lease max attempts: 50\n")
	require.Contains(t, output, "\nPlanning test pool\n  Key: rspec\n  ID: dynamic\n⚠️ Test pool dynamic did not return")
	require.Contains(t, output, "falling back to --max-parallelism (12)")
}

func TestPoolPlanFallsBackOnlyWhenSchedulerUnavailable(t *testing.T) {
	// Shorten the planning deadline; the job's own cancellation still comes first.
	defer func(timeout time.Duration) { poolPlanningTimeout = timeout }(poolPlanningTimeout)
	poolPlanningTimeout = 300 * time.Millisecond
	for _, tc := range []struct {
		name, ready, wantErr, wantWarning string
		postStatus                        int
		cancel                            bool
	}{
		{name: "planning failure", ready: `{"id":"dynamic","state":"errored","error":{"message":"timing calculation failed"}}`, wantWarning: "Error Plan: Test Scheduler failed to plan test pool dynamic: timing calculation failed"},
		{name: "planning deadline", ready: `{"id":"dynamic","state":"planning"}`, wantWarning: "Timeout: Test Scheduler did not finish planning the test pool within 300ms"},
		// The deadline also bounds creating the pool, not just waiting for it.
		{name: "unavailable while creating", postStatus: http.StatusServiceUnavailable, wantWarning: "Timeout: Test Scheduler did not finish planning the test pool within 300ms"},
		{name: "rejected request", postStatus: http.StatusForbidden, wantErr: "Access Denied: forbidden"},
		{name: "cancellation", ready: `{"id":"dynamic","state":"planning"}`, wantErr: "context deadline exceeded", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/filter_tests") {
					io.WriteString(w, `{"tests":[]}`)
					return
				}
				if r.Method == http.MethodPost {
					if tc.postStatus != 0 {
						w.WriteHeader(tc.postStatus)
						io.WriteString(w, `{"message":"forbidden"}`)
						return
					}
					w.WriteHeader(http.StatusAccepted)
					io.WriteString(w, `{"id":"dynamic","state":"planning"}`)
					return
				}
				io.WriteString(w, tc.ready)
			}))
			defer server.Close()
			cfg := getConfig()
			cfg.ServerBaseURL, cfg.PipelineSlug, cfg.PoolKey, cfg.MaxParallelism = server.URL, "pipeline", "rspec", 10
			ctx := context.Background()
			if tc.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
				defer cancel()
			}
			var buf bytes.Buffer
			setPlanWriter(t, &buf)
			stderr := captureStderr(t)
			err := PoolPlan(ctx, cfg, "", PlanOutputJSON, "")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, buf.String())
				return
			}
			require.NoError(t, err)
			// Like bktec plan: size the build at --max-parallelism, and tell
			// workers to run their share of a local split.
			require.JSONEq(t, `{"BUILDKITE_TEST_ENGINE_POOL_ID":"","BUILDKITE_TEST_ENGINE_POOL_FALLBACK":"true","BUILDKITE_TEST_ENGINE_PARALLELISM":"10"}`, buf.String())
			output := stderr()
			require.Contains(t, output, tc.wantWarning)
			require.Contains(t, output, "Using local fallback")
		})
	}
}

func TestPoolPlanRejectsExistingIDBeforeDiscovery(t *testing.T) {
	err := PoolPlan(context.Background(), &config.Config{PoolID: "existing"}, "missing-file", PlanOutputJSON, "")
	require.ErrorContains(t, err, "pass the ID to pool run")
}

func TestResolvePrecreatedPoolSnapshot(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/v2/organizations/acme/test-scheduler/pools/ready", r.URL.Path)
		io.WriteString(w, `{"id":"ready","state":"consuming","muted_tests":[{"scope":"Fruit","name":"is yellow","path":"banana_spec.rb:4"}]}`)
	}))
	defer server.Close()
	client := api.NewClient(api.ClientConfig{ServerBaseURL: server.URL, OrganizationSlug: "acme"})
	pool, err := ResolvePool(context.Background(), &config.Config{
		PoolID: "ready", PoolLeaseCosts: map[string]int{"duration_p50_ms": 60_000}, PoolLeaseMaxAttempts: 25,
		PoolRetryCount: 3,
	}, "does-not-exist", client, false)
	require.NoError(t, err)
	ready, err := client.WaitForPool(context.Background(), pool.ID)
	require.NoError(t, err)
	require.Len(t, ready.MutedTests, 1)
	require.Equal(t, "Fruit", ready.MutedTests[0].Scope)
	require.Equal(t, "is yellow", ready.MutedTests[0].Name)
	require.Equal(t, "banana_spec.rb:4", ready.MutedTests[0].Path)
}

// Test Scheduler sizes the pool for runners, the unit that leases, and
// pool plan exports the jobs that run them.
func TestPoolPlanSizesJobsForRunnerCount(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "test_kites.py"), []byte("def test_it():\n    pass\n"), 0600))
	var requested, filtered int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/filter_tests"):
			var filter api.FilterTestsParams
			require.NoError(t, json.NewDecoder(r.Body).Decode(&filter))
			filtered = filter.MaxParallelism
			io.WriteString(w, `{"tests":[]}`)
		case r.Method == http.MethodPost:
			var request api.PoolPlanParams
			require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			requested = request.Plan.MaxParallelism
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, `{"id":"dynamic","state":"planning"}`)
		default:
			io.WriteString(w, `{"id":"dynamic","state":"consuming","parallelism":41,"muted_tests":[]}`)
		}
	}))
	defer server.Close()
	cfg := getConfig()
	cfg.ServerBaseURL, cfg.PipelineSlug, cfg.PoolKey = server.URL, "pipeline", "pytest"
	cfg.TestRunner, cfg.TestFilePattern = "pytest", filepath.Join(dir, "test_*.py")
	cfg.MaxParallelism, cfg.RunnerCount = 30, 4
	var buf bytes.Buffer
	setPlanWriter(t, &buf)
	stderr := captureStderr(t)
	require.NoError(t, PoolPlan(context.Background(), cfg, "", PlanOutputJSON, ""))
	// 30 jobs of 4 runners.
	require.Equal(t, 120, requested)
	// Slow files are split for the runners too.
	require.Equal(t, 120, filtered)
	// 41 runners need 11 jobs of 4, the last one partly idle.
	require.JSONEq(t, `{"BUILDKITE_TEST_ENGINE_POOL_ID":"dynamic","BUILDKITE_TEST_ENGINE_PARALLELISM":"11"}`, buf.String())
	output := stderr()
	require.Contains(t, output, "  Maximum nodes: 30\n  Runners per node: 4\n")
	require.Contains(t, output, "  Parallelism: 11 (recommended 41 runners, 4 per job)\n")
}

func TestPoolPlanRejectsRunnerCountForRspec(t *testing.T) {
	cfg := getConfig()
	cfg.RunnerCount = 2
	require.ErrorContains(t, PoolPlan(context.Background(), cfg, "", PlanOutputJSON, ""), "--runner-count above 1 isn't supported for rspec")
}
