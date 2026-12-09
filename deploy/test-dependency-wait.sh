#!/usr/bin/env bash
# Exercises transactional-deploy.sh's wait for running health-gated
# dependencies (the 2026-12-08 Tor flap that left unified-snapshot `Created`).
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
deployer="$repo_root/deploy/transactional-deploy.sh"
fixture="$(mktemp -d)"
trap 'rm -rf "$fixture"' EXIT
mkdir -p "$fixture/bin"

# The deployer runs its release on load, so pull in only the two functions.
functions="$fixture/functions.sh"
sed -n '/^healthy_dependency_services() {$/,/^}$/p; /^wait_for_running_dependencies() {$/,/^}$/p' \
  "$deployer" >"$functions"
grep -q '^wait_for_running_dependencies() {$' "$functions" || {
  echo "cannot extract wait_for_running_dependencies" >&2
  exit 1
}

# Mock docker: tor and postgres are health-gated (bisq only via
# service_started); tor reports unhealthy for MOCK_UNHEALTHY_POLLS polls.
cat >"$fixture/bin/docker" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == 'compose config --format json' ]]; then
  cat <<'JSON'
{"services": {
  "unified-snapshot": {"depends_on": {"postgres": {"condition": "service_healthy"},
                                      "tor": {"condition": "service_healthy"}}},
  "bisq": {"depends_on": {"tor": {"condition": "service_started"}}},
  "tor": {}, "postgres": {}}}
JSON
  exit 0
fi
if [[ "${1:-} ${2:-}" == 'compose ps' ]]; then
  printf '%s\n' "${*: -2}" >>"$MOCK_PS_LOG"
  polls=$(wc -l <"$MOCK_PS_LOG")
  printf 'postgres\thealthy\n'
  if ((polls <= MOCK_UNHEALTHY_POLLS)); then
    printf 'tor\tunhealthy\n'
  else
    printf 'tor\thealthy\n'
  fi
  exit 0
fi
echo "unexpected docker call: $*" >&2
exit 2
EOF
chmod +x "$fixture/bin/docker"

run_wait() {
  : >"$fixture/ps.log"
  PATH="$fixture/bin:$PATH" MOCK_PS_LOG="$fixture/ps.log" MOCK_UNHEALTHY_POLLS="$1" \
    DEPENDENCY_WAIT_SEC="$2" DEPENDENCY_POLL_SEC=0 bash -c \
    'set -euo pipefail; source "$1"; wait_for_running_dependencies' bash "$functions"
}

echo '== waits until a flapping dependency recovers =='
output="$(run_wait 3 60 2>&1)"
[[ "$(wc -l <"$fixture/ps.log")" == 4 ]] || { echo "expected 4 polls: $output" >&2; exit 1; }
[[ "$(head -1 "$fixture/ps.log")" == 'postgres tor' ]] || {
  echo "expected only health-gated dependencies, got: $(head -1 "$fixture/ps.log")" >&2
  exit 1
}
grep -q 'waiting for running dependencies to become healthy: tor' <<<"$output"

echo '== healthy dependencies need no wait =='
output="$(run_wait 0 60 2>&1)"
[[ "$(wc -l <"$fixture/ps.log")" == 1 && -z "$output" ]] || {
  echo "expected one silent poll: $output" >&2
  exit 1
}

echo '== gives up after the budget and lets compose report the failure =='
output="$(run_wait 1000000 0 2>&1)"
grep -q 'dependencies still not healthy after 0s: tor' <<<"$output"

echo 'ok dependency health wait'
