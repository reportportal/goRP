---
name: reportportal
description: >-
  Report test results to ReportPortal using the gorp CLI or the pkg/gorp Go
  library. Covers global config/auth, the six atomic report commands
  (start-launch, start-test, log, finish-test, finish-launch), the
  test2json pipeline (including Go 1.27+ OutputType handling), report append
  (test2json into an existing launch, sharded CI), quality-gate check, launch list/merge, and the equivalent Go library calls. Use when
  the user asks about reporting test results, creating launches, test
  items, logs, file attachments, quality gates, merging launches, or
  integrating with ReportPortal from the command line or from Go code.
---

# ReportPortal Reporting (gorp)

## Prerequisites & global config

Connection settings come from three sources (highest precedence last):

1. Config file `~/.gorp` (JSON: `host`, `project`, `api_key`) — created by `gorp init`; `--config <file>` / `GORP_CONFIG` selects another file instead (it must exist, no fallback)
2. Environment variables: `GORP_API_KEY`, `GORP_PROJECT`, `GORP_HOST` (plus per-command env vars documented below)
3. CLI flags: `--host`, `--api-key`/`-u` (alias `--uuid`, deprecated), `--project`/`-p`

Global flags (set on the root `gorp` command, before the subcommand):

| Flag | Alias | Env | Default | Description |
|------|-------|-----|---------|-------------|
| `--config` | | `GORP_CONFIG` | `~/.gorp` | Configuration file to use instead of `~/.gorp` |
| `--api-key` | `-u`, `--uuid` (deprecated) | `GORP_API_KEY`, `GORP_UUID` (deprecated) | | API Key (user token) |
| `--project` | `-p` | `GORP_PROJECT` | | ReportPortal project name |
| `--host` | | `GORP_HOST` | | ReportPortal server URL |
| `--log-level` | | | `info` | Logging level (`debug`, `info`, `warn`, `error`) |

`--uuid`/`GORP_UUID` still work but log a deprecation warning — prefer `--api-key`/`GORP_API_KEY`.

`start-launch` and `test2json` send one anonymous usage event to Google Analytics per launch start; set `AGENT_NO_ANALYTICS` (any value) to turn it off. `append` starts no launch and sends none. The library's `ReportingClient` sends none; a Go program may call `gorp.SendLaunchStartEvent` itself.

## Reporting Lifecycle

```mermaid
flowchart TD
    StartLaunch["1. start-launch"] --> StartTest["2. start-test"]
    StartTest --> LogMsg["3. log (message)"]
    LogMsg --> LogFile["4. log (with file)"]
    LogFile --> FinishTest["5. finish-test"]
    FinishTest --> FinishLaunch["6. finish-launch"]
```

Suites are test items with `--type SUITE`. Child items use `--parent-uuid`.

---

## 1. start-launch

Start a new launch. Prints the launch UUID to stdout. The launch also gets the system attributes `agent` (`gorp|<version>`), `os` and `go`.

```sh
LAUNCH_UUID=$(gorp report start-launch \
  --name "My Launch" \
  --description "Nightly run" \
  --attr "branch:main" \
  --attr "ci" \
  --mode DEFAULT)
```

| Flag | Short | Env | Default | Description |
|------|-------|-----|---------|-------------|
| `--name` | `-n` | | | **Required.** Launch name |
| `--description` | | | | Launch description |
| `--attr` | `-a` | | | Attribute `key:value` or `value` (repeatable) |
| `--mode` | | | `DEFAULT` | `DEFAULT` or `DEBUG` (case-insensitive; anything else is rejected) |
| `--rerun` | | | `false` | Rerun the latest launch with the same name |
| `--rerun-of` | | | | UUID of the launch to rerun (implies `--rerun`) |

On a rerun the printed UUID is the one of the launch being rerun (ReportPortal 5.13.5+); always use the printed UUID.
Items are matched to the existing ones by test case ID (derived from code ref or tree position when not given);
a matched test becomes the latest attempt, the earlier one its retry.
No launch to rerun → 404 error.

