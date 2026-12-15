#!/usr/bin/env bash
# post-upgrade.sh — the one Renovate post-upgrade task (scripts/renovate-run.sh
# copies scripts/renovate/ into the container; renovate/shared.json runs it).
#
# Every update goes into ONE PR (renovate/all), so this runs once for that
# branch, after Renovate has written its edits and before it commits. It
# checks what the branch changed against the base branch and runs only the
# steps that apply:
#
#   1. npm-peer-sync.sh   any package.json / package-lock.json changed
#   2. go-mod-sync.sh     any go.mod / go.sum changed
#   3. API regeneration   the OpenAPI toolchain may have moved (oapi-codegen
#                         in tools/openapi/go.mod, redocly in tools/openapi,
#                         openapi-typescript in the frontend), so the committed
#                         *.gen.go / bundles / src/generated/*.ts are rebuilt
#                         with `node tools/openapi/contracts.mjs generate`.
#                         Without this, `make api-check` would fail on every
#                         oapi-codegen bump.
#
# npm runs first because it can replace Renovate's npm edits (peer-compatible
# set), which in turn decides the redocly/openapi-typescript versions step 3
# generates with.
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
changed() { ! git diff --quiet "$ref" -- "$@"; }

if changed '*package.json' '*package-lock.json'; then
  bash "$here/npm-peer-sync.sh" "$base"
else
  echo "post-upgrade: no npm changes, skipping npm-peer-sync"
fi

if changed '*go.mod' '*go.sum'; then
  bash "$here/go-mod-sync.sh" "$base"
else
  echo "post-upgrade: no Go changes, skipping go-mod-sync"
fi

if changed tools/openapi/go.mod tools/openapi/package.json tools/openapi/package-lock.json \
           dexMonitor/react-frontend/package.json dexMonitor/react-frontend/package-lock.json; then
  echo "post-upgrade: OpenAPI toolchain may have changed, regenerating API code"
  export GOTOOLCHAIN=auto
  npm_flags=(--ignore-scripts --no-audit --no-fund --loglevel=error --allow-remote=all)
  (cd tools/openapi && npm ci "${npm_flags[@]}")
  (cd dexMonitor/react-frontend && npm ci "${npm_flags[@]}")
  node tools/openapi/contracts.mjs generate
  rm -rf tools/openapi/node_modules dexMonitor/react-frontend/node_modules
else
  echo "post-upgrade: OpenAPI toolchain unchanged, skipping API regeneration"
fi

# Renovate writes its `npmrc` setting (legacy-peer-deps, allow-remote) into
# each npm package directory for its own lock step, and the "**/*" fileFilters
# would commit those files. A committed legacy-peer-deps makes CI's `npm ci`
# skip peer dependencies (PR #114 lost @testing-library/dom that way), so drop
# every .npmrc the base branch does not track.
while IFS= read -r npmrc; do
  if ! git cat-file -e "$ref:$npmrc" 2>/dev/null; then
    echo "post-upgrade: dropping Renovate-written $npmrc"
    rm -f -- "$npmrc"
  fi
done < <(git ls-files --cached --others --exclude-standard -- '.npmrc' '*/.npmrc')
