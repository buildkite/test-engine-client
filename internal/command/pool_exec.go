package command

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/config"
	"github.com/buildkite/test-engine-client/v3/internal/debug"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/programstatus"
	"github.com/buildkite/test-engine-client/v3/internal/runner"
	"github.com/buildkite/test-engine-client/v3/internal/runnerexec"
	"github.com/urfave/cli/v3"
)

// PoolExec leases from the pool bktec pool plan created, running one
// persistent process. Native bktec uploads are never invoked here.
func PoolExec(ctx context.Context, cfg *config.Config, files string, argv []string, retries int, opts runnerexec.Options) error {
	if len(argv) == 0 {
		return errors.New("pool exec requires a runner executable")
	}
	processes, err := multiProcessRunner(cfg)
	if err != nil {
		return err
	}
	return poolWork(ctx, cfg, files, retries, func(ctx context.Context, source *poolSource) error {
		// #nosec G204 G702 -- the runner executable and arguments are explicitly supplied by the CLI user after --.
		cmd := exec.Command(argv[0], argv[1:]...)
		// Leave Stdin nil, like pool consume: exec.Cmd then gives the runner
		// /dev/null. Setpgid puts the runner in a background process group, and
		// a terminal stdin can stop it with SIGTTOU before it handshakes, for
		// example when Python's readline setup changes the terminal settings.
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if source.runnerCount > 1 {
			cmd.Env = append(os.Environ(), processes.RunnerProcessEnv(source.runner, source.runnerCount)...)
			out := &prefixWriter{w: os.Stdout, prefix: runnerPrefix(source.runner)}
			defer out.flush()
			cmd.Stdout, cmd.Stderr = out, out
		}
		return runnerexec.Run(ctx, cmd, source, opts)
	})
}

// multiProcessRunner returns the runner that names each of a job's runner
// processes, or nil for one runner. It rejects --runner-count above 1 for
// runners that can't run several.
func multiProcessRunner(cfg *config.Config) (runner.MultiProcessRunner, error) {
	if cfg.RunnerCount <= 1 {
		return nil, nil
	}
	testRunner, err := runner.DetectRunner(cfg)
	if err != nil {
		return nil, err
	}
	processes, ok := testRunner.MultiProcessRunner()
	if !ok {
		return nil, fmt.Errorf("--runner-count above 1 isn't supported for %s", cfg.TestRunner)
	}
	return processes, nil
}

// runnerPrefix names runner i in its output and lease log lines.
func runnerPrefix(i int) string {
	return fmt.Sprintf("[runner %d] ", i)
}

// outputMu keeps lines from several runners whole on stdout.
var outputMu sync.Mutex

// prefixWriter writes complete lines with a prefix naming their runner.
type prefixWriter struct {
	w      io.Writer
	prefix string
	buf    []byte
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.buf = append(p.buf, b...)
	for {
		i := bytes.IndexByte(p.buf, '\n')
		if i < 0 {
			return len(b), nil
		}
		p.writeLine(p.buf[:i+1])
		p.buf = p.buf[i+1:]
	}
}

func (p *prefixWriter) flush() {
	if len(p.buf) > 0 {
		p.writeLine(append(p.buf, '\n'))
		p.buf = nil
	}
}

func (p *prefixWriter) writeLine(line []byte) {
	outputMu.Lock()
	defer outputMu.Unlock()
	fmt.Fprintf(p.w, "%s%s", p.prefix, line)
}

// leaseHeartbeater renews several leases in one request.
type leaseHeartbeater interface {
	HeartbeatLeases(ctx context.Context, poolID string, leaseIDs []string) (map[string]api.LeaseHeartbeat, error)
}

const (
	// sharedEmptyLeaseTTL is how long a job's runners reuse an empty lease
	// response, a little under a worker's 7-second empty lease backoff, so
	// N idle runners make about one empty lease request per backoff instead of
	// N and stay under the Scheduler's per-job empty lease quota.
	sharedEmptyLeaseTTL = 6 * time.Second
	// sharedHeartbeatTTL is how long a lease's renewal from another lease's
	// heartbeat stands in for its own, capped further for short leases.
	sharedHeartbeatTTL = 45 * time.Second
)

