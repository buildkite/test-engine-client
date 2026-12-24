package command

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buildkite/test-engine-client/v3/internal/api"
	"github.com/buildkite/test-engine-client/v3/internal/debug"
	"github.com/buildkite/test-engine-client/v3/internal/plan"
	"github.com/buildkite/test-engine-client/v3/internal/runner"
	"github.com/buildkite/test-engine-client/v3/internal/runnerexec"
)

type poolScheduler interface {
	AcquireLease(context.Context, string) (api.LeaseResponse, error)
	HeartbeatLease(context.Context, string, string) (api.LeaseHeartbeat, error)
	CompleteLease(context.Context, string, string, []api.AttemptResult) error
	ReleaseLease(context.Context, string, string) error
}

// All protocol callbacks are nonblocking; network and report work runs outside
// the host lock. One worker holds one lease, including its local retries.
// leaseLog reports each lease's lifecycle in the job log alongside runner
// output. log.Logger serializes writes from heartbeat and prefetch goroutines.
var leaseLog = log.New(os.Stdout, "", 0)

type poolSource struct {
	mu              sync.Mutex
	pending         *runnerexec.Batch
	dispatched      bool
	dispatchable    bool
	terminating     bool
	undispatchable  bool
	current         *poolLease
	reason          string
	err             error
	passedAttempts  int
	failedAttempts  int
	erroredAttempts int
	reportedTests   map[string]poolReportedTest
	erroredWork     map[string]api.LeaseAttempt
	sequence        int
	retryRound      int
	results         chan runnerexec.Result
	starts          chan batchStart
	cancel          context.CancelFunc
	leaseLog        *log.Logger
	// runner is this source's index among the job's runnerCount runners.
	runner, runnerCount int
	// prefetchSlot limits a job with several runners to one early prefetched
	// lease at a time. Nil leaves prefetching unlimited.
	prefetchSlot chan struct{}
	// stopJob stops the job's other runners. A Scheduler or accounting error
	// calls it, but a stop caused by this source's runner doesn't, so the
	// others keep running their leases. Nil stops only this source.
	stopJob func()
	// runnerExited is set once the runner process has returned, so stops
	// that follow it don't stop the job.
	runnerExited bool
	// connected is closed once a runner can take batches. Leases wait for it,
	// so a runner that never starts doesn't hold tests other workers could
	// run. Nil doesn't wait.
	connected chan struct{}
	// Worker goroutine only; inputs to leasePrefetch.schedule.
	pace                float64       // actual runtime / duration estimate; 0 until observed
	lastAcquireDuration time.Duration // how long the last lease request took
	// Background releases of idle prefetched leases; work joins them on exit.
	releasing sync.WaitGroup
	// Shared by all runners eligible for idle exit.
	active *atomic.Int64
	exit   <-chan struct{}
}

// poolLease is one Scheduler lease and its heartbeat. Ownership fields are
// guarded by poolSource.mu.
type poolLease struct {
	api.Lease
	state   string
	owned   bool
	expires time.Time
	stop    func()
	// A consumed heartbeat may arrive while CompleteLease is returning success.
	completing bool
}

type batchStart struct {
	id string
	at time.Time
}

