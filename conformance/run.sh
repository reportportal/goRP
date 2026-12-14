#!/usr/bin/env bash
# Runs the showcase scenarios with `go test -json`, reports each one through `gorp report test2json` as
# its own launch "skills-showcase-<run id>-<scenario>", then checks the launches with the skill's
# check_showcase.py. See conformance/README.md.
#
# Needs: GORP_HOST, GORP_PROJECT, GORP_API_KEY (where gorp reports), RP_ENDPOINT, RP_PROJECT and
# RP_API_KEY_FILE or RP_API_KEY (what the checker reads; the same server and project), SHOWCASE_CHECKER
# (path to check_showcase.py). Optional: GORP_BIN (a gorp binary to test instead of building this
# checkout), SHOWCASE_RUN_ID. Extra arguments go to the checker, e.g. --sandbox --cleanup.
set -euo pipefail

: "${GORP_HOST:?set GORP_HOST}" "${GORP_PROJECT:?set GORP_PROJECT}" "${GORP_API_KEY:?set GORP_API_KEY}"
: "${SHOWCASE_CHECKER:?set SHOWCASE_CHECKER to the path of check_showcase.py}"

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

run_id="${SHOWCASE_RUN_ID:-gorp$(date +%s)}"
# scenario id -> test function; retry-then-pass is skipped in showcase.json (go test has no retries)
scenarios=("passed:TestPassed" "failed:TestFailed" "skipped:TestSkipped")

gorp="${GORP_BIN:-}"
if [[ -z "$gorp" ]]; then
  gorp="$work/gorp"
  (cd "$root" && go build -o "$gorp" .)
fi
(cd "$root" && go vet -tags conformance ./conformance/)

export AGENT_NO_ANALYTICS=1

echo "run id: $run_id"
for entry in "${scenarios[@]}"; do
  id="${entry%%:*}"
  test="${entry#*:}"
  out="$work/$id.json"
  # a failing scenario makes go test exit 1 on purpose
  (cd "$root" && go test -tags conformance -json -count=1 -run "^${test}\$" ./conformance/ >"$out") || true
  "$gorp" report test2json --file "$out" --launchName "skills-showcase-${run_id}-${id}"
  echo "reported $id"
done

rc=0
python3 "$SHOWCASE_CHECKER" --run "$run_id" --manifest "$here/showcase.json" "$@" || rc=$?
exit "$rc"