// runnerScheduler is the Scheduler client that a job's runners share. It
// shares empty lease responses, and renews all of the job's leases together
// when any one of them heartbeats.
type runnerScheduler struct {
	poolScheduler
	heartbeats leaseHeartbeater

	mu         sync.Mutex
	emptyUntil time.Time
	emptyState string
	// leases holds the job's leases that heartbeat together, with their last
	// renewal. Completing or releasing a lease removes it first, because one
	// lease the Scheduler no longer holds fails the whole heartbeat.
	leases map[string]sharedHeartbeat
	// heartbeating serializes heartbeat requests, so a lease waiting on one
	// reuses its renewal instead of sending another.
	heartbeating sync.Mutex
	// acquiring holds one token, serializing lease requests so runners waiting
	// on one reuse its empty response instead of each sending another.
	acquiring chan struct{}
}

type sharedHeartbeat struct {
	api.LeaseHeartbeat
	at time.Time
}

func newRunnerScheduler(client poolScheduler) *runnerScheduler {
	r := &runnerScheduler{poolScheduler: client, leases: map[string]sharedHeartbeat{}, acquiring: make(chan struct{}, 1)}
	r.heartbeats, _ = client.(leaseHeartbeater)
	return r
}

func (r *runnerScheduler) AcquireLease(ctx context.Context, poolID string) (api.LeaseResponse, error) {
	select {
	case r.acquiring <- struct{}{}:
		defer func() { <-r.acquiring }()
	case <-ctx.Done():
		return api.LeaseResponse{}, ctx.Err()
	}
	r.mu.Lock()
	if time.Now().Before(r.emptyUntil) {
		var response api.LeaseResponse
		response.Pool.ID, response.Pool.State = poolID, r.emptyState
		r.mu.Unlock()
		return response, nil
	}
	r.mu.Unlock()
	response, err := r.poolScheduler.AcquireLease(ctx, poolID)
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case err != nil:
	case response.Lease != nil:
		r.leases[response.Lease.ID] = sharedHeartbeat{}
	case response.Pool.State != "consumed":
		r.emptyUntil, r.emptyState = time.Now().Add(sharedEmptyLeaseTTL), response.Pool.State
	}
	return response, err
}

func (r *runnerScheduler) HeartbeatLease(ctx context.Context, poolID, leaseID string) (api.LeaseHeartbeat, error) {
	r.heartbeating.Lock()
	defer r.heartbeating.Unlock()
	r.mu.Lock()
	cached, shared := r.leases[leaseID]
	var ids []string
	if shared && r.heartbeats != nil {
		// Stop reusing a renewal before the next heartbeat, due one third of the way to expiry.
		age := time.Since(cached.at)
		if age < sharedHeartbeatTTL && (cached.PoolConsumed || age < cached.ExpiresAt.Sub(cached.at)/4) {
			r.mu.Unlock()
			return cached.LeaseHeartbeat, nil
		}
		ids = append(ids, leaseID)
		for id := range r.leases {
			if id != leaseID {
				ids = append(ids, id)
			}
		}
	}
	r.mu.Unlock()
	if len(ids) > 1 {
		heartbeats, err := r.heartbeats.HeartbeatLeases(ctx, poolID, ids)
		if err == nil {
			r.mu.Lock()
			for id, heartbeat := range heartbeats {
				if _, ok := r.leases[id]; ok {
					r.leases[id] = sharedHeartbeat{heartbeat, time.Now()}
				}
			}
			r.mu.Unlock()
			return heartbeats[leaseID], nil
		}
		// Another lease may have been lost or reached its maximum lifetime;
		// renew this one alone, and it removes itself if it fails too.
		debug.Printf("Shared heartbeat for %d leases failed; renewing lease %s alone: %v", len(ids), leaseID, err)
	}
	heartbeat, err := r.poolScheduler.HeartbeatLease(ctx, poolID, leaseID)
	r.mu.Lock()
	if _, ok := r.leases[leaseID]; ok {
		if err != nil {
			delete(r.leases, leaseID)
		} else {
			r.leases[leaseID] = sharedHeartbeat{heartbeat, time.Now()}
		}
	}
	r.mu.Unlock()
	return heartbeat, err
}

func (r *runnerScheduler) CompleteLease(ctx context.Context, poolID, leaseID string, results []api.AttemptResult) error {
	r.unshare(leaseID)
	return r.poolScheduler.CompleteLease(ctx, poolID, leaseID, results)
}