func newPoolSource(cancel context.CancelFunc) *poolSource {
	return &poolSource{
		results:       make(chan runnerexec.Result, 1),
		starts:        make(chan batchStart, 1),
		cancel:        cancel,
		leaseLog:      leaseLog,
		reportedTests: make(map[string]poolReportedTest),
		erroredWork:   make(map[string]api.LeaseAttempt),
	}
}
func (s *poolSource) Next() (*runnerexec.Batch, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, "", s.err
	}
	batch := s.pending
	s.pending = nil
	return batch, s.reason, nil
}
func (s *poolSource) Dispatched(batch runnerexec.Batch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	lease := s.current
	if !s.dispatchable || s.terminating || lease == nil || !lease.owned || !time.Now().Before(lease.expires) {
		return errors.New("lease no longer owned at dispatch")
	}
	firstDispatch := !s.dispatched
	s.dispatchable = false
	s.dispatched = true
	if s.retryRound > 0 {
		debug.Printf("Dispatched local retry batch %s to runner (round=%d)", batch.ID, s.retryRound)
	} else {
		// Replace any stale start; this is the only sender and holds s.mu.
		select {
		case <-s.starts:
		default:
		}
		s.starts <- batchStart{id: batch.ID, at: time.Now()}
		debug.Printf("Dispatched pool batch %s to runner", batch.ID)
	}
	if firstDispatch {
		// Log the lease's costs once, before the runner receives it. Local
		// retries can run individual examples whose estimates we don't have.
		unknown := 0
		for _, a := range lease.Attempts {
			duration, estimator := a.Costs.DurationP90MS, "p90"
			if duration == 0 {
				duration, estimator = a.Costs.DurationP50MS, "p50"
			}
			if duration == 0 {
				unknown++
				debug.Printf("Pool batch %s entry %s estimated duration: unknown", batch.ID, attemptSelector(a.Selector))
			} else {
				debug.Printf("Pool batch %s entry %s estimated duration: %s (%s)", batch.ID, attemptSelector(a.Selector), time.Duration(duration)*time.Millisecond, estimator)
			}
		}
		s.leaseLog.Printf("Pool batch %s estimated duration (known total: %s; unknown: %d)", batch.ID, leaseEstimate(lease.Attempts), unknown)
	}
	return nil
}

// retrying reports whether the offered batch retries a lease's failed tests,
// rather than running the lease, which can also lease individual tests.
func (s *poolSource) retrying() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retryRound > 0
}
func (s *poolSource) Undispatchable(_ runnerexec.Batch, err error) {
	s.mu.Lock()
	s.undispatchable = true
	s.mu.Unlock()
	s.halt(err)
}
func (s *poolSource) Accepted(_ runnerexec.Batch, result runnerexec.Result) { s.results <- result }
func (s *poolSource) Unresolved(_ runnerexec.Batch, err error)              { s.halt(err) }
func (s *poolSource) Connected() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connected != nil {
		select {
		case <-s.connected:
		default:
			close(s.connected)
		}
	}
}

func (s *poolSource) Terminating() {
	s.mu.Lock()
	if s.err != nil {
		s.mu.Unlock()
		return
	}
	s.terminating = true
	s.dispatchable = false
	s.pending = nil
	s.mu.Unlock()
	s.cancel()
}

// stop stops this source for a Scheduler or accounting error, and the job's
// other runners too unless this source's runner had already stopped it.
func (s *poolSource) stop(err error) {
	s.mu.Lock()
	first := s.err == nil && !s.runnerExited
	s.mu.Unlock()
	s.halt(err)
	if first && s.stopJob != nil {
		s.stopJob()
	}
}

// halt stops only this source, such as when its runner fails.
func (s *poolSource) halt(err error) {
	s.mu.Lock()
	s.err = errors.Join(s.err, err)
	s.pending = nil
	s.mu.Unlock()
	s.cancel()
}
func (s *poolSource) outcome() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failedAttempts != 0 || s.erroredAttempts != 0 {
		return errors.Join(s.err, fmt.Errorf("pool execution: passed attempts: %d; failed attempts: %d; errored attempts: %d", s.passedAttempts, s.failedAttempts, s.erroredAttempts))
	}
	return s.err
}

func (s *poolSource) recordSettled(results *poolResults) {
	tests, errored := results.settled()
	for _, test := range tests {
		s.reportedTests[test.test.Key()] = test
	}
	for _, attempt := range errored {
		s.erroredWork[attempt.ID] = attempt
	}
}