---

## 2. start-test

Start a test item. Prints the item UUID to stdout. Use `--parent-uuid` to nest under a suite.

```sh
# Root item (suite)
SUITE_UUID=$(gorp report start-test \
  --launch-uuid "$LAUNCH_UUID" \
  --name "my/package" \
  --type SUITE)

# Child item (test under suite)
TEST_UUID=$(gorp report start-test \
  --launch-uuid "$LAUNCH_UUID" \
  --parent-uuid "$SUITE_UUID" \
  --name "TestSomething" \
  --type TEST \
  --code-ref "my/package/TestSomething")
```

| Flag | Short | Env | Default | Description |
|------|-------|-----|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | **Required.** Launch UUID |
| `--name` | `-n` | | | **Required.** Item name |
| `--type` | `-t` | | `TEST` | `SUITE`, `STORY`, `TEST`, `SCENARIO`, `STEP`, `BEFORE_*`/`AFTER_*` (`CLASS`, `GROUPS`, `METHOD`, `SUITE`, `TEST`); case-insensitive, anything else is rejected |
| `--parent-uuid` | | `PARENT_UUID` | | Parent UUID (creates child item) |
| `--description` | | | | Description |
| `--code-ref` | | | | Source code reference |
| `--attr` | `-a` | | | Attribute (repeatable) |
| `--test-case-id` | | | | Test case ID (default: derived by the server from `--code-ref`) |
| `--param` | | | | Parameter `key=value` (repeatable; a comma separates parameters) |
| `--retry-of` | | | | UUID of the previous attempt; the item becomes its retry. Requires `--parent-uuid` |
| `--has-stats` | | | `true` | `--has-stats=false` (with `=`) makes a nested step, not counted in statistics |

---

## 3. log (message)

Attach a plain-text log entry to a test item or launch. Prints the log ID.

```sh
gorp report log \
  --launch-uuid "$LAUNCH_UUID" \
  --item-uuid "$TEST_UUID" \
  --message "Test started successfully" \
  --level INFO
```

| Flag | Short | Env | Default | Description |
|------|-------|-----|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | **Required.** Launch UUID |
| `--item-uuid` | | `ITEM_UUID` | | Test item UUID (omit for launch-level log) |
| `--message` | `-m` | | | **Required.** Log message |
| `--level` | | | `INFO` | `DEBUG`, `INFO`, or `ERROR` |

---

## 4. log (with file)

Same as above, plus `--file` to attach a binary file (screenshot, artifact, etc.).

```sh
gorp report log \
  --launch-uuid "$LAUNCH_UUID" \
  --item-uuid "$TEST_UUID" \
  --message "Failure screenshot" \
  --level ERROR \
  --file screenshot.png
```

| Flag | Short | Description |
|------|-------|-------------|
| `--file` | `-f` | Path to a file to attach |

---

## 5. finish-test

Close a test item with a final status. Works for both tests and suites.

```sh
gorp report finish-test \
  --launch-uuid "$LAUNCH_UUID" \
  --item-uuid "$TEST_UUID" \
  --status PASSED
```

| Flag | Short | Env | Default | Description |
|------|-------|-----|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | **Required.** Launch UUID |
| `--item-uuid` | | `ITEM_UUID` | | **Required.** Test item UUID |
| `--status` | | | | Optional. `PASSED`, `FAILED`, `SKIPPED`, etc. |
| `--issue-type` | | | | Defect type locator (`pb001`, `ab001`, `si001`, `ti001`, `nd001`, custom) or `NOT_ISSUE`. Applied only to `FAILED`/`SKIPPED` items with statistics; an unknown locator leaves the item unfinished without an error |
| `--description` | | | | Replaces the description given at start |
| `--attr` | `-a` | | | Attribute (repeatable), added to the ones given at start |