func (r *runnerScheduler) ReleaseLease(ctx context.Context, poolID, leaseID string) error {
	r.unshare(leaseID)
	return r.poolScheduler.ReleaseLease(ctx, poolID, leaseID)
}

func (r *runnerScheduler) unshare(leaseID string) {
	r.mu.Lock()
	delete(r.leases, leaseID)
	r.mu.Unlock()
}

// errPoolPlanFellBack is why a worker given cfg.PoolFallback runs a local
// split.
var errPoolPlanFellBack = errors.New("bktec pool plan fell back to a local split")

// poolRunner runs the batches a pool source offers until the source finishes.
type poolRunner func(context.Context, *poolSource) error

// poolWork fetches the pool bktec pool plan created, then runs this worker's
// leases with run. Workers never create pools, so that a build plans its pool
// once instead of once per worker.
func poolWork(ctx context.Context, cfg *config.Config, files string, retries int, run poolRunner) error {
	if retries < 0 {
		return errors.New("local retry count must not be negative")
	}
	if cfg.AccessToken == "" && !cfg.OIDC {
		return errors.New("test pools require a supplied Scheduler OIDC token or agent OIDC authentication")
	}
	if cfg.PoolFallback {
		printWarn("Pool Plan Fallback", "bktec pool plan did not create a test pool")
		return runStaticSplit(ctx, cfg, errPoolPlanFellBack, files, retries, run)
	}
	printPlanningBanner(os.Stderr)
	var mint func(context.Context) (string, error)
	if cfg.OIDC {
		mint = cfg.RequestSchedulerOIDCToken
	}
	client := api.NewClient(api.ClientConfig{
		ServerBaseURL: cfg.ServerBaseURL, SchedulerBaseURL: cfg.SchedulerBaseURL,
		LeaseTTLSeconds:  cfg.PoolLeaseTTLSeconds,
		OrganizationSlug: cfg.OrganizationSlug, TokenProvider: refreshingPoolToken(cfg.AccessToken, mint, cfg.OIDCLifetime),
	})
	pool, err := ResolvePool(ctx, cfg, files, client, true)
	if err != nil {
		return poolExecFallback(ctx, cfg, err, files, retries, run)
	}
	switch pool.State {
	case "populating", "consuming", "consumed":
		// GET and idempotent planning POST return the same representation.
	default:
		return fmt.Errorf("test pool %s has unsupported state %q", pool.ID, pool.State)
	}
	var checkJob func(context.Context) (bool, error)
	var scheduler poolScheduler = client
	var retry *jobRetryScheduler
	if cfg.JobID != "" {
		retried := cfg.JobRetryCount > 0
		checkJob = func(ctx context.Context) (bool, error) {
			return client.WaitForPoolJob(ctx, pool.ID, cfg.JobID, retried)
		}
		if retried {
			retry = &jobRetryScheduler{Client: client}
			scheduler = retry
		}
	}
	if pool.State == "consumed" && retry != nil && pool.MutedTests != nil {
		// Start the runner only when this job has failures to rerun.
		response, ok, err := retry.acquireRetry(ctx, pool.ID)
		if err != nil {
			return err
		}
		if ok && response.Lease != nil {
			// No runner owns the lease until the first one connects.
			startup := &poolSource{leaseLog: leaseLog}
			retry.granted = startup.track(client, pool.ID, *response.Lease, response.Pool.State)
			pool.State = response.Pool.State
		}
	}
	if pool.State == "consumed" {
		legacy := checkJob == nil
		if checkJob != nil {
			failed, err := checkJob(ctx)
			var unavailable *api.NotFoundError
			if err != nil && !errors.As(err, &unavailable) {
				return err
			}
			if failed {
				return cli.Exit("This job participated in a terminal Test Scheduler failure.", 1)
			}
			legacy = unavailable != nil
		}
		// Keep the previous retry behavior without a job ID or job API support.
		if legacy && cfg.JobRetryCount > 0 {
			results, err := client.WaitForPoolResults(ctx, pool.ID)
			if err != nil {
				return err
			}
			if results.Failed > 0 || results.Errored > 0 {
				return cli.Exit(fmt.Sprintf("This Test Scheduler pool has already finished with %d failed and %d errored attempts. Retrying a job doesn't re-run its tests; rebuild instead, or use --local-retry-count to retry failed tests within a worker.", results.Failed, results.Errored), 1)
			}
		}
		fmt.Println("+++ Buildkite Test Engine Client: No tests to run on this node")
		debug.Printf("Pool already consumed; skipping runner")
		return nil
	}
	// Server-planned pools publish entries, the muted-tests snapshot, and their
	// ready state atomically. An externally visible ready pool without a snapshot
	// is therefore a manual pool, which pool workers cannot account for safely.
	if pool.MutedTests == nil {
		return fmt.Errorf("test pool %s is missing its muted tests snapshot", pool.ID)
	}
	debug.Printf("Pool ready (state=%s); starting runner", pool.State)
	if retry != nil {
		defer retry.releaseGranted(pool.ID)
	}
	if cfg.JobRetryCount == 0 && cfg.NodeIndex >= 0 {
		scheduler = &idleScheduler{Client: client, index: cfg.NodeIndex, exit: make(chan struct{})}
	}
	return runPoolRunners(ctx, scheduler, pool, retries, cfg.JobRetryCount, max(cfg.RunnerCount, 1), leaseLog, run, checkJob)
}