// poolSummary combines the results after all runners have stopped.
func poolSummary(sources []*poolSource) ([]poolReportedTest, []api.LeaseAttempt) {
	var failed []poolReportedTest
	var errored []api.LeaseAttempt
	for _, s := range sources {
		for _, test := range s.reportedTests {
			if test.test.Status == runner.TestStatusFailed {
				failed = append(failed, test)
			}
		}
		for _, attempt := range s.erroredWork {
			errored = append(errored, attempt)
		}
	}
	slices.SortFunc(failed, func(a, b poolReportedTest) int {
		if aExample, bExample := a.entry.Format == plan.TestCaseFormatExample, b.entry.Format == plan.TestCaseFormatExample; aExample != bExample {
			if aExample {
				return 1
			}
			return -1
		}
		if order := strings.Compare(attemptSelector(a.entry), attemptSelector(b.entry)); order != 0 {
			return order
		}
		return strings.Compare(a.test.Key(), b.test.Key())
	})
	slices.SortFunc(errored, func(a, b api.LeaseAttempt) int { return strings.Compare(a.ID, b.ID) })
	return failed, errored
}

func (s *poolSource) finishedLease() {
	if s.active != nil {
		s.active.Add(-1)
	}
}

// Wake all polling runners together without cancelling their clean shutdown.
func (s *poolSource) waitForPoll(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-s.exit:
		s.mu.Lock()
		s.reason = "plan_completed"
		s.mu.Unlock()
		return false
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *poolSource) work(ctx context.Context, client poolScheduler, pool api.Pool, retries int) {
	if pool.State == "consumed" {
		s.mu.Lock()
		s.reason = "pool_consumed"
		s.mu.Unlock()
		return
	}
	if s.connected != nil {
		select {
		case <-ctx.Done():
			return
		case <-s.connected:
		}
	}
	// Deferred first so it runs last, after any release below.
	defer s.releasing.Wait()
	var next *poolLease
	defer func() {
		if next != nil {
			s.releaseUnused(client, pool.ID, next, "worker stopped")
		}
	}()
	for ctx.Err() == nil {
		lease := next
		next = nil
		if lease != nil {
			s.mu.Lock()
			lost := !lease.owned || !time.Now().Before(lease.expires)
			s.mu.Unlock()
			if lost {
				lease.stop()
				s.finishedLease()
				s.leaseLog.Printf("Prefetched lease %s was lost before dispatch; requesting another", lease.ID)
				lease = nil
			} else {
				debug.Printf("Using prefetched lease %s (%d scheduler attempts, state=%s)", lease.ID, len(lease.Attempts), lease.state)
			}
		}
		if lease == nil {
			// Spread simultaneous workers' lease starts (and thus similarly sized
			// batches' finishes) without holding a completed lease for a random delay.
			// #nosec G404 -- lease jitter is not used for security.
			if !s.waitForPoll(ctx, time.Duration(rand.IntN(250))*time.Millisecond) {
				return
			}
			debug.Printf("Requesting lease")
			start := time.Now()
			response, err := client.AcquireLease(ctx, pool.ID)
			if err != nil {
				s.stop(err)
				return
			}
			s.lastAcquireDuration = time.Since(start)
			if response.Lease == nil {
				debug.Printf("Returned no lease (state=%s)", response.Pool.State)
				switch response.Pool.State {
				case "consumed":
					s.mu.Lock()
					s.reason = "pool_consumed"
					s.mu.Unlock()
					return
				case "planning", "populating", "consuming":
					// Keep one idle worker below a 10-empty-leases/minute job quota.
					// Other workers may share that job's quota; 429s use the server reset.
					if !s.waitForPoll(ctx, 7*time.Second) {
						return
					}
					continue
				default:
					s.stop(fmt.Errorf("pool cannot dispatch in state %q", response.Pool.State))
					return
				}
			}
			lease = s.track(client, pool.ID, *response.Lease, response.Pool.State)
			s.leaseLog.Printf("Acquired lease %s (%d tests)", lease.ID, len(lease.Attempts))
		}
		var err error
		next, err = s.executeLease(ctx, client, pool, lease, retries)
		s.finishedLease()
		if err != nil {
			s.stop(err)
			return
		}
	}
}

