#!/usr/bin/env bash
# Shared SSH helper for the CI deploy scripts (ci-activate.sh and
# ci-cleanup-staging.sh). Sourced, not executed.
#
# ci_ssh sends its stdin (a remote bash script) to $SSH_USER@$SSH_HOST and
# retries when ssh itself fails. ssh reports its own errors (connection
# refused or reset, kex_exchange_identification, timeouts) as exit 255; any
# other exit code is the remote script's and returns at once. A full stack
# restart can make the VPS drop new connections for a minute or two, and on
# 2026-12-04 one dropped poll failed CI although the release went on to
# finish healthy.
#
# Every remote script sent through ci_ssh must be safe to run twice: a
# dropped connection may have run it already. Each attempt's stdout is
# captured and only the final attempt's is printed, so callers never see
# partial output from a dropped session.
#
# Env:
#   CI_SSH_ATTEMPTS          attempts before giving up (default 10)
#   CI_SSH_RETRY_DELAY_SEC   pause between attempts (default 15)

SSH_IDENTITY="${SSH_IDENTITY:-$HOME/.ssh/id_ed25519}"
CI_SSH_ATTEMPTS="${CI_SSH_ATTEMPTS:-10}"
CI_SSH_RETRY_DELAY_SEC="${CI_SSH_RETRY_DELAY_SEC:-15}"

[[ "$CI_SSH_ATTEMPTS" =~ ^[0-9]+$ && "$CI_SSH_ATTEMPTS" -ge 1 ]] || {
  echo "CI_SSH_ATTEMPTS must be a positive integer" >&2
  exit 2
}
[[ "$CI_SSH_RETRY_DELAY_SEC" =~ ^[0-9]+$ ]] || {
  echo "CI_SSH_RETRY_DELAY_SEC must be a non-negative integer" >&2
  exit 2
}

SSH_OPTS=(
  -i "$SSH_IDENTITY"
  -o BatchMode=yes
  -o StrictHostKeyChecking=yes
  -o ServerAliveInterval=15
  -o ServerAliveCountMax=4
  -o ConnectTimeout=10
)

# ci_ssh <remote command>   (remote script on stdin)
ci_ssh() {
  local script out ec attempt
  # Read the script once so every attempt sends the same input. A here-string
  # (not a pipe) keeps a writer's SIGPIPE out of the exit status under
  # pipefail.
  script="$(cat)"
  for ((attempt = 1; ; attempt++)); do
    ec=0
    # shellcheck disable=SC2029
    out="$(ssh "${SSH_OPTS[@]}" "$SSH_USER@$SSH_HOST" "$@" <<<"$script")" || ec=$?
    if ((ec != 255 || attempt >= CI_SSH_ATTEMPTS)); then
      if [[ -n "$out" ]]; then
        printf '%s\n' "$out"
      fi
      return "$ec"
    fi
    echo "ssh to $SSH_HOST failed (exit 255, attempt $attempt/$CI_SSH_ATTEMPTS); retrying in ${CI_SSH_RETRY_DELAY_SEC}s" >&2
    sleep "$CI_SSH_RETRY_DELAY_SEC"
  done
}
