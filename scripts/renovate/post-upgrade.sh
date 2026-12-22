#!/usr/bin/env bash
# post-upgrade.sh — the one Renovate post-upgrade task (scripts/renovate-run.sh
# copies scripts/renovate/ into the container; renovate/shared.json runs it).
#
# Renovate handles manifests and locks. Only synchronize Go modules and
# regenerate contracts when their inputs change. The fileFilters in
# renovate/shared.json limit the task to those generated outputs.
#
# Usage: post-upgrade.sh <base-branch>     (run from the repository root)
set -Eeuo pipefail

base="${1:?usage: post-upgrade.sh <base-branch>}"
ref="refs/remotes/origin/$base"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

if ! git rev-parse --verify -q "$ref" >/dev/null; then
  git fetch -q --depth=1 origin "+refs/heads/$base:$ref"
fi

# changed <pathspec>...: true when the working tree differs from the base there.
changed() {
  local rc=0
  git diff --quiet "$ref" -- "$@" || rc=$?
  if (( rc > 1 )); then exit "$rc"; fi
  (( rc == 1 ))
}

if changed '*go.mod' '*go.sum'; then
  bash "$here/go-mod-sync.sh" "$base"
else
  echo "post-upgrade: no Go changes, skipping go-mod-sync"
fi

if changed tools/openapi/go.mod tools/openapi/package.json tools/openapi/package-lock.json \
           dexMonitor/react-frontend/package.json dexMonitor/react-frontend/package-lock.json; then
  echo "post-upgrade: OpenAPI toolchain may have changed, regenerating API code"
  export GOTOOLCHAIN=auto
  npm_flags=(--ignore-scripts --strict-peer-deps --legacy-peer-deps=false --no-audit --no-fund --loglevel=error --allow-remote=all)
  (cd tools/openapi && npm ci "${npm_flags[@]}")
  (cd dexMonitor/react-frontend && npm ci "${npm_flags[@]}")
  node tools/openapi/contracts.mjs generate
  rm -rf tools/openapi/node_modules dexMonitor/react-frontend/node_modules
else
  echo "post-upgrade: OpenAPI toolchain unchanged, skipping API regeneration"
fi