// track heartbeats a lease from acquisition until its stop function returns.
// Runner cancellation stops dispatch, not ownership: keep heartbeating until
// final accounting returns so a timed-out or exited runner still has time to
// complete dispatched work or release undispatched work before lease expiry.
// Heartbeat requests themselves are bounded by the current expiry.
func (s *poolSource) track(client poolScheduler, poolID string, lease api.Lease, state string) *poolLease {
	l := &poolLease{Lease: lease, state: state, owned: true, expires: lease.ExpiresAt}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.heartbeat(ctx, client, poolID, l) }()
	l.stop = func() { cancel(); <-done }
	return l
}

// releaseUnused returns an undispatched prefetched lease to the pool. Failure
// only delays its attempts until the lease expires, so it does not fail the job.
func (s *poolSource) releaseUnused(client poolScheduler, poolID string, lease *poolLease, why string) {
	defer s.finishedLease()
	lease.stop()
	s.mu.Lock()
	owned, expires := lease.owned && time.Now().Before(lease.expires), lease.expires
	s.mu.Unlock()
	if !owned {
		return
	}
	deadline := time.Now().Add(90 * time.Second)
	if expires.Before(deadline) {
		deadline = expires
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	err := client.ReleaseLease(ctx, poolID, lease.ID)
	if err != nil {
		s.leaseLog.Printf("Failed to release prefetched lease %s (%s): %v", lease.ID, why, err)
	} else {
		s.leaseLog.Printf("Released prefetched lease %s (%s)", lease.ID, why)
	}
}

const (
	// minLeaseRequestAllowance is the least time set aside for the next lease
	// request in leasePrefetch.schedule.
	minLeaseRequestAllowance = 2 * time.Second
	// prefetchHeadroomRatio is the share of predictedRuntime to prefetch early,
	// because about half of leases finish before their predicted runtime.
	prefetchHeadroomRatio = 0.2
	// prefetchMaxIdle bounds how long a prefetched lease can wait behind an
	// overrunning current lease, so idle workers can take its attempts and the
	// wait does not consume much of its maximum lifetime.
	prefetchMaxIdle = 30 * time.Second
	// maxPrefetchHeadroom keeps the expected wait (headroom plus lease request
	// allowance) below prefetchMaxIdle, so the idle limit only releases
	// prefetched leases when the current lease genuinely overruns.
	maxPrefetchHeadroom = prefetchMaxIdle / 2
)

// leaseEstimate sums the attempts' duration costs, p50 or p90 depending on the
// pool; zero means no duration estimate.
func leaseEstimate(attempts []api.LeaseAttempt) time.Duration {
	var total int64
	for _, a := range attempts {
		total += cmp.Or(a.Costs.DurationP90MS, a.Costs.DurationP50MS)
	}
	return time.Duration(total) * time.Millisecond
}

// leasePrefetch acquires at most one next lease while the current lease runs.
// Its methods run on the worker goroutine; only the acquisition is concurrent.
type leasePrefetch struct {
	due       *time.Timer
	requested bool
	acquiring chan prefetchResult
	next      *poolLease
	idle      *time.Timer
	// slot is set while this prefetch holds its job's prefetch slot.
	slot bool
}

type prefetchResult struct {
	lease   *poolLease
	state   string
	latency time.Duration
	err     error
}

func timerC(t *time.Timer) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}

