package config

import (
	"context"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/kballard/go-shellquote"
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

func (c *Config) supportsPoolCommand() bool {
	return c.TestRunner == "jest" || c.TestRunner == "playwright" || c.TestRunner == "pytest" || c.TestRunner == "vitest"
}

func (c *Config) SupportsPoolPlanning() bool {
	return c.TestRunner == "rspec" || c.supportsPoolCommand()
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
	if !c.SupportsPoolPlanning() {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_TEST_RUNNER", "pool planning requires rspec, jest, playwright, pytest or vitest")
	}
	// A Playwright example is one test in one project, but its file:line runs
	// the test in every project, so pools only lease Playwright files.
	if c.TestRunner == "playwright" && c.SplitByExample {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_SPLIT_BY_EXAMPLE", "split by example is not supported for Playwright pools")
	}
	c.validateVitestPoolSplit()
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
	if c.TestRunner != "rspec" && c.TestRunner != "pytest" {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_TEST_RUNNER", "a persistent runner after -- requires rspec or pytest; omit it to run jest, playwright or vitest with the test command")
	}
	c.PersistentRunner = true
	if c.RunnerCount < 1 {
		c.errs.appendFieldError("--runner-count / BUILDKITE_TEST_ENGINE_RUNNER_COUNT", "must be at least 1")
	}
	// buildkite-pytest reports buildkite-test-collector's JSON, so pytest
	// tests are planned with its scopes. A command with --junit-xml asks for
	// JUnit scopes, which wouldn't match.
	if c.TestRunner == "pytest" {
		for field, command := range map[string]string{"BUILDKITE_TEST_ENGINE_TEST_CMD": c.TestCommand, "BUILDKITE_TEST_ENGINE_RETRY_CMD": c.RetryCommand} {
			if strings.Contains(command, "--junit-xml") {
				c.errs.appendFieldError(field, "buildkite-pytest reports JSON; remove --junit-xml")
			}
		}
	}
	return c.validatePoolWorker()
}

func (c *Config) validateVitestPoolSplit() {
	if c.TestRunner == "vitest" && c.SplitByExample {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_SPLIT_BY_EXAMPLE", "split by example is not supported for Vitest pools")
	}
}

// ValidateForPoolConsume also checks what running the test command needs, and
// resolves the collector upload token like bktec run.
func (c *Config) ValidateForPoolConsume() error {
	if !c.supportsPoolCommand() {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_TEST_RUNNER", "running the test command per lease requires jest, playwright, pytest or vitest; pass a persistent runner after -- for rspec")
	}
	c.validateVitestPoolSplit()
	if c.RunnerCount != 1 {
		c.errs.appendFieldError("--runner-count / BUILDKITE_TEST_ENGINE_RUNNER_COUNT", "requires a persistent runner after --")
	}
	// Like bktec run, pytest writes its report to a temporary file by default.
	if c.ResultPath == "" && c.TestRunner != "pytest" {
		c.errs.appendFieldError("BUILDKITE_TEST_ENGINE_RESULT_PATH", "must not be blank")
	}
	if c.TestRunner == "pytest" {
		for field, command := range map[string]string{"BUILDKITE_TEST_ENGINE_TEST_CMD": c.TestCommand, "BUILDKITE_TEST_ENGINE_RETRY_CMD": c.RetryCommand} {
			if pytestStopsEarly(command) {
				c.errs.appendFieldError(field, "pool run doesn't support pytest options that stop at a failure, such as -x, --maxfail or --stepwise")
			}
		}
	}
	if err := c.validatePoolWorker(); err != nil {
		return err
	}
	c.resolveUploadToken()
	if len(c.errs) > 0 {
		return c.errs
	}
	return nil
}

// pytestStopsEarly reports whether a pytest command stops at a failure. The
// tests it doesn't run are missing from the report, so their leased files
// would pass.
func pytestStopsEarly(command string) bool {
	words, err := shellquote.Split(command)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(words, func(word string) bool {
		option, _, _ := strings.Cut(word, "=")
		switch option {
		case "-x", "--exitfirst", "--maxfail", "--sw", "--stepwise", "--sw-skip", "--stepwise-skip":
			return true
		}
		return false
	})
}
