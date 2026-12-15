package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

func TestPoolPlanCLIRejectsExistingID(t *testing.T) {
	for _, override := range []bool{false, true} {
		t.Run(map[bool]string{false: "environment", true: "flag overrides environment"}[override], func(t *testing.T) {
			cfg = config.New()
			t.Cleanup(func() { cfg = config.New() })
			t.Setenv("BUILDKITE_TEST_ENGINE_POOL_ID", "env-pool")
			t.Setenv("BUILDKITE_TEST_ENGINE_API_ACCESS_TOKEN", "ordinary-api-token")
			wantID := "env-pool"
			if override {
				wantID = "flag-pool"
			}
			// Rebuild flags so parse state cannot leak between invocations.
			planCmd := *poolCommand.Commands[0]
			planCmd.Flags = poolPlanCommandFlags()
			planCmd.MutuallyExclusiveFlags = []cli.MutuallyExclusiveFlags{{Required: true, Flags: [][]cli.Flag{{freshFlag(jsonFlag)}, {freshFlag(pipelineUploadFlag)}}}}
			cmd := &cli.Command{Name: "bktec", Commands: []*cli.Command{{Name: "pool", Commands: []*cli.Command{&planCmd}}}}
			args := []string{"bktec", "pool", "plan", "--json"}
			if override {
				args = append(args, "--pool-id", "flag-pool")
			}
			require.ErrorContains(t, cmd.Run(context.Background(), args), "pool run; omit it to plan a pool")
			require.Equal(t, wantID, cfg.PoolID)
			require.Equal(t, "ordinary-api-token", cfg.AccessToken, "pool ID is rejected before authentication")
		})
	}
}

func TestPoolPlanCLILeaseOptions(t *testing.T) {
	cfg = config.New()
	t.Cleanup(func() { cfg = config.New() })
	t.Setenv("BUILDKITE_TEST_ENGINE_POOL_LEASE_COST", "duration_p90_ms=50000")
	t.Setenv("BUILDKITE_TEST_ENGINE_POOL_LEASE_MAX_ATTEMPTS", "70")
	planCmd := *poolCommand.Commands[0]
	planCmd.Flags = poolPlanCommandFlags()
	planCmd.MutuallyExclusiveFlags = []cli.MutuallyExclusiveFlags{{Required: true, Flags: [][]cli.Flag{{freshFlag(jsonFlag)}, {freshFlag(pipelineUploadFlag)}}}}
	cmd := &cli.Command{Name: "bktec", Commands: []*cli.Command{{Name: "pool", Commands: []*cli.Command{&planCmd}}}}
	err := cmd.Run(context.Background(), []string{"bktec", "pool", "plan", "--json", "--pool-lease-max-attempts", "25"})
	require.Error(t, err, "missing authentication/build context stops before planning")
	require.Equal(t, "duration_p90_ms=50000", cfg.PoolLeaseCost, "environment supplies the lease cost")
	require.Equal(t, 25, cfg.PoolLeaseMaxAttempts, "the flag overrides the environment")
}

func TestPoolRunLeaseTTL(t *testing.T) {
	t.Cleanup(func() { cfg = config.New() })
	for _, tc := range []struct {
		env  string
		args []string
		want int
	}{
		{"", nil, 180},
		{"600", nil, 600},
		{"600", []string{"--pool-lease-ttl-seconds", "1"}, 1},
		{"0", nil, 0},
		{"", []string{"--pool-lease-ttl-seconds", "601"}, 0},
	} {
		cfg = config.New()
		t.Setenv("BUILDKITE_TEST_ENGINE_POOL_LEASE_TTL_SECONDS", tc.env)
		cmd := &cli.Command{Name: "run", Flags: poolRunCommandFlags(), Action: func(_ context.Context, _ *cli.Command) error {
			cfg.PoolID, cfg.OrganizationSlug, cfg.SuiteSlug, cfg.TestRunner = "pool", "org", "suite", "rspec"
			cfg.AccessToken, cfg.OIDC = "header.payload.signature", false
			return cfg.ValidateForPoolExec()
		}}
		err := cmd.Run(context.Background(), append([]string{"run"}, tc.args...))
		if tc.want == 0 {
			require.ErrorContains(t, err, "pool-lease-ttl-seconds")
		} else {
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.PoolLeaseTTLSeconds)
		}
	}
}

func TestPoolPlanCLIBindsPoolRetries(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{name: "environment", want: 3},
		{name: "flag overrides environment", args: []string{"--pool-retry-count", "1"}, want: 1},
		{name: "flag disables retries", args: []string{"--pool-retry-count", "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg = config.New()
			t.Cleanup(func() { cfg = config.New() })
			t.Setenv("BUILDKITE_TEST_ENGINE_POOL_RETRY_COUNT", "3")
			command := *poolCommand.Commands[0]
			command.Flags = poolPlanCommandFlags()
			command.MutuallyExclusiveFlags = nil
			command.Action = func(_ context.Context, _ *cli.Command) error {
				require.Equal(t, tc.want, cfg.PoolRetryCount)
				return nil
			}
			root := &cli.Command{Name: "bktec", Commands: []*cli.Command{{Name: "pool", Commands: []*cli.Command{&command}}}}
			require.NoError(t, root.Run(context.Background(), append([]string{"bktec", "pool", "plan"}, tc.args...)))
		})
	}
}

