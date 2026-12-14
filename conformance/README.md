# Showcase conformance

The showcase is a small set of scenarios (a test passes, fails, is skipped, is retried) that every
ReportPortal reporter should store the same way. The scenarios and the checker live in the
rp-skills repository (`showcase/` and the `rp-reporter-build` skill); this folder holds the `go test`
side of it for `gorp report test2json`:

- `showcase_test.go` has one test per scenario, written from the scenario's intent. Some of them
  fail or skip on purpose, so the file has the `conformance` build tag and `go test ./...` and CI
  never run it.
- `showcase.json` says which spec version the tests follow and what `go test` can do. It has no
  retries, so `retry-then-pass` is skipped and the checker reports it as `not_applicable`.
- `run.sh` builds gorp from this checkout, reports each scenario as its own launch named
  `skills-showcase-<run id>-<scenario>`, then runs the checker on them.

## Running it

Use a sandbox project: the script writes real launches, and `--cleanup` deletes them afterwards.

```sh
export GORP_HOST=http://localhost:8080 GORP_PROJECT=my-sandbox GORP_API_KEY=...   # where gorp reports
export RP_ENDPOINT=$GORP_HOST RP_PROJECT=$GORP_PROJECT RP_API_KEY_FILE=~/rp.key   # what the checker reads
export SHOWCASE_CHECKER=~/rp-skills/skills/rp-reporter-build/scripts/check_showcase.py

task conformance -- --sandbox --cleanup     # or: ./conformance/run.sh --sandbox --cleanup
```

Arguments after `--` go to the checker (`--out report.json`, `--strict`, ...). `GORP_BIN` tests
another gorp binary instead of building this checkout, and `SHOWCASE_RUN_ID` fixes the run id.
The script exits with the checker's code: 0 when nothing breaks a MUST requirement.

The checker prints a JSON report: per scenario `match`, `differ`, `missing` or `not_applicable`,
each difference with the requirement it breaks, and a summary per requirement. If it says a launch
is missing while someone else uses the same sandbox, run it again: a sweep of `skills-showcase-*`
launches may have deleted it.
