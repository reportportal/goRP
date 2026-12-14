#!/usr/bin/env bash
# Runs the showcase scenarios with `go test -json`, each in its own invocation, streams each one into
# `gorp report test2json` as its own launch "skills-showcase-<run id>-<scenario>", then checks the
# launches with the skill's check_showcase.py. See conformance/README.md.
#
# Needs: GORP_HOST, GORP_PROJECT, GORP_API_KEY (where gorp reports), RP_ENDPOINT, RP_PROJECT and
# RP_API_KEY_FILE or RP_API_KEY (what the checker reads; the same server and project), SHOWCASE_CHECKER
# (path to check_showcase.py). Optional: GORP_BIN (a gorp binary to test instead of building this
# checkout), SHOWCASE_RUN_ID, SHOWCASE_ONLY (space-separated scenario ids to run). Extra arguments go
# to the checker, e.g. --sandbox --cleanup.
set -euo pipefail

: "${GORP_HOST:?set GORP_HOST}" "${GORP_PROJECT:?set GORP_PROJECT}" "${GORP_API_KEY:?set GORP_API_KEY}"
: "${SHOWCASE_CHECKER:?set SHOWCASE_CHECKER to the path of check_showcase.py}"

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

run_id="${SHOWCASE_RUN_ID:-gorp$(date +%s)}"

# scenario id ; -run pattern ; extra go test flags. The scenarios showcase.json skips are not here.
scenarios=(
  "passed;^TestPassed\$;"
  "failed;^TestFailed\$;"
  "skipped;^TestSkipped\$;"
  "panic;^TestPanic\$;"
  "timeout;^TestTimeout\$;-timeout=1s"
  "parametrized;^TestParametrized\$;"
  "interrupted;^(TestCompleted|TestInterrupted)\$;"
  "long-names;^TestLongName;"
  "many-attributes;^TestManyAttributes\$;"
  "unicode;^TestUnicode;"
)

gorp="${GORP_BIN:-}"
if [[ -z "$gorp" ]]; then
  gorp="$work/gorp"
  (cd "$root" && go build -o "$gorp" .)
fi
(cd "$root" && go vet -tags conformance ./conformance/)

export AGENT_NO_ANALYTICS=1

# many-attributes: 300 launch attributes, showcase-1 with a value of 600 x
many_attrs=(--attr "showcase-1:$(printf 'x%.0s' $(seq 600))")
for n in $(seq 2 300); do
  many_attrs+=(--attr "showcase-$n:value-$n")
done

# report <id> <pattern> <go test flags>: go test -json piped into gorp. Runs in a subshell and exits
# with gorp's exit code: a failing scenario makes go test exit 1 on purpose.
report() (
  set +e
  id="$1" pattern="$2" flags="$3" extra=()
  [[ "$id" == many-attributes ]] && extra=("${many_attrs[@]}")
  # shellcheck disable=SC2086 # flags is a list of words
  (cd "$root" && go test -tags conformance -json -count=1 $flags -run "$pattern" ./conformance/) |
    "$gorp" report test2json --launchName "skills-showcase-${run_id}-${id}" ${extra[@]+"${extra[@]}"} \
      >"$work/$id.gorp.log" 2>&1
  exit "${PIPESTATUS[1]}"
)

# interrupted: TestInterrupted writes its process ID to a marker file just before it sleeps; then the
# test process gets SIGINT, with go test's default behavior: the test binary dies, go test reports
# the run as failed and the stream into gorp ends.
report_interrupted() {
  local marker="$work/interrupted.marker" pid status=0
  rm -f "$marker"
  (export SHOWCASE_MARKER="$marker" && report "$@") &
  pid=$!
  for _ in $(seq 120); do
    [[ -s "$marker" ]] && break
    sleep 1
  done
  if [[ -s "$marker" ]]; then
    kill -INT "$(cat "$marker")" 2>/dev/null || true
  else
    echo "interrupted: no marker from the test after 120 s" >&2
  fi
  wait "$pid" || status=$?
  return "$status"
}

echo "run id: $run_id"
for entry in "${scenarios[@]}"; do
  IFS=';' read -r id pattern flags <<<"$entry"
  if [[ -n "${SHOWCASE_ONLY:-}" && " $SHOWCASE_ONLY " != *" $id "* ]]; then
    continue
  fi
  status=0
  if [[ "$id" == interrupted ]]; then
    report_interrupted "$id" "$pattern" "$flags" || status=$?
  else
    report "$id" "$pattern" "$flags" || status=$?
  fi
  echo "reported $id (gorp exit $status)"
  if [[ "$status" != 0 ]]; then
    tail -n 3 "$work/$id.gorp.log" | cut -c1-300 >&2
  fi
done

rc=0
python3 "$SHOWCASE_CHECKER" --run "$run_id" --manifest "$here/showcase.json" "$@" || rc=$?
exit "$rc"