func TestPoolPlanCLIBindsDynamicParallelism(t *testing.T) {
	cfg = config.New()
	t.Cleanup(func() { cfg = config.New() })
	t.Setenv("BUILDKITE_TEST_ENGINE_TARGET_TIME", "2m")
	t.Setenv("BUILDKITE_TEST_ENGINE_MAX_PARALLELISM", "120")
	command := *poolCommand.Commands[0]
	command.Flags = poolPlanCommandFlags()
	command.MutuallyExclusiveFlags = nil
	command.Action = func(_ context.Context, _ *cli.Command) error {
		require.Equal(t, 90*time.Second, cfg.TargetTime)
		require.Equal(t, 80, cfg.MaxParallelism)
		return nil
	}
	root := &cli.Command{Name: "bktec", Commands: []*cli.Command{{Name: "pool", Commands: []*cli.Command{&command}}}}
	require.NoError(t, root.Run(context.Background(), []string{"bktec", "pool", "plan", "--target-time", "90s", "--max-parallelism", "80"}))
}

func TestPoolPlanCLIAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name, envToken, wantToken string
		args                      []string
		dedicatedScheduler        bool
	}{
		{name: "ordinary API token falls back to agent OIDC", envToken: "ordinary-api-token", wantToken: "claimed-oidc-token"},
		{name: "dedicated Scheduler keeps the suite audience", envToken: "ordinary-api-token", wantToken: "claimed-oidc-token", dedicatedScheduler: true},
		{name: "provided OIDC from environment", envToken: "header.payload.signature", wantToken: "header.payload.signature"},
		{name: "provided OIDC flag without agent minting", envToken: "ordinary-api-token", wantToken: "flag.payload.signature", args: []string{"--access-token", "flag.payload.signature", "--no-oidc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg = config.New()
			t.Cleanup(func() { cfg = config.New() })
			requests := make(chan string, 1)
			analytics := make(chan struct{}, 1)
			planPool := func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v2/organizations/acme/test-scheduler/pools/plan" {
					requests <- r.Header.Get("Authorization")
					w.WriteHeader(http.StatusAccepted)
					io.WriteString(w, `{"id":"pool-1","state":"planning"}`)
					return
				}
				t.Errorf("unexpected Scheduler request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/analytics/organizations/acme/suites/suite/test_plan/filter_tests" {
					analytics <- struct{}{}
					io.WriteString(w, `{"tests":[]}`)
					return
				}
				if tc.dedicatedScheduler {
					t.Errorf("Scheduler request went to the shared API: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				planPool(w, r)
			}))
			defer server.Close()
			t.Setenv("BUILDKITE_TEST_SCHEDULER_BASE_URL", "")
			if tc.dedicatedScheduler {
				scheduler := httptest.NewServer(http.HandlerFunc(planPool))
				defer scheduler.Close()
				t.Setenv("BUILDKITE_TEST_SCHEDULER_BASE_URL", scheduler.URL+"/")
			}
			list := filepath.Join(t.TempDir(), "files")
			require.NoError(t, os.WriteFile(list, []byte("spec/a_spec.rb\n"), 0600))
			agent := filepath.Join(t.TempDir(), "agent")
			require.NoError(t, os.WriteFile(agent, []byte("#!/bin/sh\n[ \"$4\" = \""+server.URL+"/v2/analytics/organizations/acme/suites/suite\" ] || exit 1\nprintf 'claimed-oidc-token'\n"), 0700))
			t.Setenv("BUILDKITE_TEST_ENGINE_API_ACCESS_TOKEN", tc.envToken)
			t.Setenv("BUILDKITE_TEST_ENGINE_BASE_URL", server.URL)
			t.Setenv("BUILDKITE_ORGANIZATION_SLUG", "acme")
			t.Setenv("BUILDKITE_TEST_ENGINE_SUITE_SLUG", "suite")
			t.Setenv("BUILDKITE_TEST_ENGINE_TEST_RUNNER", "rspec")
			t.Setenv("BUILDKITE_BUILD_ID", "build-1")
			t.Setenv("BUILDKITE_PIPELINE_SLUG", "pipeline")
			t.Setenv("BUILDKITE_TEST_ENGINE_POOL_KEY", "shared")
			t.Setenv("BUILDKITE_TEST_ENGINE_POOL_ID", "")
			planCmd := *poolCommand.Commands[0]
			planCmd.Flags = poolPlanCommandFlags()
			planCmd.MutuallyExclusiveFlags = []cli.MutuallyExclusiveFlags{{Required: true, Flags: [][]cli.Flag{{freshFlag(jsonFlag)}, {freshFlag(pipelineUploadFlag)}}}}
			cmd := &cli.Command{Name: "bktec", Commands: []*cli.Command{{Name: "pool", Commands: []*cli.Command{&planCmd}}}}
			args := append([]string{"bktec", "pool", "plan", "--json", "--files", list, "--buildkite-agent-command", agent}, tc.args...)
			require.NoError(t, cmd.Run(context.Background(), args))
			select {
			case got := <-requests:
				require.Equal(t, "Bearer "+tc.wantToken, got)
			default:
				t.Fatal("pool plan did not send a Scheduler request")
			}
			require.Len(t, analytics, 1, "planning still uses the shared API to filter tests")
		})
	}
}