---

## 6. finish-launch

Close the launch. Without `--status` ReportPortal computes the status from the items (`FAILED` if any is not `PASSED`, `INFO` or `WARN`), which is the recommended default. Prints the launch UUID, then the link to the launch in the UI on the next line.

```sh
gorp report finish-launch \
  --launch-uuid "$LAUNCH_UUID"
```

| Flag | Short | Env | Default | Description |
|------|-------|-----|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | **Required.** Launch UUID |
| `--status` | | | | Optional. `PASSED`, `FAILED`, `STOPPED`, etc.; overrides the computed status |
| `--description` | | | | Appended to the description given at start |
| `--attr` | `-a` | | | Attribute (repeatable), added to the ones given at start |

---

## Full Example (all 6 steps)

```sh
export GORP_API_KEY="your_token"
export GORP_PROJECT="my_project"

# 1. Start launch
LAUNCH_UUID=$(gorp report start-launch --host https://rp.example.com \
  --name "CI Run" --attr "branch:main")

# 2. Start suite + test
SUITE_UUID=$(gorp report start-test \
  --launch-uuid "$LAUNCH_UUID" --name "pkg/foo" --type SUITE)
TEST_UUID=$(gorp report start-test \
  --launch-uuid "$LAUNCH_UUID" --parent-uuid "$SUITE_UUID" \
  --name "TestBar" --type TEST)

# 3. Log message
gorp report log --launch-uuid "$LAUNCH_UUID" --item-uuid "$TEST_UUID" \
  --message "=== RUN TestBar" --level INFO

# 4. Log with file
gorp report log --launch-uuid "$LAUNCH_UUID" --item-uuid "$TEST_UUID" \
  --message "Screenshot" --level ERROR --file fail.png

# 5. Finish test + suite (no --status for the suite: ReportPortal computes it from its children)
gorp report finish-test \
  --launch-uuid "$LAUNCH_UUID" --item-uuid "$TEST_UUID" --status PASSED
gorp report finish-test \
  --launch-uuid "$LAUNCH_UUID" --item-uuid "$SUITE_UUID"

# 6. Finish launch (no --status: computed from the items, FAILED if any is not PASSED, INFO or WARN)
gorp report finish-launch --launch-uuid "$LAUNCH_UUID"
```

---

## test2json Pipeline

Report `go test -json` output in a single command (handles the full launch→suite→test→log→finish
lifecycle automatically, one suite per Go package, one test item per Go test function).

```sh
# Pipe from go test
go test -json ./... | gorp report test2json \
  --launchName "CI Run" --attr "branch:main"

# From a file
gorp report test2json --file results.jsonl

# Report + quality gate in one step
go test -json ./... | gorp report test2json --quality-gate-check
```

