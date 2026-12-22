#!/usr/bin/env bash
# renovate-run.sh — run self-hosted Renovate once. Shared by BOTH pipelines
# (.github/workflows/ci-cd.yml → GitHub, .gitea/workflows/ci.yml → Gitea) so
# the run logic cannot drift between platforms.
#
# What it does:
#   1. Builds one global config: renovate/shared.json (the dependency policy,
#      applied as the repo's defaults) deep-merged with renovate/global.json
#      (bot settings). The repo's renovate.json only adds repo-specific rules.
#   2. Applies npm peer constraints before Renovate prepares its changes.
#   3. Copies the post-upgrade task scripts (scripts/renovate/) into the
#      container at /tmp/renovate-tools, then runs the Renovate image.
#      Files move in/out with `docker cp`, never bind
#      mounts: on the Gitea runner the daemon is Docker-in-Docker, where a
#      bind-mount path resolves on the daemon host, not in this job.
#
# Env:
#   RENOVATE_IMAGE             image to run (required; pinned by the caller)
#   RENOVATE_TOKEN             platform token the bot acts with (required)
#   RENOVATE_PLATFORM          github | gitea (default: github)
#   RENOVATE_ENDPOINT          platform API endpoint (gitea: <url>/api/v1/)
#   RENOVATE_REPOSITORIES      JSON array; overrides global.json's list
#   RENOVATE_GITHUB_COM_TOKEN  github.com token for lookups/changelogs (gitea)
#   RENOVATE_CACHE_DIR         host dir carried between runs (optional). Only
#                              Renovate's own cache (<baseDir>/cache/renovate:
#                              repository + package lookups) round-trips; the
#                              Go/npm module caches and the OSV database (>1 GB)
#                              are re-fetched, so CI cache quota is not evicted.
#   DOCKERHUB_USERNAME, DOCKERHUB_TOKEN  optional authenticated Docker Hub lookups
#   RENOVATE_DRY_RUN           optional (lookup | full)
#   LOG_LEVEL                  default info
set -Eeuo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
: "${RENOVATE_IMAGE:?RENOVATE_IMAGE is required}"
: "${RENOVATE_TOKEN:?RENOVATE_TOKEN is required}"
export RENOVATE_PLATFORM="${RENOVATE_PLATFORM:-github}"
export LOG_LEVEL="${LOG_LEVEL:-info}"

work=$(mktemp -d)
cid=""
# shellcheck disable=SC2329  # Called by the EXIT trap.
cleanup() {
  if [ -n "$cid" ]; then docker rm -f "$cid" >/dev/null 2>&1 || true; fi
  rm -rf "$work"
}
trap cleanup EXIT

# Only send package data to ncu, never the bot or registry credentials.
# A registry outage must not block other ecosystems or mark the run as fresh.
cd "$REPO_ROOT"
deferred=0
git ls-files -z -- '*package-lock.json' ':!**/node_modules/**' > "$work/locks"
while IFS= read -r -d '' lock; do
  manifest="${lock%package-lock.json}package.json"
  echo "Checking npm peers in $manifest"
  if ! env -i PATH="$PATH" HOME="$HOME" TMPDIR="$work" \
      NPM_PEER_SYNC_COOLDOWN_DAYS="${NPM_PEER_SYNC_COOLDOWN_DAYS:-3}" \
      timeout 5m bash scripts/renovate/npm-peer-rules.sh "$manifest" > "$work/rules.json"; then
    echo "::warning::Peer discovery failed for $manifest. Deferring this project until the next run." >&2
    jq -n --arg file "$manifest" '[{matchManagers:["npm"], matchFileNames:[$file], enabled:false}]' > "$work/rules.json"
    deferred=1
  fi
  jq -c '.[]' "$work/rules.json" | tee -a "$work/peers.jsonl"
done < "$work/locks"

# Append the per-run rules without replacing the shared policy.
touch "$work/peers.jsonl"
jq -s --slurpfile rules "$work/peers.jsonl" '
  (.[0] | del(."$schema", .description)) * (.[1] | del(."$schema"))
  | .packageRules += $rules' \
  renovate/shared.json renovate/global.json > "$work/config.json"

# --- base dir with the previous cache ---
base="$work/base"
mkdir -p "$base/cache"
if [ -n "${RENOVATE_CACHE_DIR:-}" ] && [ -d "$RENOVATE_CACHE_DIR" ]; then
  mkdir -p "$base/cache/renovate"
  cp -a "$RENOVATE_CACHE_DIR/." "$base/cache/renovate/"
fi
# The Renovate image runs as a non-root user; docker cp keeps these modes.
chmod a+r "$work/config.json"
chmod -R a+rwX "$base"

# --- run ---
opts=(
  -e RENOVATE_CONFIG_FILE=/tmp/renovate-config.json
  -e RENOVATE_BASE_DIR=/tmp/renovate
  -e RENOVATE_PLATFORM
  -e RENOVATE_TOKEN
  -e LOG_LEVEL
)
for var in RENOVATE_ENDPOINT RENOVATE_REPOSITORIES RENOVATE_GITHUB_COM_TOKEN RENOVATE_DRY_RUN; do
  if [ -n "${!var:-}" ]; then opts+=(-e "$var"); fi
done
if [ -n "${DOCKERHUB_TOKEN:-}" ]; then
  RENOVATE_HOST_RULES="$(jq -nc --arg u "${DOCKERHUB_USERNAME:-}" --arg p "$DOCKERHUB_TOKEN" \
    '[{hostType: "docker", matchHost: "docker.io", username: $u, password: $p}]')"
  export RENOVATE_HOST_RULES
  opts+=(-e RENOVATE_HOST_RULES)
fi

cid=$(docker create "${opts[@]}" "$RENOVATE_IMAGE")
docker cp "$work/config.json" "$cid:/tmp/renovate-config.json"
docker cp "$base/." "$cid:/tmp/renovate"
# Post-upgrade task scripts (allowedCommands in renovate/global.json).
docker cp "$REPO_ROOT/scripts/renovate/." "$cid:/tmp/renovate-tools"
rc=0
docker start -a "$cid" || rc=$?

if [ "$rc" -eq 0 ] && [ -n "${RENOVATE_CACHE_DIR:-}" ]; then
  rm -rf "$RENOVATE_CACHE_DIR"
  mkdir -p "$RENOVATE_CACHE_DIR"
  docker cp "$cid:/tmp/renovate/cache/renovate/." "$RENOVATE_CACHE_DIR/" || echo "WARN: could not export Renovate cache" >&2
fi
if [ "$rc" -ne 0 ]; then exit "$rc"; fi
exit "$deferred"
