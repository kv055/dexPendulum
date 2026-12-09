#!/usr/bin/env bash
# go-mod-sync.sh — Renovate post-upgrade task for Go (scripts/renovate-run.sh
# copies it into the Renovate container; scripts/renovate/post-upgrade.sh runs it).
#
# Renovate's gomodTidy only tidies the go.mod files it edited itself. The
# services pull commons in via `replace commons => ../commons`, so a commons
# bump changes every service's build list even when Renovate left that
# service's go.mod alone, and the service then fails with "updates to go.mod
# needed" or a missing go.sum entry (PR #84; dexTakerController's go.sum in
# #94). This task runs `go mod tidy` in EVERY module of the repo, commons
# first, so whichever branch carries a Go update also carries all the
# go.mod/go.sum changes that update implies.
#
# Guard: a dependency that needs a newer Go minor (e.g. btcwallet v0.18 needs
# Go 1.27) would make tidy raise a module's `go` directive past what the
# Dockerfiles and CI build with. Such a raise fails the task, so the PR shows
# an artifact error naming the module instead of a quietly bumped directive.
# Patch raises (1.26.8 -> 1.26.10) stay allowed; they happen routinely.
#
# It runs once per Renovate branch, only when that branch changes a go.mod/go.sum
# (scripts/renovate/post-upgrade.sh decides), before Renovate commits.
#
# Usage: go-mod-sync.sh <base-branch>     (run from the repository root)
set -Eeuo pipefail

base="${1:?usage: go-mod-sync.sh <base-branch>}"
ref="refs/remotes/origin/$base"

if ! git rev-parse --verify -q "$ref" >/dev/null; then
  git fetch -q --depth=1 origin "+refs/heads/$base:$ref"
fi

# Use a newer toolchain if a module needs one (the guard below decides
# whether that is acceptable); never rewrite the toolchain line ourselves.
export GOTOOLCHAIN=auto

go_minor() { # "1.26.10" -> "1.26"
  echo "$1" | awk -F. '{print $1"."$2}'
}
directive() { # <go.mod content on stdin> -> go directive or empty
  awk '$1 == "go" {print $2; exit}'
}

mods=()
while IFS= read -r m; do mods+=("$m"); done < <(
  git ls-files -- '*go.mod' | grep -v '/node_modules/' |
    awk '{print ($0 == "commons/go.mod" ? "0 " : "1 ") $0}' | sort | cut -d' ' -f2-
)
if [ "${#mods[@]}" -eq 0 ]; then echo "go-mod-sync: no go.mod found"; exit 0; fi

failed=0
for mod in "${mods[@]}"; do
  dir=$(dirname "$mod")
  echo "go-mod-sync: go mod tidy in $dir"
  if ! (cd "$dir" && go mod tidy); then
    echo "go-mod-sync: ERROR: go mod tidy failed in $dir" >&2
    failed=1
    continue
  fi
  before=$(git show "$ref:$mod" 2>/dev/null | directive || true)
  after=$(directive < "$mod")
  if [ -n "$before" ] && [ -n "$after" ] &&
     [ "$(go_minor "$before")" != "$(go_minor "$after")" ]; then
    echo "go-mod-sync: ERROR: $dir now needs Go $after (base $base has $before)." >&2
    echo "  A dependency in this update requires a newer Go minor. Hold it back in" >&2
    echo "  renovate/shared.json (like the btcd rule) or move the repo to Go $(go_minor "$after")." >&2
    failed=1
  fi
done

exit "$failed"