| Flag | Short | Env | Default | Description |
|------|-------|-----|---------|-------------|
| `--file` | `-f` | `FILE` | | Read test2json input from a file instead of stdin |
| `--launchName` | `-ln` | `LAUNCH_NAME` | `"gorp launch"` | Launch name |
| `--reportEmptyPkg` | `-ep` | `REPORT_EMPTY_PKG` | `false` | Report packages with no test files as a launch item |
| `--attr` | `-a` | | | Launch attribute `key:value` or `value` (repeatable) |
| `--description` | | `LAUNCH_DESCRIPTION` | | Launch description |
| `--mode` | | `LAUNCH_MODE` | `DEFAULT` | `DEFAULT` or `DEBUG` (case-insensitive); other values are rejected before anything is sent |
| `--launch-status` | | `LAUNCH_STATUS` | | Force the launch status (`PASSED`, `FAILED`, `STOPPED`, `SKIPPED`, `INTERRUPTED`, `CANCELLED`, `INFO`, `WARN`; case-insensitive) instead of the computed one; other values are rejected before anything is sent. Suites still get none; an interrupt still sends `INTERRUPTED` |
| `--rerun` | | `LAUNCH_RERUN` | `false` | Report into the latest launch with the same name (404 from the server if there is none) |
| `--rerun-of` | | `LAUNCH_RERUN_OF` | | UUID of the launch to rerun; implies `--rerun`. The printed UUID is the one the server returns (the original launch's, RP 5.13.5+) |
| `--skipped-issue` | | `SKIPPED_ISSUE` | `true` | Skipped tests are "To Investigate" (`true`) or "No Defect" (`false`) |
| `--retries` | | `REPORT_RETRIES` | `true` | A test that runs again in the same input (`go test -count=N`, `gotestsum --rerun-fails`) is a retry of its previous run; `false` reports every run as its own item |
| `--legacy-test-items` | | `LEGACY_TEST_ITEMS` | `false` | Deprecated: old shape (`TEST` items, subtests flat); ReportPortal shows no statistics for it. Parameters and retries are still reported (a test with subtests is then a retry too) |
| `--print-launch-uuid` | | | `false` | Print the launch UUID and link after reporting completes |
| `--quality-gate-check` | `-qgc` | `QUALITY_GATE_CHECK` | `false` | Poll the quality gate after reporting; exits **10** on non-`PASSED` status |
| `--quality-gate-timeout` | `-qgt` | `QUALITY_GATE_TIMEOUT` | `1m` | Shared with `quality-gate check` |
| `--quality-gate-check-interval` | `-qgci` | `QUALITY_GATE_CHECK_INTERVAL` | `3s` | Shared with `quality-gate check` |

### Reported hierarchy

Each package is a `SUITE`, each test a `STEP`, and each subtest (`t.Run`) a `STEP` nested under its
parent test. ReportPortal counts executions only for `STEP` items without children, so every test case is
counted once (a test with subtests is not counted itself). `t.Skip` tests are `SKIPPED`; they are
"To Investigate" unless `--skipped-issue=false`. The launch and the suites are finished without a status, so
the server computes it: a skipped test makes them `FAILED`, also with `--skipped-issue=false`
(`--launch-status PASSED` forces a green launch). A test whose subtest
is skipped is finished `FAILED`; a package that can't be built is a `FAILED` suite with the build output. The launch gets the system attributes `agent`, `os`, `go`
and `skippedIssue`. With `--print-launch-uuid` the launch link is printed as well (`ReportPortal Launch: <url>`).

### Parameters

A subtest named `key=value` gets the pair as a test item parameter (`size=64`; several pairs separated by `/` or
`,`), plus the parameters of the subtests it is nested in. Keys are letters, digits, `.` and `-` (no `_`: Go
turns spaces into underscores, so `fails_when_n=1` is a sentence); a value must be non-empty and without `=`.
`testCaseId`, `uniqueId` and `codeRef` stay the full test name.

### Repeated runs (retries)

With `go test -count=N` or `gotestsum --rerun-fails --jsonfile` a test runs several times in one stream. Each
further run of a test without subtests is sent with `retry=true` and `retryOf` = the UUID of the run before it
(always the latest one), so ReportPortal counts the test case once, with the status of its last run; earlier runs
are its retries. Tests with subtests and package suites are containers: they are reported once, reused and
finished again by every run; a suite finished again gets the status the server would compute from the last runs
(the server does not compute it for an item finished again). The launch is `FAILED` when the last run of a test
or package failed (`-count=N` with a failed run: `FAILED`; gotestsum rerun that passes: `PASSED`). Statistics differ from older gorp versions,
where `-count=3` of 10 tests gave `total 30` instead of `total 10`; `--retries=false` restores that.

### Build failures

A package that fails to build (or fails `go vet`) is reported as a `FAILED` `SUITE` without test items. With
Go 1.24+ the compiler output is in the stream (`build-output` events, referenced by `FailedBuild` of the
package's `fail` event) and becomes one `ERROR` log of that suite. Such suites do not count in the launch's
execution statistics. Before Go 1.24 the build output is on stderr: pipe only stdout and it is lost.

### Log delivery

Logs are sent in batches of 10, and at least every 5 seconds, so the output of a long-running test shows up
while it runs. If ReportPortal rejects a log (it answers such a batch with 201 and an entry without ID), the
report fails like on a failed request: the launch is finished as `INTERRUPTED` and the command exits non-zero.

### Go 1.27+ output handling

Starting with Go 1.27, `go test -json` annotates `"action":"output"` events with an `OutputType`
field: `"frame"` (test framing like `=== RUN`/`--- FAIL:`), `"error"` (first chunk of a
`t.Error`/`t.Fatal` call), `"error-continue"` (continuation chunks), or blank for plain output.
`gorp` uses this to:

- Promote `error`/`error-continue` output to `ERROR`-level RP logs (plain/frame output stays `INFO`).
- Merge `error-continue` chunks into the previous log entry so a multi-line `t.Error` becomes one
  RP log instead of several.
- Fall back to the pre-1.27 heuristic (tab-indented continuation lines) when `OutputType` is absent,
  so older Go toolchains still work.

No flags are needed to enable this — it's automatic based on whether the incoming stream has
`OutputType` set. See `internal/commands/reporter.go` (`logLevelForOutputType`, `shouldMergeOutput`)
and `internal/commands/report_log_test.go` for the exact behavior and test fixtures.

### report append (existing launch, sharded CI)

`gorp report append` reports a test2json stream into a launch that exists already. It reports the tests exactly
like `test2json`, but never starts or finishes the launch (on interrupt it finishes only its own items as
`INTERRUPTED`) and prints nothing. The launch is described by `start-launch` and finished by `finish-launch`.

```sh
LAUNCH_UUID=$(gorp report start-launch --name "CI Run")             # before the tests run
go test -json ./pkg/a/... | gorp report append --launch-uuid "$LAUNCH_UUID"   # every shard
gorp report finish-launch --launch-uuid "$LAUNCH_UUID"              # after all shards
gorp quality-gate check --launch-uuid "$LAUNCH_UUID"
```

| Flag | Short | Env | Default | Description |
|------|-------|-----|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | **Required.** Launch to report into |
| `--file` | `-f` | `FILE` | | Read test2json input from a file instead of stdin |
| `--reportEmptyPkg` | `-ep` | `REPORT_EMPTY_PKG` | `false` | Report packages with no test files |
| `--skipped-issue` | | `SKIPPED_ISSUE` | `true` | Skipped tests are "To Investigate" (`true`) or "No Defect" (`false`) |
| `--retries` | | `REPORT_RETRIES` | `true` | Repeated runs of a test are retries |
| `--legacy-test-items` | | `LEGACY_TEST_ITEMS` | `false` | Deprecated: old shape (`TEST` items, subtests flat), as on `test2json`; use the same value for every shard |

Launch-level flags of `test2json` (`--launchName`, `--attr`, `--description`, `--mode`, `--rerun`, `--rerun-of`,
`--print-launch-uuid`, `--quality-gate-*`) do not exist on `append`. The launch is looked up once before the input
is read: a 404 fails at once (the launch does not exist, or was started a moment ago and is not created yet;
ReportPortal would otherwise accept and silently drop the items). The command also fails when the first test event
is older than the launch (ReportPortal silently drops such items); a launch that is not `IN_PROGRESS` only gives a
warning.

---

## Quality Gate

```sh
# Direct UUID
gorp quality-gate check --launch-uuid "$LAUNCH_UUID"

# Piped from report
go test -json ./... \
  | gorp report test2json --print-launch-uuid \
  | gorp quality-gate check --stdin
```

`--launch-uuid` and `--stdin` are **mutually exclusive and one is required** — pass exactly one.
Exits with exit code **10** if the quality gate status is not `PASSED` (this exit code is relied
on by CI pipelines; don't rely on stdout parsing instead).

| Flag | Short | Env | Default | Description |
|------|-------|-----|---------|-------------|
| `--launch-uuid` | | `LAUNCH_UUID` | | Launch UUID to check (mutually exclusive with `--stdin`) |
| `--stdin` | | | `false` | Read launch UUID from stdin (mutually exclusive with `--launch-uuid`) |
| `--quality-gate-timeout` | `-qgt` | `QUALITY_GATE_TIMEOUT` | `1m` | Maximum wait |
| `--quality-gate-check-interval` | `-qgci` | `QUALITY_GATE_CHECK_INTERVAL` | `3s` | Poll interval |

Command aliases: `quality-gate` → `qg`, `check` → `qgc` (so `gorp qg qgc --stdin` also works).

---

## Launch operations

```sh
# List launches (optionally filtered)
gorp launch list --filter-name "My Filter"
gorp launch list --filter "name%CNT%nightly"

# Merge launches by explicit IDs
gorp launch merge --name "Merged Run" --ids 101 --ids 102 --type DEEP

# Merge launches matched by a saved filter
gorp launch merge --name "Merged Run" --filter-name "My Filter"
```

| Command | Flag | Short | Env | Default | Description |
|---------|------|-------|-----|---------|-------------|
| `list` | `--filter-name` | `-fn` | `FILTER_NAME` | | Use a saved RP filter |
| `list` | `--filter` | `-f` | `Filter` | | Raw filter expression(s), repeatable, ANDed |
| `merge` | `--name` | `-n` | `MERGE_LAUNCH_NAME` | | **Required.** Name for the merged launch |
| `merge` | `--ids` | | `MERGE_LAUNCH_IDS` | | Explicit launch IDs to merge (repeatable) |
| `merge` | `--filter` | `-f` | `MERGE_LAUNCH_FILTER` | | Filter expression to select launches to merge |
| `merge` | `--filter-name` | `-fn` | `FILTER_NAME` | | Saved filter to select launches to merge |
| `merge` | `--type` | (canonical flag name is `-t`, `--type` is its alias) | `MERGE_TYPE` | `DEEP` | `DEEP` or `BASIC` |

`merge` requires either `--ids` or one of `--filter`/`--filter-name` — if none are given, the
command errors with "either IDs or filter must be provided".

---

## Using the Go library directly (`pkg/gorp`)

For programmatic reporting (not shelling out to `gorp`), use `ReportingClient` from
`github.com/reportportal/goRP/v5/pkg/gorp`:

```go
ctx := context.Background()
rc := gorp.NewReportingClient(host, project, gorp.WithApiKeyAuth(ctx, apiKey))

launch, _ := rc.StartLaunch(ctx, &openapi.StartLaunchRQ{
    Name: "my-launch", StartTime: time.Now(),
    Mode: openapi.PtrString(string(gorp.LaunchModes.Default)),
})
test, _ := rc.StartTest(ctx, &openapi.StartTestItemRQ{
    LaunchUuid: *launch.Id, Name: "MyTest",
    Type: string(gorp.TestItemTypes.Test), StartTime: time.Now(),
})
rc.SaveLog(ctx, &openapi.SaveLogRQ{
    LaunchUuid: *launch.Id, ItemUuid: test.Id,
    Level: openapi.PtrString(gorp.LogLevelInfo), Time: time.Now(),
    Message: openapi.PtrString("log message"),
})
rc.FinishTest(ctx, *test.Id, &openapi.FinishTestItemRQ{
    LaunchUuid: *launch.Id, EndTime: time.Now(),
    Status: openapi.PtrString(string(gorp.Statuses.Passed)),
})
rc.FinishLaunch(ctx, *launch.Id, &openapi.FinishExecutionRQ{
    Status: openapi.PtrString(string(gorp.Statuses.Passed)), EndTime: time.Now(),
})
```

Key `ReportingClient` methods (all take `ctx context.Context` first; `*Raw` variants accept
`json.RawMessage` instead of a typed request):

| Method | Purpose |
|--------|---------|
| `StartLaunch` / `StartLaunchRaw` | Start a launch |
| `FinishLaunch` / `FinishLaunchRaw` | Finish a launch |
| `StopLaunch` | Finish a launch as `STOPPED` (same v2 finish call, `EndTime: time.Now()`) |
| `StartTest` / `StartTestRaw` | Start a root-level test item |
| `StartChildTest` / `StartChildTestRaw` | Start a nested item under a parent UUID |
| `FinishTest` / `FinishTestRaw` | Finish a test item (works for suites too) |
| `SaveLog` | Save a single log |
| `SaveLogs` | Batch-save logs, no file attachments |
| `SaveLogMultipart` | Batch-save logs with file attachments (`[]Multipart`); returns only the first log's ID |
| `SaveLogBatch` | Same request, returns a `LogBatchEntry` for every log. The server answers 201 even when it rejects a log: check `entry.Failed()` / `entry.Reason()` |
| `NewLogBatcher` | `LogBatcher`: `Add(log, files...)` queues, batches are sent in the background (10 logs, 16 MiB, 49 attachments, every 5 s, 4 requests in flight; `LogBatcherOptions`), `Close()` sends the rest and returns request errors and rejected logs (`*LogBatchError`) |

File attachments implement the `Multipart` interface (`multipart.go`):

```go
type Multipart interface {
    Load() (fileName, contentType string, reader io.Reader, err error)
}
```

Two ready-made implementations: `&gorp.FileMultipart{File: f}` (derives name/content-type from
an `*os.File`) and `&gorp.ReaderMultipart{FileName, ContentType, Reader}` (explicit fields for an
arbitrary `io.Reader`). Each `SaveLogRQ.File.Name` in the batch must match a `Multipart`'s filename.

Read-only/administrative operations (listing/merging launches, without the reporting API) go
through `gorp.Client` (`client.go`), which embeds the generated `pkg/openapi` client:

```go
c := gorp.NewClient(parsedURL, gorp.WithApiKeyAuth(ctx, apiKey))
launches, _, _ := c.LaunchAPI.GetProjectLaunches(ctx, project).Execute()
```

Auth options (both `NewClient` and `NewReportingClient` accept one):

```go
func WithApiKeyAuth(ctx context.Context, apiKey string) ClientOption
func WithPasswordOwnerGrantAuth(ctx context.Context, cfg *oauth2.Config, username, password string) ClientOption
```

Both constructors also take optional `gorp.Option` values after the auth option, e.g.
`gorp.WithResponseMiddleware(func(resp *http.Response, body []byte) error)`: called with every response
before the client's own error handling; middlewares are chained and the first error stops the chain.

---

## Statuses

`PASSED`, `FAILED`, `STOPPED`, `SKIPPED`, `INTERRUPTED`, `CANCELLED` (Go identifier is
`gorp.Statuses.Canceled`, American spelling — but it serializes to the British `"CANCELLED"` to
match the RP API; don't "fix" the string), `INFO`, `WARN`.

## Test Item Types

`SUITE`, `TEST`, `STEP`, `SCENARIO`, `STORY`, `BEFORE_CLASS`, `BEFORE_GROUPS`, `BEFORE_METHOD`, `BEFORE_SUITE`, `BEFORE_TEST`, `AFTER_CLASS`, `AFTER_GROUPS`, `AFTER_METHOD`, `AFTER_SUITE`, `AFTER_TEST`

## Log Levels

`DEBUG`, `INFO`, `ERROR`

## Launch Modes / Merge Types

Launch mode: `DEFAULT`, `DEBUG`. Merge type: `DEEP`, `BASIC`.