// runnerScheduler serializes acquisitions across runners. Count each grant
// before another poll can start, through reporting and joining its prefetch.
// The shared heartbeat set drops leases too early to tell us this.
type idleScheduler struct {
	*api.Client
	index  int
	active atomic.Int64
	exit   chan struct{}
	legacy bool
}

func (s *idleScheduler) AcquireLease(ctx context.Context, poolID string) (api.LeaseResponse, error) {
	select {
	case <-s.exit:
		// A runner queued behind the final poll must not request more work.
		var response api.LeaseResponse
		response.Pool.State = "consuming"
		return response, nil
	default:
	}
	var response api.LeaseResponse
	var err error
	if !s.legacy && s.active.Load() == 0 {
		// Include retries and rate-limit waits in the Scheduler's exit window.
		start := time.Now()
		response, err = s.AcquireIdleLease(ctx, poolID, s.index)
		var refused *api.LeaseHTTPError
		switch {
		case errors.As(err, &refused) && refused.Status == http.StatusUnprocessableEntity &&
			refused.Message == "request body may contain only lease_ttl_seconds":
			s.legacy = true
			response, err = s.Client.AcquireLease(ctx, poolID)
		case err == nil && response.Lease == nil && response.Pool.State == "consuming" &&
			response.WorkerAction == "exit" && time.Since(start) < 30*time.Second:
			close(s.exit)
		}
	} else {
		response, err = s.Client.AcquireLease(ctx, poolID)
	}
	if err == nil && response.Lease != nil {
		s.active.Add(1)
	}
	return response, err
}

// jobRetryScheduler leases for a retried Buildkite job. While the pool's
// original run is active it leases normally. After that it leases new attempts
// on the failed entries the job's retry ancestors contributed to, until none
// are left. Retry attempts heartbeat, complete and release like any other, so
// their results update the pool's original entries.
type jobRetryScheduler struct {
	*api.Client
	mu sync.Mutex
	// granted is a retry lease acquired before the runner started.
	granted *poolLease
	// originalRun is set while the original run was last found active.
	originalRun bool
	// unavailable is set when the server or pool can't lease job retries.
	unavailable bool
	// done is set once a retry request leased nothing. The job has then been
	// given every entry it can retry, so asking again would lease nothing.
	done bool
}

func (r *jobRetryScheduler) AcquireLease(ctx context.Context, poolID string) (api.LeaseResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.granted != nil {
		lease := r.granted
		r.granted = nil
		lease.stop()
		if !lease.owned || !time.Now().Before(lease.expires) {
			return api.LeaseResponse{}, errors.New("lost retry lease during runner startup")
		}
		lease.ExpiresAt = lease.expires
		response := api.LeaseResponse{Lease: &lease.Lease}
		response.Pool.ID, response.Pool.State = poolID, lease.state
		return response, nil
	}
	if response, ok, err := r.acquireRetryLocked(ctx, poolID); ok || err != nil {
		return response, err
	}
	response, err := r.Client.AcquireLease(ctx, poolID)
	if err != nil || response.Lease != nil || !r.originalRun {
		return response, err
	}
	if response.Pool.State != "consumed" {
		// Another job may have reopened the pool between polls. Only
		// GetPool distinguishes that retry round from the original run.
		pool, err := r.GetPool(ctx, poolID)
		if err != nil {
			return response, err
		}
		retryActive := pool.State == "consuming" && pool.Retried != nil && *pool.Retried
		if pool.State != "consumed" && !retryActive {
			// Older servers omit retried. Probe again on the next acquisition.
			r.originalRun = pool.Retried != nil
			return response, nil
		}
	}
	r.originalRun = false
	if retryResponse, ok, err := r.acquireRetryLocked(ctx, poolID); ok || err != nil {
		return retryResponse, err
	}
	return response, nil
}

