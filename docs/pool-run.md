# `bktec pool run`

`bktec pool run` runs tests from a Test Scheduler pool. It runs a worker's
leases in one of two ways:

- **In one persistent runner**, when you pass the runner command after `--`.
  The runner starts once and runs each lease in the same process, so startup
  costs such as loading the app or collecting tests are paid once instead of for
  each lease. RSpec and pytest support this.
- **With a new test command for each lease**, when you don't pass a command
  after `--`. bktec runs the test command configured like `bktec run` for each
  lease and each local retry round. Jest, Playwright, pytest, and Vitest support this.

Both ways lease from a pool that `bktec pool plan` created, and share the same
authentication, local and pool retries, muting, lease prefetching and fallback
when Test Scheduler is unavailable.

> [!NOTE]
> `bktec pool run` replaces `bktec pool exec` and `bktec pool consume`, which
> still work but are deprecated. Replace `pool exec -- <runner>` with
> `pool run -- <runner>`, and `pool consume` with `pool run`.

## Create the pool with `bktec pool plan`

`pool run` requires the ID of a pool, given with `--pool-id` or
`BUILDKITE_TEST_ENGINE_POOL_ID`. Workers don't create pools, so create the pool
once with `bktec pool plan` in a step before the workers, then pass its ID to
them. Without a pool ID, `pool run` fails and asks you to run `pool plan` first.

`pool plan` discovers the tests, so run it with the same test runner options,
such as `--test-runner`, `--test-file-pattern`, `--files` or
`--location-prefix`. For example, a planning step uploads the workers with
`--pipeline-upload`:

```shell
bktec pool plan \
  --suite-slug my-suite \
  --test-runner rspec \
  --pipeline-upload pool-workers.yml
```