// schedule starts the prefetch timer when round 0 of the current lease is
// dispatched. The timer fires timeUntilPrefetch after dispatch:
//
//	timeUntilPrefetch     = predictedRuntime - headroom - leaseRequestAllowance
//	predictedRuntime      = estimate × pace
//	headroom              = min(prefetchHeadroomRatio × predictedRuntime, maxPrefetchHeadroom)
//	leaseRequestAllowance = max(minLeaseRequestAllowance, 2 × last lease request duration)
//
// where:
//   - estimate sums the attempts' duration_p90_ms or duration_p50_ms, whichever
//     the pool costs leases by. A sum of p90s overestimates a typical lease,
//     and a sum of p50s tends to underestimate it.
//   - pace corrects that: the ratio of actual runtime to estimate on this
//     worker's earlier leases, or 1 before any are observed.
//   - headroom prefetches earlier to cover leases that finish faster than
//     predicted, capped so long leases do not hold the next lease for minutes.
//   - leaseRequestAllowance is the time set aside for the next lease request:
//     a padded estimate of how long it takes, so the next lease arrives just
//     before the current lease finishes.
//
// A timeUntilPrefetch of zero or less prefetches immediately. Without costs
// there is no timer. Either way, if the lease finishes first, executeLease
// prefetches alongside completing it.
func (p *leasePrefetch) schedule(s *poolSource, lease *poolLease, started time.Time) {
	if lease.Retry {
		// A retry lease prefetched behind this one could be released unrun if
		// this one overruns, so wait for its final result instead.
		return
	}
	estimate := leaseEstimate(lease.Attempts)
	if estimate <= 0 {
		return
	}
	pace := s.pace
	if pace == 0 {
		pace = 1
	}
	predictedRuntime := time.Duration(float64(estimate) * pace)
	headroom := min(time.Duration(prefetchHeadroomRatio*float64(predictedRuntime)), maxPrefetchHeadroom)
	leaseRequestAllowance := max(minLeaseRequestAllowance, 2*s.lastAcquireDuration)
	// started is the dispatch time; this runs slightly after it.
	timeUntilPrefetch := max(predictedRuntime-headroom-leaseRequestAllowance-time.Since(started), 0)
	p.due = time.NewTimer(timeUntilPrefetch)
	debug.Printf("Scheduled next lease prefetch in %s (estimate=%s; pace=%.2f; predicted runtime=%s; headroom=%s; lease request allowance=%s)",
		timeUntilPrefetch.Round(time.Millisecond), estimate, pace, predictedRuntime.Round(time.Millisecond), headroom.Round(time.Millisecond), leaseRequestAllowance.Round(time.Millisecond))
}

// startEarly prefetches before the current lease finishes, unless another of
// the job's runners already holds an early prefetched lease. The lease is then
// prefetched alongside completing the current one instead.
func (p *leasePrefetch) startEarly(ctx context.Context, s *poolSource, client poolScheduler, poolID string) {
	if s.prefetchSlot != nil {
		select {
		case s.prefetchSlot <- struct{}{}:
			p.slot = true
		default:
			p.due.Stop()
			p.due = nil
			debug.Printf("Skipped early prefetch: another runner holds this job's prefetched lease")
			return
		}
	}
	p.start(ctx, s, client, poolID)
}

// releaseSlot lets another of the job's runners prefetch early.
func (p *leasePrefetch) releaseSlot(s *poolSource) {
	if p.slot {
		<-s.prefetchSlot
		p.slot = false
	}
}

func (p *leasePrefetch) start(ctx context.Context, s *poolSource, client poolScheduler, poolID string) {
	if p.due != nil {
		p.due.Stop()
		p.due = nil
	}
	p.requested = true
	p.acquiring = make(chan prefetchResult, 1)
	go func(out chan<- prefetchResult) {
		debug.Printf("Prefetching next lease")
		start := time.Now()
		response, err := client.AcquireLease(ctx, poolID)
		r := prefetchResult{latency: time.Since(start), err: err, state: response.Pool.State}
		if err == nil && response.Lease != nil {
			r.lease = s.track(client, poolID, *response.Lease, response.Pool.State)
		}
		out <- r
	}(p.acquiring)
}

func (p *leasePrefetch) receive(s *poolSource, r prefetchResult) {
	p.acquiring = nil
	switch {
	case r.err != nil:
		// The ordinary request after accounting reports persistent failures.
		p.releaseSlot(s)
		debug.Printf("Lease prefetch failed: %v", r.err)
	case r.lease == nil:
		p.releaseSlot(s)
		s.lastAcquireDuration = r.latency
		debug.Printf("Lease prefetch returned no lease (state=%s)", r.state)
	default:
		s.lastAcquireDuration = r.latency
		p.next = r.lease
		p.idle = time.NewTimer(prefetchMaxIdle)
		s.leaseLog.Printf("Prefetched lease %s (%d tests)", r.lease.ID, len(r.lease.Attempts))
	}
}