// releaseGranted returns a retry lease acquired before the runner started, if
// the runner never took it, so other jobs' outcome checks don't wait for it to
// expire.
func (r *jobRetryScheduler) releaseGranted(poolID string) {
	r.mu.Lock()
	granted := r.granted
	r.granted = nil
	r.mu.Unlock()
	if granted == nil {
		return
	}
	granted.stop()
	if !granted.owned {
		return
	}
	ctx, cancel := context.WithDeadline(context.Background(), granted.expires)
	defer cancel()
	if err := r.ReleaseLease(ctx, poolID, granted.ID); err != nil {
		leaseLog.Printf("Failed to release unused retry lease %s: %v", granted.ID, err)
	}
}

func (r *jobRetryScheduler) acquireRetry(ctx context.Context, poolID string) (api.LeaseResponse, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.acquireRetryLocked(ctx, poolID)
}

// acquireRetryLocked returns false when the job should lease normally instead.
func (r *jobRetryScheduler) acquireRetryLocked(ctx context.Context, poolID string) (api.LeaseResponse, bool, error) {
	if r.originalRun || r.unavailable {
		return api.LeaseResponse{}, false, nil
	}
	var response api.LeaseResponse
	if r.done {
		response.Pool.ID, response.Pool.State = poolID, "consumed"
		return response, true, nil
	}
	response, err := r.AcquireRetryLease(ctx, poolID)
	var refused *api.LeaseHTTPError
	switch {
	case err == nil:
		if response.Lease != nil {
			// A granted retry lease means the pool is consuming, even when
			// Rails' projected state still lags at consumed.
			response.Pool.State = "consuming"
		} else {
			// Nothing is left for this job, even while other jobs' retries keep
			// the pool consuming. The job's outcome check waits for those.
			response.Pool.State = "consumed"
			r.done = true
		}
		return response, true, nil
	case !errors.As(err, &refused):
		return response, false, err
	case refused.Status == http.StatusConflict && refused.Code == api.LeaseErrorCodeOriginalRunActive:
		r.originalRun = true
		return response, false, nil
	case refused.Status == http.StatusNotFound || refused.Code == api.LeaseErrorCodeRetryUnsupported || refused.Code == api.LeaseErrorCodeRetryWindowClosed:
		// Older servers, pools that don't record failed entries' jobs, and
		// pools past their retry window keep the previous retry behavior.
		r.unavailable = true
		debug.Printf("Job retry leases unavailable (%v); leasing normally", err)
		return response, false, nil
	default:
		return response, false, err
	}
}

// poolExecFallback runs this job's share of a static split when Test Scheduler
// is unavailable before leasing starts, like bktec run's local fallback. Once
// leasing has started, other workers may already have run some tests, so
// failures after that point are never recovered this way.
func poolExecFallback(ctx context.Context, cfg *config.Config, err error, files string, retries int, run poolRunner) error {
	if !poolSchedulerUnavailable(ctx, err) {
		return poolFatal(err)
	}
	warnPoolFallback(err)
	return runStaticSplit(ctx, cfg, err, files, retries, run)
}