`pool-workers.yml` can use `BUILDKITE_TEST_ENGINE_POOL_ID` and
`BUILDKITE_TEST_ENGINE_POOL_FALLBACK`, which `pool plan` sets when it uploads
the template. Pass both to the workers, so they still run their tests if
`pool plan` [falls back](#fallback-when-test-scheduler-is-unavailable):

```yaml
steps:
  - label: "RSpec"
    parallelism: 10
    command: bktec pool run --suite-slug my-suite --test-runner rspec -- bundle exec buildkite-rspec
    env:
      BUILDKITE_TEST_ENGINE_POOL_ID: "$BUILDKITE_TEST_ENGINE_POOL_ID"
      BUILDKITE_TEST_ENGINE_POOL_FALLBACK: "$BUILDKITE_TEST_ENGINE_POOL_FALLBACK"
```

With `--json` instead, `pool plan` prints these variables as a JSON object,
such as `{"BUILDKITE_TEST_ENGINE_POOL_ID":"..."}`, for your own pipeline
generator.

By default, `pool plan` uses `BUILDKITE_STEP_ID` as the pool key, so running it
again in the same step, such as after a retry, reuses the same pool. Set
`--pool-key` when one step plans several pools.

### Use the dedicated Test Scheduler endpoint

To opt in, set `BUILDKITE_TEST_SCHEDULER_BASE_URL=https://test-scheduler.api.buildkite.com`
for both `pool plan` and the worker steps, or pass
`--scheduler-base-url https://test-scheduler.api.buildkite.com` to each command.
If your network restricts outbound HTTPS, allow this hostname in addition to
the existing Test Engine hosts. Analytics and uploads use their existing URLs,
and the OIDC audience remains the existing suite URL.

To roll back, remove the setting from both steps. With no override, Scheduler
requests use the Buildkite API base URL as before.

## Run tests in one persistent runner

A persistent runner comes from your test runner's Buildkite test collector.
Each runner's guide describes its persistent runner and how to configure it:

- [RSpec](./rspec.md#run-tests-in-one-rspec-process-with-bktec-pool-run) runs
  with the [`buildkite-rspec`](https://github.com/buildkite/bktest/tree/main/test-collector-ruby)
  persistent runner from Test Collector Ruby.
- [pytest](./pytest.md#run-tests-in-one-pytest-process-with-bktec-pool-run)
  runs with the [`buildkite-pytest`](https://github.com/buildkite/bktest/tree/main/test-collector-python)
  persistent runner from `buildkite-test-collector`.

Pass the persistent runner command after `--`. For example, an RSpec worker:

```shell
bktec pool run \
  --pool-id "$BUILDKITE_TEST_ENGINE_POOL_ID" \
  --suite-slug my-suite \
  --test-runner rspec \
  -- bundle exec buildkite-rspec
```

Everything after `--` is passed directly to the persistent runner, not
interpreted as a shell command. `BUILDKITE_TEST_ENGINE_TEST_CMD` and
`BUILDKITE_TEST_ENGINE_RETRY_CMD` don't apply to how tests run.

Test result uploads are the runner's responsibility. Configure them through the
runner's test collector, described in its guide; bktec does not perform the
normal bktec result upload.

## Run a new test command for each lease

Configure your test runner like you would for `bktec run`, then run
`pool run` without a command after `--`:

```shell
export BUILDKITE_TEST_ENGINE_TEST_RUNNER=jest
export BUILDKITE_TEST_ENGINE_RESULT_PATH=tmp/jest-result.json

bktec pool run --suite-slug my-suite --local-retry-count 1
```

For each lease, bktec runs the test command with the lease's tests in place of
`{{testExamples}}`. Set `BUILDKITE_TEST_ENGINE_TEST_CMD` (`--test-command`) to
customize it. The command must write the runner's report to the result path,
because bktec reads that report to account for the lease. bktec removes any
earlier report before each command, so a command that doesn't write a new one
errors the lease instead of reusing an old report.

With `--local-retry-count`, bktec reruns a lease's failed tests with the retry
command. Set `BUILDKITE_TEST_ENGINE_RETRY_CMD` (`--retry-command`) to customize
it.

Each runner's default commands, requirements and limitations are described in
its guide:

- [Jest](./jest.md#run-tests-from-a-test-scheduler-pool)
- [Playwright](./playwright.md#run-tests-from-a-test-scheduler-pool)
- [pytest](./pytest.md#run-tests-from-a-test-scheduler-pool)
- [Vitest](./vitest.md#run-tests-from-a-test-scheduler-pool)

Test results are uploaded as they are with `bktec run`. A
[Buildkite test collector](https://buildkite.com/docs/test-engine/test-collection)
in your test runner's configuration uploads them from each command,
using the `BUILDKITE_ANALYTICS_TOKEN` that bktec provides. With
`--upload-results`, bktec uploads each command's report instead.

A lease's tests are reported as passed or failed from the runner's report. All
of a lease's tests are reported as errored when the command doesn't write a
usable report, or when it fails in a way the report can't attribute to
individual tests. See your runner's guide for the cases that error a lease.

When `bktec` receives SIGINT or SIGTERM, it interrupts the running command with
SIGINT, like Ctrl+C in a terminal, so the test runner can clean up, for example
Playwright stopping its `webServer`. This includes any processes it started,
such as Jest or Playwright under `npx`. bktec then releases its lease. If they
don't exit within 90 seconds, bktec kills them.

`BUILDKITE_TEST_ENGINE_RETRY_COUNT` and the muted-test retry options of
`bktec run` don't apply; muted failures are not retried.

## Size workers with `bktec pool plan`

Pass `--max-parallelism` (env: `BUILDKITE_TEST_ENGINE_MAX_PARALLELISM`), and
optionally `--target-time` (env: `BUILDKITE_TEST_ENGINE_TARGET_TIME`), to have
`bktec pool plan` request recommended parallelism. `--target-time` requires
`--max-parallelism`.

```shell
bktec pool plan \
  --suite-slug my-suite \
  --test-runner rspec \
  --target-time 2m \
  --max-parallelism 120 \
  --pipeline-upload pool-workers.yml
```

With these options, `pool plan` waits for Test Scheduler to finish planning,
for up to 130 seconds. It then exports `BUILDKITE_TEST_ENGINE_PARALLELISM` alongside
`BUILDKITE_TEST_ENGINE_POOL_ID`, either in `--json` output or in the
environment of `--pipeline-upload`. A completed empty plan exports `0`.

If Test Scheduler is unavailable, planning fails, or planning doesn't finish in
time, `pool plan` falls back like
`bktec plan`; see [Fallback when Test Scheduler is unavailable](#fallback-when-test-scheduler-is-unavailable).
If a ready pool does not
include recommended parallelism, `pool plan` prints a warning and exports the
`--max-parallelism` value instead, like the local fallback used by `bktec plan`.
Workers lease from the shared pool as they start, so the fallback can spread
tests across up to `--max-parallelism` jobs and use more agents than
recommended parallelism would. Workers that start after the pool is consumed
exit without running tests.

Without `--max-parallelism`, `pool plan` returns as soon as the pool is created
and exports only `BUILDKITE_TEST_ENGINE_POOL_ID`. Workers then wait for planning
to finish before they lease.

## Options

`pool plan` takes these options, which apply when it creates the pool:

| Option | Default | Description |
| --- | --- | --- |
| `--pool-key` | `BUILDKITE_STEP_ID` | Identify the pool within this build. |
| `--pool-lease-cost` | unset | Requested cost budget for each lease as `<dimension>=<budget>`; unset uses the Scheduler default. |
| `--pool-lease-max-attempts` | `0` | Requested maximum attempts per lease; `0` uses the Scheduler default. |
| `--pool-retry-count` | `0` | Retry failed or errored entries through the Scheduler, rerunning the whole entry. |
| `--runner-count` | `1` | pytest only: size jobs with `--max-parallelism` for this many runners per `pool run` job; see [Use several CPUs in one job](./pytest.md#use-several-cpus-in-one-job). Also `BUILDKITE_TEST_ENGINE_RUNNER_COUNT`. |

`pool run` takes these options:

| Option | Default | Description |
| --- | --- | --- |
| `--pool-id` | required | The ID of the pool created by `bktec pool plan`. |
| `--pool-lease-ttl-seconds` | `180` | Seconds a lease stays active without a successful heartbeat (1–600). See [Choose a lease lifetime](#choose-a-lease-lifetime). |
| `--pool-fallback` | `false` | Run this job's share of a local split instead of leasing. `pool plan` sets `BUILDKITE_TEST_ENGINE_POOL_FALLBACK=true` when it falls back. |
| `--local-retry-count` | `0` | Retry failed, unmuted tests locally before reporting the Scheduler attempt. |
| `--runner-count` | `1` | pytest persistent runner only: start this many runners in the job, each leasing its own tests; see [Use several CPUs in one job](./pytest.md#use-several-cpus-in-one-job). Also `BUILDKITE_TEST_ENGINE_RUNNER_COUNT`. |
| `--runner-startup-timeout` | `1m` | Persistent runner only: wait for the runner to become ready. |
| `--runner-batch-timeout` | `10m` | Persistent runner only: allow a batch to run and submit its report. |
| `--runner-max-result-mib` | `128` | Persistent runner only: the largest batch report the runner may submit, in MiB. A larger report errors the run with its batch ID and size. bktest holds about three to four times the report's size in memory while reading it. Also `BUILDKITE_TEST_ENGINE_RUNNER_MAX_RESULT_MIB`. |
| `--runner-shutdown-timeout` | `1m30s` | Persistent runner only: allow the runner to exit and flush the test collector. |

Without a persistent runner, `pool run` also accepts the test runner and upload
options of `bktec run`, such as `--test-command`, `--retry-command`,
`--result-path`, `--upload-results` and `--tag`.

`--pool-lease-cost` (env: `BUILDKITE_TEST_ENGINE_POOL_LEASE_COST`) sets the
pool's cost dimension and how much of it each lease may hold. Test Scheduler
supports `duration_p50_ms` and `duration_p90_ms`, the sum of the leased tests'
median or p90 durations in milliseconds:

```shell
bktec pool plan --pool-lease-cost duration_p90_ms=120000 --suite-slug my-suite --test-runner rspec --json
```

The deprecated `--pool-lease-duration-ms <ms>` (env:
`BUILDKITE_TEST_ENGINE_POOL_LEASE_DURATION_MS`) is the same as
`--pool-lease-cost duration_p50_ms=<ms>`.

## Choose a lease lifetime

By default, a lease expires three minutes after a worker acquires it or last
renews it. `bktest` sends heartbeats while tests run, so a slow test can run
longer than three minutes. The TTL doesn't change the batch timeout or how
much work fits in a lease.

A shorter TTL lets another worker pick up tests sooner if an agent disappears.
If a network outage or a paused worker prevents renewal, the scheduler can
reject late results and another worker may run the same tests again.

For workers that experience long interruptions, restore the previous ten-minute
TTL by setting this on the **worker step**, not the planning step:

```yaml
env:
  BUILDKITE_TEST_ENGINE_POOL_LEASE_TTL_SECONDS: "600"
```

Alternatively, add `--pool-lease-ttl-seconds 600` to `bktest pool run` before
any `--` separator. The flag overrides the environment variable. Both accept
whole seconds from 1 to 600. Values below 180 cause more frequent heartbeats.

## Authentication

OIDC authentication through `buildkite-agent` is enabled by default. To provide
a token instead, set `BUILDKITE_TEST_ENGINE_API_ACCESS_TOKEN` or use
`--access-token`. The token must include the job identity claims required by
Test Scheduler. With `--no-oidc`, it must remain valid for the entire command.

## Retries and results

Set `--pool-retry-count N` (env: `BUILDKITE_TEST_ENGINE_POOL_RETRY_COUNT`)
on `pool plan` to allow up to N additional Scheduler attempts per entry. It
defaults to `0` (no pool retries):

```shell
bktec pool plan --suite-slug my-suite --test-runner rspec --pool-retry-count 1 --json
```

Each pool retry reruns the whole entry (usually a file), including tests that
already passed. Attempts run one at a time per entry and stop after the first
passing attempt. Failures and errors share the same attempt budget. Any worker
can lease a retry, including the worker that ran the previous attempt; a
different worker is not guaranteed.

The retry count is fixed when the pool is created and is part of its planning
fingerprint. Use the same value when repeating planning for the same build and
pool key. It does not apply to local fallback execution. `--pool-lease-max-attempts` controls lease size, not retries.

`--local-retry-count` retries failed tests in the same worker. These retries
do not create additional Scheduler attempts. Muted failures are not retried.
Local retries reset for each Scheduler attempt: with `--pool-retry-count 2`
and `--local-retry-count 2`, an always-failing test can run up to nine times.

After running tests, `pool run` checks whether this job contributed a
failed or errored attempt to a terminal test failure. Original Buildkite jobs
(`BUILDKITE_RETRY_COUNT=0`) skip this check when no failed or errored attempts
remain after local retries. Retried Buildkite jobs still check for terminal
failures in retry ancestors, even when their current attempts all pass.
Unrelated pool failures and attempts that another worker successfully retried
do not fail the job. When a check is needed, a successful result is final only
once the pool is consumed. This requires the server's job failure API and
`BUILDKITE_JOB_ID` (or `--job-id`).

Retrying a Buildkite job while its pool is still running joins normal leasing.
Once the pool is consumed, a retried job reruns the failed tests that the jobs
it retries contributed to, as new attempts on the same pool. A passing rerun
turns the failed entry into a passed one, so the pool's result turns green.
The retried job then waits until the pool is consumed again, because another
job's retry may still recover an entry, and checks its own failure
participation: it exits with status 1 while it or a job it retries still
contributes to a failed entry. A retried job with nothing to rerun doesn't
start a runner. Rerunning failures requires Test Scheduler job retry support
on the server, and is available until 30 minutes before the pool expires or
the end of its retry window, whichever is earlier.

When the server or pool doesn't support job retries, or the retry window has
closed, a retried job doesn't rerun tests after the pool is consumed. It checks
its own failure participation instead, not the pool's attempt totals. Rebuild
to rerun failed tests in that case.

In-job retries with `--local-retry-count` and Scheduler retries with
`--pool-retry-count` are unchanged.

If the job ID is missing or the job API returns 404, bktec keeps its previous
behavior: workers fail on their own failed or errored attempts, and retried
jobs that find a consumed pool fail if any pool attempt failed or errored.
Other job API errors fail the command.

Each Scheduler attempt is reported as passed, failed, or errored. A failed test
outcome exits with status 1. Runner process failures retain the runner's exit status
when available. Protocol, reporting, or accounting errors exit with status 16.
When `bktec` receives SIGINT or SIGTERM, it releases its active lease so another
worker can acquire those attempts without waiting for the lease to expire.

## Fallback when Test Scheduler is unavailable

Like `bktec run` and `bktec plan`, the pool commands fall back to a local split
when Test Scheduler can't plan the pool. This applies when its requests keep
failing with network errors, `429` or `5xx` responses until retries run out,
when the pool's planning fails, or when the pool isn't ready to lease within
130 seconds of creating or fetching it. Test Scheduler can take up to 15
minutes to give up on planning, so bktec doesn't wait that long. Rejected
requests (`4xx`) still fail the command.

- `pool plan` warns and exports an empty `BUILDKITE_TEST_ENGINE_POOL_ID`,
  `BUILDKITE_TEST_ENGINE_POOL_FALLBACK=true`, and
  `BUILDKITE_TEST_ENGINE_PARALLELISM` set to `--max-parallelism`, or to
  `BUILDKITE_PARALLEL_JOB_COUNT` (default 1) when that is unset.
- `pool run` warns and runs its share of the locally discovered tests, split
  round-robin by `BUILDKITE_PARALLEL_JOB` across `BUILDKITE_PARALLEL_JOB_COUNT`
  jobs. It does this when `BUILDKITE_TEST_ENGINE_POOL_FALLBACK` is `true`,
  without contacting Test Scheduler, or when it can't fetch its pool. Tests still run the same way and `--local-retry-count` still applies,
  but test selection and muting are not applied.

The fallback only happens before a worker starts leasing. If Test Scheduler
becomes unavailable once leasing has started, other workers may already have
run some tests, so the job fails instead. Because each worker decides on its
own, a worker that falls back can run tests that workers using the pool also
run, but no tests are skipped.

## Lease prefetching

While a lease runs, `bktec` requests the next lease shortly before the current
lease is expected to finish, so the runner can start it as soon as the current
lease is reported. The expected finish comes from the attempts' p50 or p90
duration costs, whichever the pool uses, adjusted by how quickly this worker
finished earlier leases. Both leases are heartbeated independently. If the
current lease is still running 30 seconds after the next lease arrives, or
`bktec` stops early, the unused lease is released so other workers can take it.
If the current lease finishes first, or the pool has no duration costs, `bktec`
requests the next lease while it reports the current one.

## Troubleshooting

The job log shows each lease as it is acquired, completed or released. Use
`bktec --debug pool run ...` to also show pool state, lease renewals and
prefetch timing, batches, and local retry rounds.

If the persistent runner does not start, check that:

- the suite and pool belong to the current Buildkite organization and build;
- OIDC is available, or a valid Scheduler OIDC token was supplied;
- the existing pool was created through Test Scheduler planning;
- the persistent runner is installed and the command after `--` starts it
  directly.