// finish never abandons an in-flight acquisition, which could strand a lease
// until its TTL. It hands on the next lease only after a clean finish.
func (p *leasePrefetch) finish(s *poolSource, client poolScheduler, poolID string, clean bool) *poolLease {
	if p.due != nil {
		p.due.Stop()
	}
	if p.acquiring != nil {
		p.receive(s, <-p.acquiring)
	}
	if p.idle != nil {
		p.idle.Stop()
	}
	if p.next != nil && !clean {
		s.releaseUnused(client, poolID, p.next, "current lease stopped")
		p.next = nil
	}
	// The prefetched lease becomes the current one, so it no longer waits.
	p.releaseSlot(s)
	return p.next
}

func validateLease(lease api.Lease) error {
	if lease.ID == "" || !lease.ExpiresAt.After(time.Now()) || len(lease.Attempts) == 0 {
		return errors.New("invalid lease identity, expiry or attempts")
	}
	ids := map[string]bool{}
	selectors := map[string]bool{}
	for _, a := range lease.Attempts {
		c := a.Selector
		target := c.Path
		switch c.Format {
		case plan.TestCaseFormatFile:
		case plan.TestCaseFormatExample:
			if c.Identifier != "" {
				target = c.Identifier
			}
		case plan.TestCaseFormatSelector:
			target = c.Value
		default:
			return errors.New("unsupported selector format")
		}
		if a.ID == "" || ids[a.ID] || a.SelectorType != "test_plan_test_case_v1" || target == "" || selectors[target] {
			return errors.New("invalid or duplicate lease selector/attempt")
		}
		ids[a.ID] = true
		selectors[target] = true
	}
	return nil
}