// runStaticSplit runs this job's share of a local split of the tests, after
// err stopped the pool from being used.
func runStaticSplit(ctx context.Context, cfg *config.Config, err error, files string, retries int, run poolRunner) error {
	if cfg.Parallelism < 1 || cfg.NodeIndex < 0 || cfg.NodeIndex >= cfg.Parallelism {
		return fmt.Errorf("%w; cannot fall back to a static split: BUILDKITE_PARALLEL_JOB (%d) must be less than BUILDKITE_PARALLEL_JOB_COUNT (%d)", err, cfg.NodeIndex, cfg.Parallelism)
	}
	testRunner, detectErr := runner.DetectRunner(cfg)
	if detectErr != nil {
		return fmt.Errorf("%w; cannot fall back to a static split: %w", err, detectErr)
	}
	targets, discoverErr := getTestTargets(cfg, testRunner, files)
	if discoverErr != nil {
		return fmt.Errorf("%w; cannot fall back to a static split: %w", err, discoverErr)
	}
	fallback := plan.CreateFallbackPlan(targets, cfg.Parallelism)
	printPlanningSummary(os.Stderr, fallback, "local fallback", cfg)
	share := fallback.Tasks[strconv.Itoa(cfg.NodeIndex)].Tests
	if len(share) == 0 {
		fmt.Println("+++ Buildkite Test Engine Client: No tests to run on this node")
		return nil
	}
	scheduler := &fallbackScheduler{}
	for i, test := range share {
		// One selector per lease keeps each batch well inside the runner batch
		// timeout, since a local split has no timings to size batches with.
		scheduler.leases = append(scheduler.leases, api.Lease{
			ID: fmt.Sprintf("fallback-%d", i+1),
			Attempts: []api.LeaseAttempt{{
				ID:           fmt.Sprintf("fallback-%d", i+1),
				SelectorType: "test_plan_test_case_v1",
				Selector:     plan.TestCase{Format: plan.TestCaseFormatSelector, Value: test.Path},
			}},
		})
	}
	// Local leases are an implementation detail; like bktec run, show only the
	// runner's output and the final result.
	// Several runners share the job's share through the one fallback scheduler.
	return runPoolRunners(ctx, scheduler, api.Pool{ID: "fallback", State: "consuming"}, retries, cfg.JobRetryCount, max(cfg.RunnerCount, 1), log.New(io.Discard, "", 0), run, nil)
}

// fallbackLeaseTTL is how long a local fallback lease stays owned between
// heartbeats; nothing else can take its tests.
const fallbackLeaseTTL = 10 * time.Minute

// fallbackScheduler serves a static split's share as local leases, so the
// fallback reuses the pool runner, local retries and results.
type fallbackScheduler struct {
	mu     sync.Mutex
	leases []api.Lease
}

func (f *fallbackScheduler) AcquireLease(context.Context, string) (api.LeaseResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var response api.LeaseResponse
	response.Pool.State = "consumed"
	if len(f.leases) > 0 {
		lease := f.leases[0]
		f.leases = f.leases[1:]
		lease.ExpiresAt = time.Now().Add(fallbackLeaseTTL)
		response.Lease = &lease
		response.Pool.State = "consuming"
	}
	return response, nil
}

func (f *fallbackScheduler) HeartbeatLease(context.Context, string, string) (api.LeaseHeartbeat, error) {
	return api.LeaseHeartbeat{ExpiresAt: time.Now().Add(fallbackLeaseTTL)}, nil
}

func (f *fallbackScheduler) CompleteLease(context.Context, string, string, []api.AttemptResult) error {
	return nil
}

func (f *fallbackScheduler) ReleaseLease(context.Context, string, string) error { return nil }

func runPool(ctx context.Context, client poolScheduler, pool api.Pool, retries, jobRetryCount int, leases *log.Logger, run poolRunner, checkJob func(context.Context) (bool, error)) error {
	return runPoolRunners(ctx, client, pool, retries, jobRetryCount, 1, leases, run, checkJob)
}

