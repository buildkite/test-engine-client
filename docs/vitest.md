# Using bktec with Vitest
To integrate bktec with Vitest, set the `BUILDKITE_TEST_ENGINE_TEST_RUNNER` environment variable to `vitest`. Then, specify the `BUILDKITE_TEST_ENGINE_RESULT_PATH` to define where the JSON result should be stored. bktec will instruct Vitest to output the JSON result to this path, which is necessary for bktec to read the test results for retries and verification purposes.

```sh
export BUILDKITE_TEST_ENGINE_TEST_RUNNER=vitest
export BUILDKITE_TEST_ENGINE_RESULT_PATH=tmp/vitest-result.json
```

> [!NOTE]
> Vitest's JSON reporter is Jest-compatible, so bktec reuses the same result parsing as the Jest runner.

## Configure test command
By default, bktec runs Vitest with the following command:

```sh
npx vitest run {{testExamples}} --reporter=default --reporter=json --outputFile {{resultPath}}
```

In this command, `{{testExamples}}` is replaced by bktec with the list of test files to run, and `{{resultPath}}` is replaced with the value set in `BUILDKITE_TEST_ENGINE_RESULT_PATH`. You can customize this command using the `BUILDKITE_TEST_ENGINE_TEST_CMD` environment variable.

To customize the test command, set the following environment variable:
```sh
export BUILDKITE_TEST_ENGINE_TEST_CMD="yarn vitest run {{testExamples}} --reporter=default --reporter=json --outputFile {{resultPath}}"
```

> [!IMPORTANT]
> Make sure to append `--reporter=default --reporter=json --outputFile {{resultPath}}` in your custom test command, as bktec requires the JSON reporter to read the test results for retries and verification purposes. Also ensure you use `vitest run` (not watch mode) so the process exits after the run completes.

## Filter test files
By default, bktec runs test files that match the `**/{__tests__/**/*,*.spec,*.test}.{ts,js,tsx,jsx}` pattern. You can customize this pattern using the `BUILDKITE_TEST_ENGINE_TEST_FILE_PATTERN` environment variable. For instance, to configure bktec to only run Vitest test files inside the `src/components` directory, use:

```sh
export BUILDKITE_TEST_ENGINE_TEST_FILE_PATTERN=src/components/**/*.test.{ts,tsx}
```

Additionally, you can exclude specific files or directories that match a certain pattern using the `BUILDKITE_TEST_ENGINE_TEST_FILE_EXCLUDE_PATTERN` environment variable. For example, to exclude test files inside the `src/utilities` directory, use:

```sh
export BUILDKITE_TEST_ENGINE_TEST_FILE_EXCLUDE_PATTERN=src/utilities
```

> [!TIP]
> This option accepts the pattern syntax supported by the [zzglob](https://github.com/DrJosh9000/zzglob?tab=readme-ov-file#pattern-syntax) library.

## Location prefix
If you have configured the [Buildkite test collector](https://buildkite.com/docs/test-engine/test-collection) with a location prefix, you should set the same prefix for bktec so that test file paths match those reported by the collector. You can set this using the `--location-prefix` flag or the `BUILDKITE_TEST_ENGINE_LOCATION_PREFIX` environment variable.

```sh
export BUILDKITE_TEST_ENGINE_LOCATION_PREFIX=my/prefix/
```

## Selector-based test splitting

Vitest uses [selector-based test splitting](../README.md#selector-based-test-splitting) by default. Each test file path discovered with Vitest's default `**/{__tests__/**/*,*.spec,*.test}.{ts,js,tsx,jsx}` pattern becomes a selector. You can customize which files are discovered with `BUILDKITE_TEST_ENGINE_TEST_FILE_PATTERN` and `BUILDKITE_TEST_ENGINE_TEST_FILE_EXCLUDE_PATTERN`; the `{{testExamples}}` command placeholder works as before.

> [!NOTE]
> If you upload results with the [JavaScript test collector](https://buildkite.com/docs/test-engine/test-collection/javascript-collectors), we recommend updating to `buildkite-test-collector` v1.10.0 or later so selectors are attributed directly. Older versions can still upload results, and Test Engine [attempts to match selectors using the file path](../README.md#how-selectors-are-matched). If no history matches, Test Engine uses default duration estimates and bktec prints a warning. Updating matters most if you use a [location prefix](#location-prefix), since the fallback only handles the prefix on a best-effort basis.

## Split slow files by individual test example

By default, bktec splits your test suite by file. To split slow files into individual tests across workers, enable:

```sh
export BUILDKITE_TEST_ENGINE_SPLIT_BY_EXAMPLE=true
```

This requires Vitest 3 or later. bktec lists the tests in each slow file with `vitest list`, built from your test command, and runs each test by its location, such as `src/cart.test.ts:42`.

To list the tests, bktec runs Vitest twice while planning: `vitest list`, then a `vitest run` that matches no test names. Both import the slow files and run your config and `globalSetup`, but no tests or hooks.

Some tests and files cannot be split further:

- Tests that share a line, such as the rows of a `test.each` or tests created in a loop, always run together, and Test Engine estimates their duration from the first of them.
- A test on the same line as its `describe` runs the whole `describe`.
- These files run whole:
  - files with a test outside any `describe` block, or inside a `describe` with a blank title
  - files with only skipped tests
  - files where a skipped test shares a line with another test, such as `it.skipIf` in a loop, because running that line would run the skipped test too
  - files with tests registered by an imported module
  - files whose path is part of another test file's path, such as `a.test.ts` and `pkg/a.test.ts`, because Vitest matches file filters by substring. bktec checks this conservatively, so some files that could be split run whole.
- If bktec can't list the tests, for example because a file fails to collect or the test command doesn't run `vitest`, it prints a warning and runs the slow files whole.

Skipped and todo tests (`it.skip`, `it.todo`, `describe.skip`) in a split file aren't reported, because no worker runs that file whole.

Split by example only removes the tests a worker didn't run from the results that bktec uploads. If you also upload results with the [JavaScript test collector](https://buildkite.com/docs/test-engine/test-collection/javascript-collectors), each worker reports the tests it didn't run as skipped, so upload results with bktec (`BUILDKITE_TEST_ENGINE_UPLOAD_RESULTS=true`) instead.

A custom test command must run `vitest` (for example `npx vitest run` or `yarn vitest run`) and keep the JSON reporter options, so bktec can list the tests and read their results.

## Automatically retry failed tests
You can configure bktec to automatically retry failed tests using the `BUILDKITE_TEST_ENGINE_RETRY_COUNT` environment variable. When this variable is set to a number greater than `0`, bktec will retry each failed test up to the specified number of times, using the following command:

```sh
npx vitest run --testNamePattern '{{testNamePattern}}' --reporter=default --reporter=json --outputFile {{resultPath}}
```

In this command:
- `{{testNamePattern}}` is replaced by bktec with the pattern matching the failed test names
- `{{resultPath}}` is replaced with the value set in `BUILDKITE_TEST_ENGINE_RESULT_PATH`

You can customize this command using the `BUILDKITE_TEST_ENGINE_RETRY_CMD` environment variable.

```sh
export BUILDKITE_TEST_ENGINE_RETRY_CMD="yarn vitest run --testNamePattern '{{testNamePattern}}' --reporter=default --reporter=json --outputFile {{resultPath}}"
export BUILDKITE_TEST_ENGINE_RETRY_COUNT=2
```

> [!IMPORTANT]
> Make sure to append `--testNamePattern '{{testNamePattern}}' --reporter=default --reporter=json --outputFile {{resultPath}}` in your custom retry command.