// executeLease runs and accounts one lease. It may prefetch the next lease,
// which it returns, still heartbeating and undispatched, after a clean finish.
func (s *poolSource) executeLease(ctx context.Context, client poolScheduler, pool api.Pool, lease *poolLease, retries int) (next *poolLease, err error) {
	s.mu.Lock()
	s.current = lease
	s.dispatched = false
	s.undispatchable = false
	lease.ExpiresAt = lease.expires
	s.mu.Unlock()
	prefetch := &leasePrefetch{}
	// Deferred first so it runs after the current lease is accounted.
	defer func() { next = prefetch.finish(s, client, pool.ID, err == nil) }()
	defer lease.stop()
	results := newPoolResults(lease.Attempts, pool.MutedTests)
	defer func() {
		s.mu.Lock()
		owned := lease.owned && time.Now().Before(lease.expires)
		expires := lease.expires
		dispatched := s.dispatched
		terminating := s.terminating
		undispatchable := s.undispatchable
		s.dispatchable = false
		s.pending = nil
		lease.completing = owned && !terminating && (dispatched || undispatchable)
		s.mu.Unlock()
		if !owned {
			err = errors.Join(err, errors.New("lease ownership lost before accounting"))
			return
		}
		// Do not inherit runner cancellation: Scheduler still needs a final
		// accounting decision while we own the lease. Never account after expiry.
		accountingDeadline := time.Now().Add(90 * time.Second)
		if expires.Before(accountingDeadline) {
			accountingDeadline = expires
		}
		accounting, cancel := context.WithDeadline(context.Background(), accountingDeadline)
		defer cancel()
		if terminating || (!dispatched && !undispatchable) {
			err = errors.Join(err, client.ReleaseLease(accounting, pool.ID, lease.ID))
			why := "not run"
			if terminating {
				why = "runner stopping"
			}
			if err != nil {
				s.leaseLog.Printf("Failed to release lease %s (%s): %v", lease.ID, why, err)
			} else {
				s.leaseLog.Printf("Released lease %s (%s)", lease.ID, why)
			}
			return
		}
		final := results.final()
		if e := client.CompleteLease(accounting, pool.ID, lease.ID, final); e != nil {
			err = errors.Join(err, e)
			return
		}
		passed, failed, errored := 0, 0, 0
		for _, r := range final {
			switch r.Result {
			case "passed":
				passed++
			case "failed":
				failed++
			case "errored":
				errored++
			}
		}
		s.mu.Lock()
		s.passedAttempts += passed
		s.failedAttempts += failed
		s.erroredAttempts += errored
		s.recordSettled(results)
		s.mu.Unlock()
		s.leaseLog.Printf("Completed lease %s (passed: %d, failed: %d, errored: %d)", lease.ID, passed, failed, errored)
	}()
	if err = validateLease(lease.Lease); err != nil {
		for i := range results.broken {
			results.broken[i] = true
		}
		s.mu.Lock()
		s.undispatchable = true
		s.mu.Unlock()
		return nil, err
	}
	if lease.state != "consuming" && lease.state != "populating" {
		return nil, fmt.Errorf("pool cannot dispatch in state %q", lease.state)
	}
	tests := make([]plan.TestCase, len(lease.Attempts))
	owners := make([]int, len(tests))
	for i, a := range lease.Attempts {
		tests[i] = a.Selector
		owners[i] = i
	}
	var started time.Time
	// The lease's first batch starts its prefetch timer and timing. Running
	// files again after others failed to load doesn't restart them.
	var firstBatchID string
	for round := 0; len(tests) > 0; {
		s.mu.Lock()
		s.sequence++
		s.retryRound = round
		s.dispatchable = true
		s.pending = &runnerexec.Batch{ID: fmt.Sprintf("b_%d", s.sequence), Tests: tests}
		batchID := s.pending.ID
		s.mu.Unlock()
		if firstBatchID == "" {
			firstBatchID = batchID
		}
		if round > 0 {
			debug.Printf("Offered local retry batch %s from lease %s (round=%d; %d tests)", batchID, lease.ID, round, len(tests))
		} else {
			debug.Printf("Offered batch %s from lease %s (%d tests)", batchID, lease.ID, len(tests))
		}
		var result runnerexec.Result
	wait:
		for {
			select {
			case result = <-s.results:
				break wait
			case <-ctx.Done():
				for _, i := range owners {
					results.broken[i] = true
				}
				return nil, ctx.Err()
			case start := <-s.starts:
				if start.id == firstBatchID {
					started = start.at
					prefetch.schedule(s, lease, started)
				}
			case <-timerC(prefetch.due):
				prefetch.startEarly(ctx, s, client, pool.ID)
			case r := <-prefetch.acquiring:
				prefetch.receive(s, r)
			case <-timerC(prefetch.idle):
				if prefetch.next.Retry {
					// Released retry attempts can't be leased by this job again,
					// and no other worker can run them, so keep this one.
					prefetch.idle = nil
					break
				}
				// A release can retry for up to 90s; keep processing the current
				// lease's results meanwhile so it is accounted before it expires.
				idle := prefetch.next
				prefetch.idle, prefetch.next = nil, nil
				prefetch.releaseSlot(s)
				s.releasing.Go(func() {
					s.releaseUnused(client, pool.ID, idle, fmt.Sprintf("current lease still running after %s", prefetchMaxIdle))
				})
			}
		}
		rerun, rerunOwners := results.absorb(tests, owners, round > 0, result)
		if debug.Enabled {
			current := results.final()
			seen := make(map[int]bool, len(owners))
			passed, failed, errored := 0, 0, 0
			for _, i := range owners {
				if seen[i] {
					continue
				}
				seen[i] = true
				switch current[i].Result {
				case "passed":
					passed++
				case "failed":
					failed++
				case "errored":
					errored++
				}
			}
			debug.Printf("Received batch %s result (status=%s; provisional attempt results: passed=%d failed=%d errored=%d)", batchID, result.Status, passed, failed, errored)
		}
		if len(rerun) > 0 {
			// The runner ran no tests because other files failed to load. Run the
			// rest in the same round, so they keep their local retries.
			fmt.Printf("+++ Buildkite Test Engine Client: Test files failed to load, running the other %d tests again without them\n", len(rerun))
			tests, owners = rerun, rerunOwners
			continue
		}
		if round == 0 {
			if started.IsZero() {
				select {
				case start := <-s.starts:
					if start.id == firstBatchID {
						started = start.at
					}
				default:
				}
			}
			// pace = average of the previous pace and this lease's actual
			// runtime / duration estimate: recent leases weigh most, and one
			// unusual lease moves it only halfway.
			if estimate := leaseEstimate(lease.Attempts); estimate > 0 && !started.IsZero() && result.Status == "completed" {
				observed := float64(time.Since(started)) / float64(estimate)
				if s.pace == 0 {
					s.pace = observed
				} else {
					s.pace = (s.pace + observed) / 2
				}
			}
		}
		if round >= retries {
			break
		}
		tests, owners = results.retries()
		round++
	}
	// The final result is in. If the timer has not fired, or the pool has no
	// costs, prefetch now so the request runs alongside completing this lease.
	if !prefetch.requested && ctx.Err() == nil {
		debug.Printf("Lease %s finished before its prefetch; prefetching while completing it", lease.ID)
		prefetch.start(ctx, s, client, pool.ID)
	}
	return nil, nil
}