// runPoolRunners runs `runners` persistent runners, each with its own pool
// source: its own socket, session, lease, heartbeat and prefetch. They share
// the client, its token and empty lease responses. A Scheduler or accounting
// error stops them all; a runner crash stops only that runner.
func runPoolRunners(ctx context.Context, client poolScheduler, pool api.Pool, retries, jobRetryCount, runners int, leases *log.Logger, run poolRunner, checkJob func(context.Context) (bool, error)) (result error) {
	fmt.Println("+++ Buildkite Test Engine Client: Running tests")
	programstatus.Working("Running tests")
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle, _ := client.(*idleScheduler)
	var exit <-chan struct{}
	if idle != nil {
		exit = idle.exit
	}
	var prefetchSlot chan struct{}
	if runners > 1 {
		client = newRunnerScheduler(client)
		prefetchSlot = make(chan struct{}, 1)
	}
	sources := make([]*poolSource, runners)
	runErrs := make([]error, runners)
	var wg sync.WaitGroup
	for i := range sources {
		sourceCtx, sourceCancel := context.WithCancel(workCtx)
		source := newPoolSource(sourceCancel)
		source.exit = exit
		if idle != nil {
			source.active = &idle.active
		}
		source.runner, source.runnerCount = i, runners
		source.prefetchSlot = prefetchSlot
		source.stopJob = cancel
		source.leaseLog = leases
		if runners > 1 {
			source.leaseLog = log.New(leases.Writer(), runnerPrefix(i), 0)
		}
		source.connected = make(chan struct{})
		sources[i] = source
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer sourceCancel()
			done := make(chan struct{})
			go func() { defer close(done); source.work(sourceCtx, client, pool, retries) }()
			runErrs[i] = run(sourceCtx, source)
			// A crashed runner fails the job when every runner has stopped, but
			// the others keep running their leases instead of erroring them.
			source.mu.Lock()
			source.runnerExited = true
			source.mu.Unlock()
			sourceCancel()
			<-done
		}()
	}
	wg.Wait()
	var err, sourceErr error
	var passed, failed, errored int
	// The Scheduler can confirm that local failures don't fail this job.
	// Wait for that decision before marking the last failed test.
	defer func() {
		printPoolSummary(os.Stdout, sources, result)
		if result == nil && (failed > 0 || errored > 0) {
			fmt.Println("Test Scheduler confirmed no terminal failures for this worker.")
		}
	}()
	for i, source := range sources {
		err = errors.Join(err, runErrs[i])
		sourceErr = errors.Join(sourceErr, source.err)
		passed += source.passedAttempts
		failed += source.failedAttempts
		errored += source.erroredAttempts
	}
	outcome := sourceErr
	if failed != 0 || errored != 0 {
		outcome = errors.Join(sourceErr, fmt.Errorf("pool execution: passed attempts: %d; failed attempts: %d; errored attempts: %d", passed, failed, errored))
	}
	debug.Printf("Pool runner stopped (runner error=%v, worker error=%v)", err, outcome)
	if err == nil && outcome == nil {
		fmt.Fprintf(os.Stdout, "pool execution: passed attempts: %d; failed attempts: 0; errored attempts: 0\n", passed)
	}
	// Execution and accounting failures must not be masked by a successful
	// Scheduler outcome. Attempt failures alone defer to the job's contribution.
	// Retried jobs also need the check for terminal failures in retry ancestors.
	select {
	case <-exit:
		// The Scheduler has already cleared this job's reported attempts.
		return errors.Join(err, sourceErr)
	default:
	}
	if err == nil && sourceErr == nil && checkJob != nil && (jobRetryCount > 0 || failed > 0 || errored > 0) {
		participated, checkErr := checkJob(ctx)
		var unavailable *api.NotFoundError
		if !errors.As(checkErr, &unavailable) {
			if checkErr != nil {
				return checkErr
			}
			if participated {
				return cli.Exit("This job participated in a terminal Test Scheduler failure.", 1)
			}
			return nil
		}
		debug.Printf("Job failure API unavailable; using local attempt results")
	}
	if err == nil && sourceErr == nil && errored == 0 && failed > 0 {
		return cli.Exit(outcome, 1)
	}
	return errors.Join(err, outcome)
}

func printPoolSummary(w io.Writer, sources []*poolSource, result error) {
	failed, errored := poolSummary(sources)
	if len(failed) == 0 && len(errored) == 0 {
		return
	}
	fmt.Fprintln(w, "+++ ========== Buildkite Test Engine Pool Summary ==========")
	jobFailed := result != nil && !errors.Is(result, runnerexec.ErrInterrupted)
	if len(failed) > 0 {
		fmt.Fprintln(w, "❌ Failed Entries:")
		entry := ""
		examplesStarted := false
		for i, test := range failed {
			indent := ""
			if test.entry.Format == plan.TestCaseFormatExample {
				if !examplesStarted {
					fmt.Fprintln(w)
					examplesStarted = true
				}
			} else {
				indent = "  "
				if next := attemptSelector(test.entry); next != entry {
					if entry != "" {
						fmt.Fprintln(w)
					}
					entry = next
					fmt.Fprintf(w, "- %s:\n", entry)
				}
			}
			fmt.Fprintf(w, "%s- %s", indent, reportedTestDescription(test.test))
			if jobFailed && i == len(failed)-1 {
				programstatus.FailedTests(programstatus.Summary(result))
			}
			fmt.Fprintln(w)
		}
	}
	if len(errored) > 0 {
		if len(failed) > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, "🚨 Errored Attempts:")
		for _, attempt := range errored {
			selector := attemptSelector(attempt.Selector)
			if selector == "" {
				fmt.Fprintf(w, "- attempt %s\n", attempt.ID)
			} else {
				fmt.Fprintf(w, "- %s (attempt %s)\n", selector, attempt.ID)
			}
		}
	}
	if jobFailed && len(failed) == 0 {
		fmt.Fprintln(w, "+++ Test run result")
	} else {
		fmt.Fprintln(w, "==========================================================")
	}
}

