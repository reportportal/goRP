![Build Status](https://github.com/reportportal/goRP/workflows/Build/badge.svg)
[![Go Report Card](https://goreportcard.com/badge/github.com/reportportal/goRP)](https://goreportcard.com/report/github.com/reportportal/goRP)
[![License MIT](https://img.shields.io/badge/license-MIT-blue.svg)](https://raw.githubusercontent.com/reportportal/goRP/master/LICENSE)
[![Release](https://img.shields.io/github/release/reportportal/goRP.svg)](https://github.com/reportportal/goRP/releases/latest)
[![GitHub Releases Stats of goRP](https://img.shields.io/github/downloads/reportportal/goRP/total.svg?logo=github)](https://somsubhra.github.io/github-release-stats/?username=reportportal&repository=gorP)

# goRP

**goRP** is a Go client library, CLI tool, and test reporter for [ReportPortal](https://reportportal.io).

- **CLI (`gorp`)** — manage launches, report `go test` results, and enforce quality gates from the terminal or CI.
- **Go library (`pkg/gorp`)** — integrate ReportPortal reporting directly into your Go applications.

## Quick start

```sh
gorp init                                              # host, API key, project -> ~/.gorp
go test -json ./... | gorp report test2json \
  --print-launch-uuid --quality-gate-check             # report the run, then enforce the quality gate
```

Exit code `10` means the quality gate failed; see [Exit Codes](#exit-codes).

---

## Table of Contents

1. [Installation](#installation)
2. [Configuration](#configuration)
3. [CLI Reference](#cli-reference)
   - [Global flags](#global-flags)
   - [init](#init)
   - [launch list](#launch-list)
   - [launch merge](#launch-merge)
   - [report test2json](#report-test2json)
   - [report append](#report-append)
   - [report start-launch](#report-start-launch)
   - [report start-test](#report-start-test)
   - [report log](#report-log)
   - [report finish-test](#report-finish-test)
   - [report finish-launch](#report-finish-launch)
   - [quality-gate check](#quality-gate-check)
4. [CI/CD Integration](#cicd-integration)
5. [Go Library](#go-library)
6. [Environment Variables](#environment-variables)
7. [Exit Codes](#exit-codes)
8. [Compatibility](#compatibility)
9. [Development](#development)

---

## Installation

### go install

```sh
go install github.com/reportportal/goRP/v5@latest
```

> `go install` names the binary after the module (`goRP`), while this README and the release archives use `gorp`.
> On a case-sensitive filesystem (Linux) either call `goRP` or add a link:
> `ln -s "$(go env GOPATH)/bin/goRP" "$(go env GOPATH)/bin/gorp"`.

### Pre-built binary — latest release (installs as `gorp`)

```sh
curl -s https://api.github.com/repos/reportportal/goRP/releases/latest \
  | jq -r '.assets[] | select(.name | contains("tar.gz")) | .browser_download_url' \
  | grep "$(uname)_$(arch)" \
  | xargs curl -sL | tar zx -C .
```

---

## Configuration

goRP reads connection settings from three sources, in order of increasing precedence:

1. **Config file** — `~/.gorp` (JSON), or the file given with `--config` / `GORP_CONFIG`
2. **Environment variables**
3. **CLI flags**

### Interactive setup

Run `gorp init` for a guided setup that writes `~/.gorp`:

```sh
gorp init
```

You will be prompted for the ReportPortal host, your API key (input is hidden), and the default project.
The file is written with mode `0600`.

### Config file format

`~/.gorp` is a JSON file with the following fields:

```json
{
  "host":    "https://reportportal.example.com",
  "project": "my_project",
  "api_key": "your_api_key_here"
}
```

### Multiple environments

`--config` / `GORP_CONFIG` selects a different file *instead of* `~/.gorp` (it must exist; there is no fallback):

```sh
GORP_CONFIG=./staging.gorp gorp launch list
gorp --config ./staging.gorp launch list
```

### Organizations

ReportPortal 26.x introduced organizations, but you do **not** need to configure one. Reporting, launch listing,
merging and quality-gate calls are addressed by project name only, so `host`, `project` and `api_key` are all that is needed.

### CLI flags (ad-hoc / override)

Any value in the config file can be overridden at runtime:

```sh
gorp --host https://rp.example.com \
     --api-key <token> \
     --project my_project \
     launch list
```

---

## CLI Reference

### Global flags

These flags apply to every command.

| Flag | Short | Env var | Description |
|------|-------|---------|-------------|
| `--config` | | `GORP_CONFIG` | Configuration file to use instead of `~/.gorp`. It must exist; there is no fallback to `~/.gorp` |
| `--api-key` | `-u` | `GORP_API_KEY` | ReportPortal API key (user token) |
| `--project` | `-p` | `GORP_PROJECT` | ReportPortal project name |
| `--host` | | `GORP_HOST` | ReportPortal server URL |
| `--log-level` | | | Log verbosity: `debug`, `info`, `warn`, `error` (default: `info`) |

---

### init

Interactively create or replace `~/.gorp` (or the file given with `--config`).

```sh
gorp init
```

If a config file already exists you will be asked whether to overwrite it.

---

### launch list

List launches in a project.

```sh
# All launches in the configured project
gorp launch list

# Filter by a saved filter name
gorp launch list --filter-name "nightly"

# Filter by raw RP filter expression
gorp launch list --filter "filter.eq.name=smoke&filter.eq.status=FAILED"
```

| Flag | Short | Env var | Description |
|------|-------|---------|-------------|
| `--filter-name` | `--fn` | `FILTER_NAME` | Saved filter name |
| `--filter` | `-f` | `FILTER` | Raw RP filter query string. Repeatable; parts are joined with `&` |

---

### launch merge

Merge several launches into one.

```sh
# Merge by explicit IDs
gorp launch merge --ids 101 --ids 102 --name "Weekly run"

# Merge all launches matching a saved filter
gorp launch merge --filter-name "nightly" --name "Merged nightly" --type DEEP

# Merge all launches matching a raw filter
gorp launch merge --filter "filter.eq.name=smoke" --name "Merged smoke"
```

| Flag | Short | Env var | Description |
|------|-------|---------|-------------|
| `--ids` | | `MERGE_LAUNCH_IDS` | Launch IDs to merge (repeatable) |
| `--filter` | `-f` | `MERGE_LAUNCH_FILTER` | Raw RP filter to select launches |
| `--filter-name` | `--fn` | `FILTER_NAME` | Saved filter name to select launches |
| `--name` | `-n` | `MERGE_LAUNCH_NAME` | **Required.** Name of the resulting launch |
| `--type` | `-t` | `MERGE_TYPE` | Merge strategy: `DEEP` (default) or `BASIC` |

Exactly one of `--ids`, `--filter` or `--filter-name` must be given. The ID of the merged launch is printed to stdout.

---

### report test2json

Report `go test -json` output to ReportPortal. Accepts input from a file (`--file`) or stdin (piped).

```sh
# Pipe directly from go test
go test -json ./... | gorp report test2json

# Read from a saved file
go test -json ./... > results.jsonl
gorp report test2json --file results.jsonl

# Set a custom launch name and attributes
go test -json ./... | gorp report test2json \
  --launchName "PR #42" \
  --attr "branch:main" \
  --attr "ci"

# Print the launch UUID after reporting (useful for chaining with quality-gate check)
go test -json ./... | gorp report test2json --print-launch-uuid

# Report and immediately check the quality gate in one step
go test -json ./... | gorp report test2json --quality-gate-check
```

Reporting is synchronous: a pipe buffers only about 64 KiB, so with a slow or unreachable server the tests wait for
the reporter; to fully decouple them, write the stream to a file and report it afterwards:
`go test -json ./... > out.json; gorp report test2json -f out.json`.

| Flag | Short | Env var | Default | Description |
|------|-------|---------|---------|-------------|
| `--file` | `-f` | `FILE` | stdin | Input file (test2json format). Reads stdin if omitted. |
| `--launchName` | `--ln` | `LAUNCH_NAME` | `gorp launch` | Launch name in ReportPortal |
| `--attr` | `-a` | | | Launch attribute, format `key:value` or `value`. Repeatable. |
| `--description` | | `LAUNCH_DESCRIPTION` | | Launch description |
| `--mode` | | `LAUNCH_MODE` | `DEFAULT` | Launch mode: `DEFAULT` or `DEBUG` (case-insensitive). Any other value is rejected before anything is sent. |
| `--launch-status` | | `LAUNCH_STATUS` | | Finish the launch with this status instead of the one ReportPortal computes: `PASSED`, `FAILED`, `STOPPED`, `SKIPPED`, `INTERRUPTED`, `CANCELLED`, `INFO` or `WARN` (case-insensitive). Any other value is rejected before anything is sent. Suites still get no status; an interrupted run is finished `INTERRUPTED` anyway |
| `--rerun` | | `LAUNCH_RERUN` | `false` | Report into the latest launch with the same name instead of creating a new one |
| `--rerun-of` | | `LAUNCH_RERUN_OF` | | UUID of the launch to rerun. Implies `--rerun`. |
| `--reportEmptyPkg` | `--ep` | `REPORT_EMPTY_PKG` | `false` | Report packages with no test files |
| `--skipped-issue` | | `SKIPPED_ISSUE` | `true` | Whether skipped tests are "To Investigate" (`true`, ReportPortal's default) or "No Defect" (`false`) |
| `--retries` | | `REPORT_RETRIES` | `true` | Report a test that runs again in the same input as a retry of its previous run. See [Repeated runs](#repeated-runs-retries). |
| `--legacy-test-items` | | `LEGACY_TEST_ITEMS` | `false` | Deprecated, removed in v6: report tests the old way, as `TEST` items with subtests flat under the package suite. ReportPortal shows no statistics for such launches |
| `--print-launch-uuid` | | | `false` | Print `ReportPortal Launch UUID: <uuid>` and `ReportPortal Launch: <url>` to stdout after reporting |
| `--quality-gate-check` | `--qgc` | `QUALITY_GATE_CHECK` | `false` | Poll for quality gate result after reporting; exits `10` on failure |
| `--quality-gate-timeout` | `--qgt` | `QUALITY_GATE_TIMEOUT` | `1m` | Maximum time to wait for quality gate |
| `--quality-gate-check-interval` | `--qgci` | `QUALITY_GATE_CHECK_INTERVAL` | `3s` | How often to poll for quality gate status |

Each package is a `SUITE`. Each test is a `STEP`, and a subtest (`t.Run`) is a `STEP` nested under its parent test,
so ReportPortal counts every test case once: a test with subtests is not counted itself. Tests skipped with
`t.Skip` are reported as `SKIPPED`. The launch carries the system attributes `agent` (`gorp|<version>`), `os`, `go`
and `skippedIssue`. With `--print-launch-uuid`, the launch link is printed too, as `ReportPortal Launch: <url>`.

Earlier versions reported every test, subtests included, as a `TEST` item directly under the package suite, named by
its full name (`TestTable/a`). ReportPortal counts no statistics for `TEST` items, so those launches showed none.
`uniqueId`, `codeRef` and `testCaseId` keep the full test path, so test history continues across the change. Dashboards
and filters that select items by type `TEST` or by a subtest's full name need updating. To keep the old shape for now,
pass `--legacy-test-items` (deprecated, removed in v6). The old shape changes only where the items are and how
they are named: a `key=value` subtest still gets its parameters (see below), and a test that runs again
is still a [retry](#repeated-runs-retries) of its previous run. As no item has children then, a test with subtests
that runs again is a retry too, instead of one item that is reused.

**Usage analytics.** Like the other ReportPortal clients, `report test2json` and `report start-launch` send one
anonymous event to Google Analytics when they start a launch (client and agent names and versions, the Go version,
a random ID kept in `~/.rp/rp.properties`; nothing about your server, project or tests); set `AGENT_NO_ANALYTICS`
to any value to turn it off. The event is sent in the background and waited for 3 s at most; it never fails the
command. `report append` starts no launch and sends none. The library's `ReportingClient` sends none; a Go program may call `gorp.SendLaunchStartEvent` itself.

> **Behaviour change:** a run with a skipped test now finishes `FAILED`, also with `--skipped-issue=false`.
> Earlier versions sent `PASSED` from go test's result. Use `--launch-status PASSED` to force a green launch.

The launch and the package suites are finished without a status, so ReportPortal computes it from the tests
(RPF-STATUS-005): `FAILED` if any test is not `PASSED`, otherwise `PASSED`. A skipped test makes the suite and the
launch `FAILED`, also with `--skipped-issue=false` (the test gets no defect, but the status is still `FAILED`, as the
server computes it). A test with subtests is finished `FAILED` when one of its subtests is not `PASSED` (e.g. skipped),
since the server looks at direct children only. A package that failed on its own is finished `FAILED`: one that could
not be built gets a suite with the build output as an `ERROR` log, also without `--reportEmptyPkg`; one that failed
while its tests passed (e.g. in `TestMain`) is `FAILED` too. A package with no test files, reported with
`--reportEmptyPkg`, is an empty suite that ReportPortal stores as `PASSED`. `--launch-status` forces the status of
the launch (not of the suites). The exit code of `gorp` does not depend on the test results. If the run is interrupted
(Ctrl-C, `SIGTERM`) or the input stream breaks midway, items that are still running are finished as `INTERRUPTED`,
followed by the launch, so nothing is left `IN_PROGRESS`. A second Ctrl-C terminates immediately.

**Logs.** Test output is sent in batches of 10 log entries, and at least every 5 seconds, so the output of a
long-running test is visible in ReportPortal while the test runs. A log the server rejects fails the report in the
same way as a failed request (the launch is finished as `INTERRUPTED`, exit code 1).

**Parameters.** A subtest whose name is `key=value` (the naming convention of Go's table tests and benchmarks)
gets that pair as a ReportPortal parameter: `t.Run("size=64", …)` → `size=64`. Several pairs in one name can be
separated by `/` or `,` (`size=64/align=8`, `tls=true,http2=false`), and a subtest also gets the parameters of the
subtests it is nested in. Only names that consist of such pairs count: `fails_when_n=1` (a sentence; Go turns
spaces into underscores, so keys with `_` are not accepted), `expr=a=b` or `k=` give no parameter. The test case
ID is not affected: it stays the full test name.

**Build failures.** A package that does not compile (or fails `go vet`) runs no test. With Go 1.24 or later,
`go test -json` puts the compiler output into the stream; the package is then reported as a `FAILED` suite with
that output as one `ERROR` log, and ReportPortal computes `FAILED` for the launch. A broken dependency fails every package that imports
it, each with the same log. Such a suite has no test items, so it does not show up in the launch's
total/passed/failed numbers. With older Go versions the build output goes to stderr, which gorp does not see: the
suite is reported as `FAILED` without the log.

#### Repeated runs (retries)

A test can run more than once in one input: `go test -count=N` runs every test N times, and
`gotestsum --rerun-fails --jsonfile` appends the reruns of the failed tests. Such runs are reported as ReportPortal
**retries**: the test case is one item with the result of its **last** run, and the earlier runs are kept as its
retries (with their logs).

- A test without subtests is a retry of its previous run. A test with subtests, like the package's suite, is a
  container that is not counted itself: it is reported once and finished again by every run, and its subtests are
  the retries. Subtests that do not run again (gotestsum reruns only the failed ones) stay as they are.
- The launch is `FAILED` when the last run of a test or of a package failed. For `go test -count=N` a failed run
  fails the package while the last run of every test may have passed: the package failed on its own, its suite is
  finished `FAILED`, and so is the launch. For gotestsum a rerun that passes makes the package pass, so the launch
  is `PASSED`, like gotestsum's own exit code. ReportPortal does not compute the status of an item that is finished
  again, so a suite finished again by a later run of its package gets the status the server would compute: `FAILED`
  if the last run of one of its tests is not `PASSED` or the package failed on its own, otherwise `PASSED` (with
  `--retries=false` the earlier runs stay counted items, and a `FAILED` suite stays `FAILED`).
- **This changes the statistics for `-count=N`.** Before, every run was a separate item: `-count=3` of 10 tests
  gave `total 30`. Now it gives `total 10`, each with two retries, and a test that failed in an earlier run and
  passed in the last one is counted as passed. To find flaky tests, look for items with retries; to count every
  run as before, use `--retries=false`.

**Reruns.** `--rerun` reports into the latest launch with the same `--launchName`, `--rerun-of <uuid>`
into that launch whatever its name. ReportPortal then updates the tests that are reported again, adds the new
ones and finishes the launch with the new status. If there is no launch to rerun, the server answers 404 and the
command fails. The printed launch UUID is always the one the server answered with: for a rerun that is the UUID
of the original launch (ReportPortal 5.13.5 and later; older servers may return a UUID that is not the launch's).

---

### report append

Report `go test -json` output into a launch that exists already, for example when several CI jobs (shards) report
one test run. It reads the same input as `report test2json` and reports the tests in the same way, but it does not
start the launch and does not finish it, also not when it is interrupted (it then finishes only its own running
items as `INTERRUPTED`). Nothing is printed.

```sh
LAUNCH_UUID=$(gorp report start-launch --name "PR #42")       # one job, before the tests run

# every shard
go test -json ./pkg/a/... | gorp report append --launch-uuid "$LAUNCH_UUID"
go test -json ./pkg/b/... | gorp report append --launch-uuid "$LAUNCH_UUID"

gorp report finish-launch --launch-uuid "$LAUNCH_UUID"        # one job, after all shards
gorp quality-gate check --launch-uuid "$LAUNCH_UUID"
```

| Flag | Short | Env var | Default | Description |
|------|-------|---------|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | **Required.** UUID of the launch to report into |
| `--file` | `-f` | `FILE` | stdin | Input file (test2json format). Reads stdin if omitted. |
| `--reportEmptyPkg` | `--ep` | `REPORT_EMPTY_PKG` | `false` | Report packages with no test files |
| `--skipped-issue` | | `SKIPPED_ISSUE` | `true` | Whether skipped tests are "To Investigate" (`true`) or "No Defect" (`false`) |
| `--retries` | | `REPORT_RETRIES` | `true` | Report a test that runs again in the same input as a retry of its previous run. See [Repeated runs](#repeated-runs-retries). |
| `--legacy-test-items` | | `LEGACY_TEST_ITEMS` | `false` | Deprecated, removed in v6: report tests the old way, see [report test2json](#report-test2json). Use the same value for every command that reports into the launch |

The launch is set up with `report start-launch` (name, attributes, description, mode) and finished with
`report finish-launch`; its quality gate is checked with `quality-gate check` after that.

- Before the input is read, the launch is looked up once (`GET /api/v1/{project}/launch/uuid/{uuid}`). If it is not
  found, the command fails at once: without this check ReportPortal would accept the results and drop them
  silently. ReportPortal creates a launch asynchronously, so a launch that was started a moment ago may not be
  found yet.
- **Start the launch before the tests run.** ReportPortal silently drops items that start before their launch, so
  the command fails when the first test event is older than the launch.
- A launch that is already finished only gives a warning: ReportPortal accepts results for it, but does not update
  its status.
- The status of the launch is decided when it is finished: `finish-launch` without `--status` lets ReportPortal
  derive it from the reported items.

---

### report start-launch

Start a new launch and print its UUID to stdout. Use the UUID with subsequent commands. Like `report test2json`,
it adds the system attributes `agent` (`gorp|<version>`), `os` and `go` to the launch.

```sh
LAUNCH_UUID=$(gorp report start-launch --name "Nightly run" --attr "branch:main" --attr "ci")
```

| Flag | Short | Env var | Default | Description |
|------|-------|---------|---------|-------------|
| `--name` | `-n` | | | **Required.** Launch name |
| `--description` | | | | Launch description |
| `--attr` | `-a` | | | Attribute, format `key:value` or `value`. Repeatable. |
| `--mode` | | | `DEFAULT` | Launch mode: `DEFAULT` or `DEBUG` (case-insensitive; anything else is rejected) |
| `--rerun` | | | `false` | Rerun the latest launch with the same name instead of starting a new one |
| `--rerun-of` | | | | UUID of the launch to rerun. Implies `--rerun`. |

With `--rerun` or `--rerun-of` the command prints the UUID of the launch being rerun (ReportPortal 5.13.5 or newer), so
the following commands report into that launch. ReportPortal matches the items to the existing ones by test case ID
(derived from the code reference or the item's place in the tree when not given): a matched test becomes the latest
attempt and the earlier one is kept as its retry. If there is no launch to rerun, the command
fails with a 404 error.

```sh
LAUNCH_UUID=$(gorp report start-launch --name "Nightly run" --rerun-of "$PREVIOUS_LAUNCH_UUID")
```

---

### report start-test

Start a test item and print its UUID to stdout. Use `--parent-uuid` to create a child item (e.g. a test under a suite).

```sh
# Root item (suite)
SUITE_UUID=$(gorp report start-test \
  --launch-uuid "$LAUNCH_UUID" --name "pkg/foo" --type SUITE)

# Child item (test under suite)
TEST_UUID=$(gorp report start-test \
  --launch-uuid "$LAUNCH_UUID" --parent-uuid "$SUITE_UUID" \
  --name "TestBar" --type TEST --code-ref "pkg/foo/TestBar")
```

| Flag | Short | Env var | Default | Description |
|------|-------|---------|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | **Required.** Launch UUID |
| `--name` | `-n` | | | **Required.** Test item name |
| `--type` | `-t` | | `TEST` | Item type: `SUITE`, `STORY`, `TEST`, `SCENARIO`, `STEP`, `BEFORE_CLASS`, `BEFORE_GROUPS`, `BEFORE_METHOD`, `BEFORE_SUITE`, `BEFORE_TEST`, `AFTER_CLASS`, `AFTER_GROUPS`, `AFTER_METHOD`, `AFTER_SUITE`, `AFTER_TEST` (case-insensitive; anything else is rejected) |
| `--parent-uuid` | | `PARENT_UUID` | | Parent item UUID (creates a child item) |
| `--description` | | | | Item description |
| `--code-ref` | | | | Source code reference |
| `--attr` | `-a` | | | Attribute. Repeatable. |
| `--test-case-id` | | | | Test case ID: identifies the same test across launches. By default the server derives it from `--code-ref`. |
| `--param` | | | | Test parameter, format `key=value`. Repeatable. A comma separates several parameters, so a value can't contain one. |
| `--retry-of` | | | | UUID of the previous attempt: reports the item as its retry. Requires `--parent-uuid`. |
| `--has-stats` | | | `true` | Count the item in statistics. Pass `--has-stats=false` (with `=`) for a nested step. |

```sh
# Second attempt of a failed test: ReportPortal shows the first one as its retry
RETRY_UUID=$(gorp report start-test \
  --launch-uuid "$LAUNCH_UUID" --parent-uuid "$SUITE_UUID" \
  --name "TestBar" --type STEP --param "browser=chrome" --retry-of "$TEST_UUID")

# Nested step: shown inside the test, not counted in statistics
STEP_UUID=$(gorp report start-test \
  --launch-uuid "$LAUNCH_UUID" --parent-uuid "$TEST_UUID" \
  --name "open page" --type STEP --has-stats=false)
```

---

### report log

Report a log entry, optionally with a file attachment. Prints the log ID to stdout.

```sh
# Plain message
gorp report log --launch-uuid "$LAUNCH_UUID" --item-uuid "$TEST_UUID" \
  --message "Test output here" --level INFO

# With file attachment
gorp report log --launch-uuid "$LAUNCH_UUID" --item-uuid "$TEST_UUID" \
  --message "Failure screenshot" --level ERROR --file screenshot.png
```

| Flag | Short | Env var | Default | Description |
|------|-------|---------|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | **Required.** Launch UUID |
| `--item-uuid` | | `ITEM_UUID` | | Test item UUID (omit for launch-level log) |
| `--message` | `-m` | | | **Required.** Log message |
| `--level` | | | `INFO` | Log level: `DEBUG`, `INFO`, or `ERROR` |
| `--file` | `-f` | | | File path to attach |

---

### report finish-test

Finish a test item.

```sh
gorp report finish-test \
  --launch-uuid "$LAUNCH_UUID" --item-uuid "$TEST_UUID" --status PASSED
```

| Flag | Short | Env var | Default | Description |
|------|-------|---------|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | **Required.** Launch UUID |
| `--item-uuid` | | `ITEM_UUID` | | **Required.** Test item UUID |
| `--status` | | | | Item status: `PASSED`, `FAILED`, `SKIPPED`, etc. |
| `--issue-type` | | | | Defect type locator: `pb001` (product bug), `ab001` (automation bug), `si001` (system issue), `ti001` (to investigate), `nd001` (no defect), a custom locator of the project, or `NOT_ISSUE` |
| `--description` | | | | Item description. Replaces the one given at start. |
| `--attr` | `-a` | | | Attribute. Repeatable. Added to the ones given at start. |

ReportPortal applies `--issue-type` only to `FAILED` or `SKIPPED` items that are counted in statistics and are not
an earlier attempt of a retry. Without it such an item gets "To Investigate"; `NOT_ISSUE` leaves it without a defect.
An unknown locator is not reported back by the command: the item is not finished and stays in progress.

```sh
gorp report finish-test \
  --launch-uuid "$LAUNCH_UUID" --item-uuid "$TEST_UUID" --status FAILED --issue-type pb001
```

---

### report finish-launch

Finish a launch. Prints the launch UUID and, on the next line, the link to the launch in the ReportPortal UI.

```sh
gorp report finish-launch --launch-uuid "$LAUNCH_UUID"
```

| Flag | Short | Env var | Default | Description |
|------|-------|---------|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | **Required.** Launch UUID |
| `--status` | | | | Launch status: `PASSED`, `FAILED`, `STOPPED`, etc. Leave it out to let ReportPortal compute it from the items |
| `--description` | | | | Text appended to the launch description given at start |
| `--attr` | `-a` | | | Attribute. Repeatable. Added to the ones given at start. |

---

### quality-gate check

Poll a launch for its quality gate result. One of `--launch-uuid` or `--stdin` is required.

```sh
# Check a specific launch UUID
gorp quality-gate check --launch-uuid 550e8400-e29b-41d4-a716-446655440000

# Parse launch UUID from a previous report run piped via stdin
go test -json ./... \
  | gorp report test2json --print-launch-uuid \
  | gorp quality-gate check --stdin
```

The `--stdin` mode scans its input for a line matching `ReportPortal Launch UUID: <uuid>`, which is exactly what `--print-launch-uuid` emits. This makes it easy to chain the two commands in a pipeline.

| Flag | Short | Env var | Default | Description |
|------|-------|---------|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | Launch UUID to check |
| `--stdin` | | | `false` | Read launch UUID from stdin |
| `--quality-gate-timeout` | `--qgt` | `QUALITY_GATE_TIMEOUT` | `1m` | Maximum time to wait |
| `--quality-gate-check-interval` | `--qgci` | `QUALITY_GATE_CHECK_INTERVAL` | `3s` | Poll interval |

Exits with code `10` if the quality gate status is not `PASSED`. See [Exit Codes](#exit-codes).

---

## CI/CD Integration

### GitHub Actions

```yaml
- name: Run tests and report to ReportPortal
  env:
    GORP_API_KEY: ${{ secrets.RP_API_KEY }}
    GORP_PROJECT: my_project
  run: |
    go install github.com/reportportal/goRP/v5@latest
    ln -s "$(go env GOPATH)/bin/goRP" "$(go env GOPATH)/bin/gorp"
    go test -json ./... | gorp report test2json \
      --host https://reportportal.example.com \
      --launchName "${{ github.workflow }} / ${{ github.ref_name }}" \
      --attr "build:${{ github.run_number }}" \
      --attr "branch:${{ github.ref_name }}" \
      --quality-gate-check
```

### Two-step pipeline with quality gate

Use `--print-launch-uuid` and `--stdin` to separate reporting from quality-gate enforcement (useful when you want the test run to finish before blocking the pipeline):

```sh
go test -json ./... \
  | gorp report test2json --print-launch-uuid \
  | gorp quality-gate check --stdin
```

Exit code `10` from the last command signals a quality gate failure to your CI system.

---

## Go Library

Import `pkg/gorp` to report results programmatically from your own Go code.

```sh
go get github.com/reportportal/goRP/v5
```

### Reporting client

`ReportingClient` sends results to the ReportPortal v2 reporting API. Pass a `context.Context` to every call so deadlines and cancellations are respected.

```go
import (
    "context"
    "net/url"
    "time"

    "github.com/reportportal/goRP/v5/pkg/gorp"
    "github.com/reportportal/goRP/v5/pkg/openapi"
)

func report(ctx context.Context) error {
    client := gorp.NewReportingClient(
        "https://reportportal.example.com",
        "my_project",
        gorp.WithApiKeyAuth(ctx, "your_api_key"),
    )

    // Start a launch
    launch, err := client.StartLaunch(ctx, &openapi.StartLaunchRQ{
        Name:      "My test run",
        StartTime: time.Now(),
        Mode:      openapi.PtrString(string(gorp.LaunchModes.Default)),
    })
    if err != nil {
        return err
    }
    launchUUID := launch.GetId()

    // Start a test item
    test, err := client.StartTest(ctx, &openapi.StartTestItemRQ{
        LaunchUuid: launchUUID,
        Name:       "TestSomething",
        Type:       string(gorp.TestItemTypes.Test),
        StartTime:  time.Now(),
    })
    if err != nil {
        return err
    }

    // Save a log entry
    _, err = client.SaveLog(ctx, &openapi.SaveLogRQ{
        LaunchUuid: launchUUID,
        ItemUuid:   test.Id,
        Level:      openapi.PtrString(gorp.LogLevelInfo),
        Time:       time.Now(),
        Message:    openapi.PtrString("Test passed"),
    })
    if err != nil {
        return err
    }

    // Finish the test item
    _, err = client.FinishTest(ctx, test.GetId(), &openapi.FinishTestItemRQ{
        LaunchUuid: launchUUID,
        Status:     gorp.Statuses.Passed.Ptr(),
        EndTime:    time.Now(),
    })
    if err != nil {
        return err
    }

    // Finish the launch
    _, err = client.FinishLaunch(ctx, launchUUID, &openapi.FinishExecutionRQ{
        Status:  gorp.Statuses.Passed.Ptr(),
        EndTime: time.Now(),
    })
    return err
}
```

### Server limits

The server rejects a request with a name that is too long and silently cuts long descriptions.
`pkg/gorp` has the limits as constants and helpers that shorten values the way the server counts them
(UTF-16 code units, never splitting a character):

```go
name := gorp.Truncate(name, gorp.MaxItemNameLength)            // "…long name..."
desc := gorp.Truncate(desc, gorp.MaxDescriptionLength)
attrs := gorp.TruncateAttributes(attrs)                        // keys, values and the number of attributes
id := gorp.BoundedID(uniqueID, gorp.MaxUniqueIDLength)         // "…prefix~1f3a9c0b7d2e4a68"
```

| Constant | Value | Over the limit |
|----------|-------|----------------|
| `MaxLaunchNameLength` | 256 | request fails with 400 |
| `MaxItemNameLength` | 1024 | request fails with 400 |
| `MaxDescriptionLength` | 2048 | the server keeps the first 2048 (ReportPortal 6) |
| `MaxUniqueIDLength` | 1024 | request fails with 400 |
| `MaxTestCaseIDLength` | 1024 | the server keeps the first 1011 and appends a hash of the rest |
| `MaxAttributes` | 256 | request fails with 400 |
| `MaxAttributeLength` | 128 | a convention of ReportPortal agents; the server cuts keys and values to 512 without an error |

Use `BoundedID`, not `Truncate`, for identifiers: it ends the shortened ID with a hash of the whole ID, so
two long IDs that start the same stay different and the same ID always gives the same result.

### Read client (launch queries)

`Client` wraps the full generated OpenAPI client and adds higher-level helpers.

```go
u, _ := url.Parse("https://reportportal.example.com")
client := gorp.NewClient(u, gorp.WithApiKeyAuth(ctx, "your_api_key"))

// List the first page of launches
page, _, err := client.LaunchAPI.GetProjectLaunches(ctx, "my_project").
    PageSize(50).
    PageSort("startTime,DESC").
    Execute()

// Collect all launches across pages matching a filter string
all, err := client.GetAllLaunchesByFilterString(ctx, "my_project",
    "filter.eq.name=smoke&filter.eq.status=FAILED")
```

### Errors

A failed API call returns a `*gorp.HTTPError`, whichever client made it. Its text has the request,
the HTTP status and the server's explanation, e.g.
`GET https://reportportal.example.com/api/v1/my_project/launch/42: 404 Not Found: Launch '42' not found. Did you use correct Launch ID? (error code 4041)`.

```go
_, _, err := client.LaunchAPI.GetLaunch(ctx, "42", "my_project").Execute()

if errors.Is(err, gorp.ErrNotFound) { // also ErrUnauthorized, ErrForbidden, ErrNotAPIResponse
    // no such launch
}

var httpErr *gorp.HTTPError
if errors.As(err, &httpErr) {
    // httpErr.StatusCode  404
    // httpErr.ErrorCode   4041, the ReportPortal error code (0 if the body has none)
    // httpErr.Message     the server's message, or the OAuth error_description for a 401
    // httpErr.OAuthError  e.g. "invalid_token" for a rejected API key
    // httpErr.Response    the raw response body
}
```

Errors of the generated client (`client.LaunchAPI…`) also unwrap to `*openapi.GenericOpenAPIError`
(`errors.As`), with the same `Body()`. Read the error code and message from `HTTPError`: `Model()` stays
nil while the bundled API spec declares `errorCode` as a string, because the server sends a number. If you build an
`openapi.APIClient` yourself, set `Configuration.ResponseMiddleware = gorp.OpenAPIErrorMiddleware`
to get the same errors.

The generated client has one response middleware slot, and `gorp.NewClient` puts
`gorp.OpenAPIErrorMiddleware` there. Assigning your own middleware replaces it. To keep both, chain them:

```go
cfg := client.APIClient.GetConfig()
cfg.ResponseMiddleware = gorp.ChainResponseMiddleware(
    func(resp *http.Response, body []byte) error { // yours first: it sees failed responses too
        slog.Debug("ReportPortal response", "status", resp.StatusCode, "url", resp.Request.URL.Path)
        return nil
    },
    gorp.OpenAPIErrorMiddleware,
)
```

The middlewares run in the given order and the first error is returned. Set it before the first request.

A successful response with an HTML page (`Content-Type: text/html`) is an error on both clients,
`errors.Is(err, gorp.ErrNotAPIResponse)`: the host or path points to the UI, a login page or another server.
The generated client's operations that return files or reports instead of JSON (`GetLaunchReport`,
`GetFile`, `DownloadAttachment`, exports, …) are exempt.

With `gorp.WithPasswordOwnerGrantAuth`, a rejected token request is an `*gorp.HTTPError` as well: the
request is the token endpoint, and the fields are filled from what it answered: `ErrorCode` and `Message`
for a ReportPortal error body (ReportPortal 6: `4003`, `You do not have enough permissions. Bad credentials`),
`OAuthError` and `Message` for an OAuth one (`invalid_grant`, `Bad credentials`). The same error also
matches `*oauth2.RetrieveError` with `errors.As`. The sentinels apply to it too: with a wrong token URL
`errors.Is(err, gorp.ErrNotFound)` is true for any call; `HTTPError.URL` tells which request failed.

### Authentication

| Helper | Description |
|--------|-------------|
| `gorp.WithApiKeyAuth(ctx, apiKey)` | API key (user token) — recommended |
| `gorp.WithPasswordOwnerGrantAuth(ctx, cfg, user, pass)` | OAuth2 resource-owner password grant |

### Client options

`NewClient` and `NewReportingClient` take optional settings after the authentication helper:

```go
client := gorp.NewReportingClient(host, project, gorp.WithApiKeyAuth(ctx, apiKey),
    gorp.WithResponseMiddleware(func(resp *http.Response, body []byte) error {
        slog.Debug("reportportal", "url", resp.Request.URL.Path, "status", resp.StatusCode)
        return nil // an error returned here becomes the error of the call
    }),
)
```

| Option | Description |
|--------|-------------|
| `gorp.WithResponseMiddleware(fn)` | Called with every response and its body, before the client's own error handling. Middlewares are chained in the order they were added; the first error stops the chain |

`gorp.ParseLaunchMode`, `gorp.ParseItemType` and `gorp.ParseStatus` convert user input (any case) to the
typed values and report an unknown value with an error wrapping `gorp.ErrUnknownValue`.

### Full example

[`examples/showcase`](examples/showcase) reports a rich launch with the reporting client: an attribute contract, nested containers, parameters, fixtures, nested steps, every log level and attachments, retries with `retryOf`, defect types, history across builds and launch reruns (`rerunOf`). Run it against a sandbox project with `go run ./examples/showcase -build 1`.

---

## Environment Variables

| Variable | CLI equivalent | Description |
|----------|----------------|-------------|
| `GORP_API_KEY` | `--api-key` | ReportPortal API key |
| `GORP_PROJECT` | `--project` | ReportPortal project name |
| `GORP_HOST` | `--host` | ReportPortal server URL |
| `GORP_CONFIG` | `--config` | Configuration file to use instead of `~/.gorp` |
| `LAUNCH_NAME` | `--launchName` | Launch name for `report test2json` |
| `FILE` | `--file` | Input file for `report test2json` and `report append` |
| `LAUNCH_DESCRIPTION` | `--description` | Launch description for `report test2json` |
| `LAUNCH_MODE` | `--mode` | Launch mode for `report test2json` (`DEFAULT` or `DEBUG`) |
| `LAUNCH_STATUS` | `--launch-status` | `report test2json`: status to finish the launch with instead of the computed one |
| `LAUNCH_RERUN` | `--rerun` | `report test2json`: rerun the latest launch with the same name |
| `LAUNCH_RERUN_OF` | `--rerun-of` | `report test2json`: UUID of the launch to rerun |
| `REPORT_EMPTY_PKG` | `--reportEmptyPkg` | Report packages with no tests |
| `REPORT_RETRIES` | `--retries` | `report test2json` and `report append`: repeated runs of a test are retries (`true`) or separate items (`false`) |
| `AGENT_NO_ANALYTICS` | | Any value turns off the anonymous usage event sent on a launch start by `report test2json` and `report start-launch` (see [report test2json](#report-test2json)) |
| `SKIPPED_ISSUE` | `--skipped-issue` | Skipped tests are "To Investigate" (`true`) or "No Defect" (`false`) |
| `LEGACY_TEST_ITEMS` | `--legacy-test-items` | `report test2json` and `report append`, deprecated: report tests the old way (`TEST` items, subtests flat) |
| `QUALITY_GATE_CHECK` | `--quality-gate-check` | Enable quality gate check after report |
| `QUALITY_GATE_TIMEOUT` | `--quality-gate-timeout` | Quality gate poll timeout (e.g. `2m`) |
| `QUALITY_GATE_CHECK_INTERVAL` | `--quality-gate-check-interval` | Quality gate poll interval (e.g. `5s`) |
| `LAUNCH_UUID` | `--launch-uuid` | Launch UUID for `report append`, the report step commands and `quality-gate check` |
| `ITEM_UUID` | `--item-uuid` | Test item UUID for `report log` and `report finish-test` |
| `PARENT_UUID` | `--parent-uuid` | Parent item UUID for `report start-test` |
| `FILTER` | `--filter` | Raw filter for `launch list` |
| `FILTER_NAME` | `--filter-name` | Saved filter name for launch queries |
| `MERGE_LAUNCH_IDS` | `--ids` | Comma-separated launch IDs for merge |
| `MERGE_LAUNCH_FILTER` | `--filter` | Raw filter for launch merge |
| `MERGE_LAUNCH_NAME` | `--name` | Result launch name for merge |
| `MERGE_TYPE` | `--type` | Merge strategy (`DEEP` or `BASIC`) |

---

## Exit Codes

| Code | Meaning |
|------|---------|
| `0` | Success |
| `1` | General error (bad arguments, config missing, API error, etc.) |
| `10` | Quality gate check failed (status is not `PASSED`) |

---

## Compatibility

This version of the client targets ReportPortal **26.1+** (organizations API, TMS). For older ReportPortal versions use goRP **v5.2.x**.

---

## Development

```sh
task build      # bin/gorp
task test       # unit tests with coverage
task lint       # golangci-lint (Docker)
task e2e        # end-to-end tests against a real ReportPortal, not run by CI
```

`task e2e` reads credentials from a git-ignored `.gorp` file in the repository root (same JSON as `~/.gorp`) and
writes temporary `gorp-e2e-…` launches to the configured project, so point it at a sandbox project.
See [AGENTS.md](AGENTS.md) for the project layout, conventions and how to regenerate the OpenAPI client.