func (s *poolSource) heartbeat(ctx context.Context, client poolScheduler, poolID string, lease *poolLease) {
	for {
		s.mu.Lock()
		expires := lease.expires
		s.mu.Unlock()
		wait := time.Until(expires) / 3
		if wait > time.Minute {
			wait = time.Minute
		}
		if wait <= 0 {
			s.lose(lease, errors.New("lease expired"))
			return
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		request, cancel := context.WithDeadline(ctx, expires)
		next, err := client.HeartbeatLease(request, poolID, lease.ID)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			var leaseError *api.LeaseHTTPError
			// Only a Scheduler 4xx confirms ownership loss. After the client's
			// retry budget, keep the lease until its last known expiry.
			if !errors.As(err, &leaseError) || leaseError.Status >= 500 || leaseError.Status == 429 {
				s.leaseLog.Printf("Lease %s heartbeat failed; retaining ownership until %s: %v", lease.ID, expires.Format(time.RFC3339), err)
				continue
			}
			if leaseError.Status == 422 && leaseError.Code == api.LeaseErrorCodeMaximumLifetime {
				s.leaseLog.Printf("Lease %s reached its maximum lifetime; retaining ownership until %s", lease.ID, expires.Format(time.RFC3339))
				timer := time.NewTimer(time.Until(expires))
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				s.lose(lease, errors.New("lease expired"))
				return
			}
			s.lose(lease, fmt.Errorf("lease heartbeat: %w", err))
			return
		}
		if next.PoolConsumed {
			s.mu.Lock()
			lease.owned = false
			active := s.current == lease && !lease.completing
			s.mu.Unlock()
			// Let in-flight completion report its own result. Outside that
			// window, consumption cannot authorize further dispatch or accounting.
			if active {
				s.stop(errors.New("pool consumed before lease completion"))
			}
			debug.Printf("Stopped lease %s heartbeat: pool consumed", lease.ID)
			return
		}
		s.mu.Lock()
		lease.expires = next.ExpiresAt
		s.mu.Unlock()
		debug.Printf("Renewed lease %s (expires=%s)", lease.ID, next.ExpiresAt.Format(time.RFC3339))
	}
}

// lose records confirmed ownership loss. Losing the lease being executed stops
// the worker; an undispatched prefetched lease is only dropped.
func (s *poolSource) lose(lease *poolLease, err error) {
	s.mu.Lock()
	lease.owned = false
	active := s.current == lease
	s.mu.Unlock()
	if active {
		s.stop(err)
		return
	}
	s.leaseLog.Printf("Prefetched lease %s lost before dispatch: %v", lease.ID, err)
}
