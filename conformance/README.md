# Showcase conformance

The showcase is a set of small scenarios (a test passes, fails, panics, times out, is interrupted,
has a very long name, ...) that every ReportPortal reporter should store the same way. The scenarios
and the checker live in the rp-skills repository (`showcase/` and the `rp-reporter-build` skill);
this folder holds the `go test` side of it for `gorp report test2json`, following spec 0.2.1:

- `showcase_test.go` has one test per scenario, written from the scenario's intent. Many of them
  fail, panic or hang on purpose, so the file has the `conformance` build tag and `go test ./...`
  and CI never run it.
- `showcase.json` says which spec version the tests follow, what `go test` can do and which
  scenarios it can't express, with the reason. The checker reports those as `not_applicable`.
- `run.sh` builds gorp from this checkout and runs each scenario in its own `go test -json`
  invocation, piped into gorp as its own launch named `skills-showcase-<run id>-<scenario>`. Then
  it runs the checker on them.

A few scenarios need more than a plain `go test` run:

- `timeout` runs with `go test -timeout=1s`, the only timeout go test has.
- `interrupted` runs `TestCompleted` and `TestInterrupted`. Just before it sleeps, the second test
  writes its process ID to the file named by `SHOWCASE_MARKER`. The script then sends SIGINT to
  that process, the way Ctrl-C would, and the stream into gorp ends.
- `many-attributes` passes 300 `--attr` flags to gorp.
- `parametrized` is a table test with subtests named `word=alpha` and `word=beta`, which is how
  gorp can carry a parameter.

Not expressible, so skipped in `showcase.json`: `retry-then-pass` (go test doesn't retry),
`nested-steps` (a `t.Run` subtest is a test case of its own, counted in the statistics),
`hook-failure` (no before-each hooks) and `attachments` (test2json carries text only).

## Running it

Use a sandbox project: the script writes real launches, and `--cleanup` deletes them afterwards.

```sh
export GORP_HOST=http://localhost:8080 GORP_PROJECT=my-sandbox GORP_API_KEY=...   # where gorp reports
export RP_ENDPOINT=$GORP_HOST RP_PROJECT=$GORP_PROJECT RP_API_KEY_FILE=~/rp.key   # what the checker reads
export SHOWCASE_CHECKER=~/rp-skills/skills/rp-reporter-build/scripts/check_showcase.py

task conformance -- --sandbox --cleanup     # or: ./conformance/run.sh --sandbox --cleanup
```

Arguments after `--` go to the checker (`--out report.json`, `--strict`, ...). `GORP_BIN` tests
another gorp binary instead of building this checkout. `SHOWCASE_RUN_ID` fixes the run id, and
`SHOWCASE_ONLY="panic timeout"` runs only some scenarios (also pass `--scenario` for each one to
the checker). The script exits with the checker's code: 0 when nothing breaks a MUST requirement.
gorp's own exit code is printed for each scenario.

The checker prints a JSON report: per scenario `match`, `differ`, `missing` or `not_applicable`,
each difference with the requirement it breaks, and a summary per requirement. If it says a launch
is missing while someone else uses the same sandbox, run it again: a sweep of `skills-showcase-*`
launches may have deleted it.

## Known differences

Checked on 2026-12-14 against ReportPortal 6.0.0 (service-api 6.0.0), Go 1.27.4, with gorp from
master and from the integration branch calib/stack. The tests are written from the intents, not to
make gorp pass, so these are gorp's gaps. Both builds differ the same way, except for
`parametrized`.

`passed`, `failed` and `unicode` match. `parametrized` matches with calib/stack, which sends
`key=value` subtests as parameters.

- **RPI-LIMIT-001 (MUST), `long-names`:** gorp sends the 2000-character test name, and its
  uniqueId, uncut. The server refuses the item with HTTP 400, gorp stops with exit code 1 and
  finishes the launch INTERRUPTED with no tests. This makes RPI-STATUS-002 fail too.
- **RPI-LIMIT-003 (MUST), `many-attributes`:** gorp sends all 300 `--attr` attributes, plus its
  system attributes. The server refuses the launch with HTTP 400, so there is no launch at all
  (`missing`). The 600-character value isn't shortened either (RPI-LIMIT-004).
- **RPI-STATUS-005 (SHOULD), `timeout`:** a test stopped by `-timeout` is reported FAILED, with a
  To Investigate issue, instead of INTERRUPTED with no issue. test2json gives no "timed out" action,
  only a `panic: test timed out` output line; gorp doesn't look at it.
- **RPI-FIN-003 (SHOULD), `interrupted`:** the test running when SIGINT arrives is reported FAILED
  with To Investigate instead of INTERRUPTED. go test reports a test killed by a signal as `fail`,
  and gorp passes that on. gorp also exits 0; the intent expects a non-zero exit code, which the
  checker doesn't compare.
- **RPI-LOG-006 (SHOULD), `panic`:** the test is FAILED, but the panic message and its stack trace
  arrive as INFO logs. Go 1.27 marks `t.Errorf` output with `OutputType: "error"`, but not a panic,
  and gorp sends unmarked output at INFO.
- **RPI-STATUS-008 (SHOULD), `skipped`:** gorp finishes the package suite and the launch with an
  explicit status. Here that status is PASSED, taken from go test's package result. The server would
  have computed FAILED from the skipped test, which is To Investigate. The skipped test itself
  (STEP, SKIPPED, To Investigate) matches.
- **RPI-ID-004 (SHOULD), `parametrized`, master only:** the `word=alpha` and `word=beta` subtests
  are stored without parameters, and their names don't carry the test's name. The checker finds
  only one instance.
