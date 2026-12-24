package config

import (
	"context"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/buildkite/test-engine-client/v3/internal/runnerplugin"
	"github.com/buildkite/test-engine-client/v3/internal/runners"
)

const schedulerOIDCClaims = "organization_id,pipeline_id,build_id,job_id"

// RequestSchedulerOIDCToken requests the suite audience with the job identity
// claims required by the Scheduler, including when refreshing a worker's token.
func (c *Config) RequestSchedulerOIDCToken(ctx context.Context) (string, error) {
	return c.requestOIDCToken(ctx, schedulerOIDCClaims)
}

// validatePoolAPI checks the endpoint and credentials shared by pool commands.
// It reports false when the endpoint or credentials cannot be used.
func (c *Config) validatePoolAPI() bool {
	if c.SchedulerBaseURL != "" {
		u, err := url.Parse(c.SchedulerBaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(c.SchedulerBaseURL, "#") {
			c.errs.appendFieldError("--scheduler-base-url / BUILDKITE_TEST_SCHEDULER_BASE_URL", "must be an absolute HTTP(S) URL without credentials, a query, or a fragment")
			return false
		}
	}
	// The Scheduler requires an OIDC token with job identity claims, not an
	// ordinary API token that may be set in the environment. JWT shape
	// distinguishes obvious API tokens; the Scheduler validates the supplied
	// token's signature and claims.
	if c.AccessToken != "" && strings.Count(c.AccessToken, ".") != 2 {
		if !c.OIDC {
			c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_API_ACCESS_TOKEN", "Test Scheduler pools require an OIDC token with job identity claims, not an ordinary API token")
			return false
		}
		c.AccessToken = ""
	}
	c.validateAPI(schedulerOIDCClaims)
	return true
}

func (c *Config) PoolPlanningError() string {
	p := runners.PoolSupport(c.TestRunner)
	if !p.Command && !p.Persistent {
		return "pool planning requires " + runners.PoolRunnerNames(func(p runnerplugin.PoolSupport) bool { return p.Command || p.Persistent })
	}
	return ""
}

// ValidateForPoolPlan does not require static-plan identifiers, lane sizing or
// execution output paths.
func (c *Config) ValidateForPoolPlan() error {
	if !c.validatePoolAPI() {
		return c.errs
	}
	c.validateDynamicParallelism()
	if c.PoolLeaseDurationMS < 0 {
		c.errs.appendFieldError("pool-lease-duration-ms", "must be 0 (server default) or a positive millisecond budget")
	}
	switch {
	case c.PoolLeaseCost != "" && c.PoolLeaseDurationMS != 0:
		c.errs.appendFieldError("pool-lease-cost", "cannot be combined with the deprecated pool-lease-duration-ms")
	case c.PoolLeaseCost != "":
		// Test Scheduler validates the dimension, so new ones need no bktec change.
		dimension, value, _ := strings.Cut(c.PoolLeaseCost, "=")
		budget, err := strconv.Atoi(value)
		if dimension == "" || err != nil || budget <= 0 {
			c.errs.appendFieldError("pool-lease-cost", "must be <dimension>=<positive budget>, such as duration_p50_ms=100000")
		} else {
			c.PoolLeaseCosts = map[string]int{dimension: budget}
		}
	case c.PoolLeaseDurationMS > 0:
		// p50 matches the Scheduler's default cost dimension.
		c.PoolLeaseCosts = map[string]int{"duration_p50_ms": c.PoolLeaseDurationMS}
	}
	if c.PoolLeaseMaxAttempts < 0 {
		c.errs.appendFieldError("pool-lease-max-attempts", "must be 0 (server default) or a positive attempt limit")
	}
	if c.PoolRetryCount < 0 || c.PoolRetryCount == math.MaxInt {
		c.errs.appendFieldError("pool-retry-count", "must be non-negative and leave room for the initial attempt")
	}
	if c.RunnerCount < 1 {
		c.errs.appendFieldError("--runner-count / BUILDKITE_TEST_ENGINE_RUNNER_COUNT", "must be at least 1")
	}
	if c.PoolKey == "" {
		c.PoolKey = c.StepID
	}
	if c.PoolKey == "" {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_POOL_KEY", "must be set when BUILDKITE_STEP_ID is absent")
	}
	if c.BuildID == "" {
		c.errs.appendFieldError("BUILDKITE_BUILD_ID", "must not be blank")
	}
	if c.PipelineSlug == "" {
		c.errs.appendFieldError("BUILDKITE_PIPELINE_SLUG", "must not be blank")
	}
	if msg := c.PoolPlanningError(); msg != "" {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_TEST_RUNNER", "%s", msg)
	}
	if msg := runners.PoolSupport(c.TestRunner).PlanSplitError; c.SplitByExample && msg != "" {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_SPLIT_BY_EXAMPLE", "%s", msg)
	}
	if c.TagFilters != "" {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_TAG_FILTERS", "tag filtering is not supported for test pools")
	}
	if c.SelectionStrategy == "" && len(c.SelectionParams) > 0 {
		c.errs.appendFieldError("selection-param", "selection strategy must be set when selection params are provided")
	}
	if len(c.errs) > 0 {
		return c.errs
	}
	return nil
}

// validatePoolWorker checks what pool run needs to lease from a pool that
// bktec pool plan created, or to run a local split when pool plan fell back.
// Workers never create pools themselves.
func (c *Config) validatePoolWorker() error {
	if c.PoolLeaseTTLSeconds < 1 || c.PoolLeaseTTLSeconds > 600 {
		c.errs.appendFieldError("--pool-lease-ttl-seconds / BUILDKITE_TEST_ENGINE_POOL_LEASE_TTL_SECONDS", "must be between 1 and 600 seconds")
	}
	if c.PoolID == "" && !c.PoolFallback {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_POOL_ID", "must be set; create the pool with bktec pool plan and pass its ID to pool run with --pool-id or BUILDKITE_TEST_ENGINE_POOL_ID")
	}
	c.validatePoolAPI()
	if len(c.errs) > 0 {
		return c.errs
	}
	return nil
}

// ValidateForPoolExec only allows the runners that have a persistent runner.
func (c *Config) ValidateForPoolExec() error {
	p := runners.PoolSupport(c.TestRunner)
	if !p.Persistent {
		workers := runners.PoolRunnerNames(func(p runnerplugin.PoolSupport) bool { return p.Persistent })
		commands := runners.PoolRunnerNames(func(p runnerplugin.PoolSupport) bool { return p.Command && !p.Persistent })
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_TEST_RUNNER", "a persistent runner after -- requires %s; omit it to run %s with the test command", workers, commands)
	}
	c.PersistentRunner = true
	if c.RunnerCount < 1 {
		c.errs.appendFieldError("--runner-count / BUILDKITE_TEST_ENGINE_RUNNER_COUNT", "must be at least 1")
	}
	c.validatePoolCommands(p, true)
	return c.validatePoolWorker()
}

func (c *Config) validatePoolCommands(p runnerplugin.PoolSupport, persistent bool) {
	if p.CommandError == nil {
		return
	}
	if msg := p.CommandError(c.TestCommand, persistent); msg != "" {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_TEST_CMD", "%s", msg)
	}
	if msg := p.CommandError(c.RetryCommand, persistent); msg != "" {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_RETRY_CMD", "%s", msg)
	}
}

// ValidateForPoolConsume also checks what running the test command needs, and
// resolves the collector upload token like bktec run.
func (c *Config) ValidateForPoolConsume() error {
	p := runners.PoolSupport(c.TestRunner)
	if !p.Command {
		commands := runners.PoolRunnerNames(func(p runnerplugin.PoolSupport) bool { return p.Command })
		workers := runners.PoolRunnerNames(func(p runnerplugin.PoolSupport) bool { return p.Persistent && !p.Command })
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_TEST_RUNNER", "running the test command per lease requires %s; pass a persistent runner after -- for %s", commands, workers)
	}
	if c.SplitByExample && p.CommandSplitError != "" {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_SPLIT_BY_EXAMPLE", "%s", p.CommandSplitError)
	}
	if c.RunnerCount != 1 {
		c.errs.appendFieldError("--runner-count / BUILDKITE_TEST_ENGINE_RUNNER_COUNT", "requires a persistent runner after --")
	}
	if c.ResultPath == "" && p.RequiresResultPath {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_RESULT_PATH", "must not be blank")
	}
	c.validatePoolCommands(p, false)
	if err := c.validatePoolWorker(); err != nil {
		return err
	}
	c.resolveUploadToken()
	if len(c.errs) > 0 {
		return c.errs
	}
	return nil
}
