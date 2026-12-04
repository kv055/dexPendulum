#!/usr/bin/env bash
# Reject edits to existing database SQL in dexUnifiedApi between two commits.
# Only new timestamped migrations may be added under db/migrations/, and a
# db/schema file may change only back to one of its own earlier versions.
# Used by the GitHub and Gitea CI "Database SQL immutability" jobs.
#
# Usage: check-sql-immutability.sh <base-commit> <head-commit>
set -Eeuo pipefail

base="${1:?usage: check-sql-immutability.sh <base-commit> <head-commit>}"
head="${2:?usage: check-sql-immutability.sh <base-commit> <head-commit>}"
service=dexUnifiedApi
# Until the monorepo merge (2026-12) dexUnifiedApi was a submodule, so a range
# that starts or ends before it records a submodule commit instead of a
# folder. That commit lives in the archived service repo: fetch it and compare
# its tree.
archived_repo=https://github.com/kv055/dexUnifiedApi.git

service_tree() {
  local commit="$1" type sha
  read -r _ type sha _ < <(git ls-tree "$commit" "$service") || return 1
  [ -n "$sha" ] || return 1
  if [ "$type" = commit ]; then
    git cat-file -e "${sha}^{commit}" 2>/dev/null ||
      git fetch -q --no-tags "$archived_repo" "$sha" >&2 || return 1
    git rev-parse "${sha}^{tree}"
  else
    printf '%s\n' "$sha"
  fi
}

if ! old=$(service_tree "$base") || ! new=$(service_tree "$head"); then
  echo "Unable to resolve $service at $base and $head." >&2
  exit 1
fi
[ "$old" != "$new" ] || { echo "$service is unchanged."; exit 0; }

violations=()
while IFS=$'\t' read -r status first second; do
  [ -n "$status" ] || continue
  if [ "${status:0:1}" = A ] && [[ "$first" == db/migrations/*.sql ]] \
    && [[ "${first##*/}" =~ ^[0-9]{14}_[a-z0-9_]+\.sql$ ]]; then
    echo "allowed new migration: $first"
    continue
  fi
  if [ "$status" = M ] && [[ "$first" == db/schema/* ]]; then
    # A pre-merge base has no folder history here, so a restore across the
    # merge is reported as a violation (the safe direction).
    new_blob=$(git rev-parse "$new:$first")
    restored=0
    while IFS= read -r c; do
      [ -n "$c" ] || continue
      git cat-file -e "$c:$service/$first" 2>/dev/null || continue
      if [ "$(git rev-parse "$c:$service/$first")" = "$new_blob" ]; then
        restored=1
        break
      fi
    done < <(git log --pretty=%H "$base" -- "$service/$first")
    if [ "$restored" = 1 ]; then
      echo "allowed historical restore: $first"
      continue
    fi
  fi
  violations+=("$status $first${second:+ -> $second}")
done < <(git diff --name-status --find-renames "$old" "$new" -- db/schema db/migrations)

if ((${#violations[@]})); then
  printf 'ERROR: existing database SQL is immutable. Add only new timestamped migrations under %s/db/migrations/.\n' "$service" >&2
  printf '  %s\n' "${violations[@]}" >&2
  exit 1
fi
echo "$service database SQL history unchanged (only new migrations, if any)."
