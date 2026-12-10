# Buildkite Test Engine Client

CLI development, documentation, issues, and pull requests have moved to
**[buildkite/bktest](https://github.com/buildkite/bktest)** (`bktest`, with
`bktec` remaining a supported alias).

## Purpose of this repository

This repository is a release mirror maintained for backwards compatibility with
existing `bktec` consumers:

- **Go module path:** preserves `github.com/buildkite/test-engine-client/v3`
  (and earlier version tags) so existing `go install` and Go module references
  keep working.
- **Legacy `bktec` releases:** the `buildkite/bktest` release pipeline syncs
  CLI source here through a pull request, creates the matching tag, and
  publishes `bktec`-prefixed GitHub release assets.
- **History:** past commits, tags, issues, and pull requests remain browsable
  here.

Do not edit mirrored source files in this repository; changes are overwritten
on the next release sync. Open issues and pull requests in
[buildkite/bktest](https://github.com/buildkite/bktest), and see its
[README](https://github.com/buildkite/bktest#readme) for installation, usage,
and runner guides.