func reportedTestDescription(test runner.ReportedTest) string {
	name := strings.TrimSpace(test.TestCase.Scope + " " + test.TestCase.Name)
	reference := reportedTestReference(test)
	if name == "" {
		return reference
	}
	if reference == "" {
		return name
	}
	return fmt.Sprintf("%s (%s)", name, reference)
}

func reportedTestReference(test runner.ReportedTest) string {
	if test.Location != "" {
		locationFile := test.Location
		if colon := strings.LastIndexByte(locationFile, ':'); colon >= 0 {
			locationFile = locationFile[:colon]
		}
		if strings.TrimPrefix(locationFile, "./") == strings.TrimPrefix(test.Selector, "./") {
			return test.Location
		}
	}
	if test.TestCase.Identifier != "" {
		return test.TestCase.Identifier
	}
	if test.TestCase.Path != "" {
		return test.TestCase.Path
	}
	return test.Location
}

func attemptSelector(test plan.TestCase) string {
	switch test.Format {
	case plan.TestCaseFormatSelector:
		return test.Value
	case plan.TestCaseFormatExample:
		if test.Identifier != "" {
			return test.Identifier
		}
	}
	return test.Path
}

// jwtExpiration is only for scheduling refresh, not for authenticating a token;
// the Scheduler verifies the supplied token's signature and claims.
func jwtExpiration(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(data, &claims) != nil || claims.Exp <= 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}

func refreshingPoolToken(initial string, request func(context.Context) (string, error), lifetime time.Duration) func(context.Context) (string, error) {
	var mu sync.Mutex
	token := initial
	expires := jwtExpiration(initial)
	refresh := time.Time{}
	if !expires.IsZero() && request != nil {
		refresh = time.Now().Add(time.Until(expires) / 2)
	} else if request != nil && initial != "" {
		// Unknown supplied expiry: use it once, then mint rather than guessing.
		refresh = time.Now()
	}
	first := initial != ""
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if first {
			first = false
			if expires.IsZero() || time.Now().Before(expires) {
				return token, nil
			}
		}
		if token != "" && (refresh.IsZero() || time.Now().Before(refresh)) && (expires.IsZero() || time.Now().Before(expires)) {
			return token, nil
		}
		if request == nil {
			return "", errors.New("supplied Scheduler OIDC token expired; enable OIDC to refresh it")
		}
		next, err := request(ctx)
		if err != nil {
			if token == initial && initial != "" {
				if expires.IsZero() || time.Now().Before(expires) {
					debug.Printf("Pool token refresh unavailable; using supplied token until expiry")
					return token, nil
				}
				return "", fmt.Errorf("supplied Scheduler OIDC token expired and agent refresh failed: %w", err)
			}
			return "", err
		}
		if next == "" {
			return "", errors.New("agent returned an empty Scheduler OIDC token")
		}
		token = next
		// Refresh halfway through the requested lifetime; never serve a stale token
		// when refresh fails. A zero lifetime disables caching, not authentication.
		refresh = time.Now().Add(lifetime / 2)
		expires = jwtExpiration(next)
		if !expires.IsZero() && !time.Now().Before(expires) {
			return "", errors.New("agent returned an expired Scheduler OIDC token")
		}
		if !expires.IsZero() && refresh.After(time.Now().Add(time.Until(expires)/2)) {
			refresh = time.Now().Add(time.Until(expires) / 2)
		}
		return token, nil
	}
}
