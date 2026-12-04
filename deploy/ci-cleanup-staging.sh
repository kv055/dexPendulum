#!/usr/bin/env bash
# Best-effort removal of a staged plaintext environment bundle.
# Skips deletion while a detached activate for the same SHA is still running.
set -euo pipefail

: "${SSH_HOST:?SSH_HOST is required}"
: "${SSH_USER:?SSH_USER is required}"
: "${REPO_DIR:?REPO_DIR is required}"
: "${NEW_SHA:?NEW_SHA is required}"


[[ "$REPO_DIR" == /* && "$REPO_DIR" != "/" ]] || {
  echo "REPO_DIR must be a specific absolute path" >&2
  exit 2
}
[[ "$NEW_SHA" =~ ^[0-9a-f]{40}$ ]] || {
  echo "NEW_SHA must be a full 40-character hexadecimal commit" >&2
  exit 2
}

# shellcheck source=ci-ssh.sh
source "$(dirname "${BASH_SOURCE[0]}")/ci-ssh.sh"

# Dropped connections are retried (ci_ssh); removing the stage twice is fine.
ci_ssh \
  "REPO_DIR=$(printf '%q' "$REPO_DIR") NEW_SHA=$(printf '%q' "$NEW_SHA") bash -s" <<'REMOTE'
set -euo pipefail

[[ "$NEW_SHA" =~ ^[0-9a-f]{40}$ ]]
[[ "$REPO_DIR" == /* && "$REPO_DIR" != "/" ]]

stage_dir="$REPO_DIR/.deploy/staging/$NEW_SHA"
run_dir="$REPO_DIR/.deploy/runs/$NEW_SHA"
pid_file="$run_dir/pid"
result_file="$run_dir/result"

if [[ ! -f "$result_file" && -f "$pid_file" ]]; then
  pid="$(tr -d '[:space:]' <"$pid_file")"
  if [[ "$pid" =~ ^[0-9]+$ ]] && kill -0 "$pid" 2>/dev/null; then
    echo "skipping staging cleanup: deploy pid $pid still running"
    exit 0
  fi
fi

rm -rf "$stage_dir"
echo "removed $stage_dir"
REMOTE
