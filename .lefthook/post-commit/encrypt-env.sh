#!/usr/bin/env bash
# Re-encrypt every plaintext .env that changed since the last run into its
# committed .env.enc and commit the result: the root bundle plus one file per
# service folder (each with its own keypair in that folder's .env.keys).
set -e

export PATH="$HOME/.local/bin:$PATH"

LAST_MSG=$(git log -1 --pretty=%B HEAD)
if [[ "$LAST_MSG" == ".env values update"* ]]; then
  exit 0
fi

PROJECT_ROOT=$(git rev-parse --show-toplevel)
GIT_DIR=$(git rev-parse --absolute-git-dir)
VALIDATOR="$PROJECT_ROOT/scripts/validate-env-contract.sh"
updated=()
updated_files=()

# encrypt_env <folder> <label> <hash file>
encrypt_env() {
  local dir="$1" label="$2" hash_file="$3" current pub
  local -a removed_keys
  [[ -f "$PROJECT_ROOT/$dir/.env" ]] || return 0
  cd "$PROJECT_ROOT/$dir"

  current=$(sha256sum .env | awk '{print $1}')
  if [[ -f "$hash_file" && "$(cat "$hash_file")" == "$current" ]]; then
    return 0 # .env has not changed, skip encryption
  fi

  if [[ "$dir" == . && -x "$VALIDATOR" ]]; then
    "$VALIDATOR" file root values .env
  fi

  # Replacing .env.enc from a partial local .env silently deletes every omitted
  # production secret. Require an explicit override for intentional removals;
  # normal additions and value rotations remain automatic.
  if [[ -f ".env.enc" && "${ALLOW_ENV_KEY_REMOVAL:-0}" != "1" ]]; then
    mapfile -t removed_keys < <(
      comm -23 \
        <(sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' .env.enc |
          grep -v '^DOTENV_PUBLIC_KEY_ENC$' | sort -u) \
        <(sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' .env | sort -u)
    )
    if ((${#removed_keys[@]})); then
      echo "Refusing to remove encrypted environment keys from $dir/.env.enc:" >&2
      printf '  %s\n' "${removed_keys[@]}" >&2
      echo "Restore them in $dir/.env, or set ALLOW_ENV_KEY_REMOVAL=1 for an intentional removal." >&2
      exit 1
    fi
  fi

  # Preserve the existing keypair across the cp. Plain `cp .env .env.enc` wipes the
  # DOTENV_PUBLIC_KEY_ENC header, so `dotenvx encrypt` would mint a BRAND-NEW keypair
  # on every .env change — and the new private key only ever lands in the gitignored
  # .env.keys, never reaching the CI secret or other machines, which breaks the deploy
  # decrypt step (WRONG_PRIVATE_KEY). Re-inject the committed pubkey so the keypair
  # stays stable. (Empty PUB = no prior .env.enc → first-time encrypt mints one, fine.)
  pub=$(grep -oE 'DOTENV_PUBLIC_KEY_ENC="[0-9a-f]+"' .env.enc 2>/dev/null | head -1)
  cp .env .env.enc
  if [[ -n "$pub" ]]; then
    printf '%s\n' "$pub" | cat - .env.enc > .env.enc.tmp && mv .env.enc.tmp .env.enc
  fi
  dotenvx encrypt -f .env.enc

  echo "$current" > "$hash_file"
  git add .env.enc
  updated+=("$label")
  updated_files+=("$dir/.env.enc")
}

encrypt_env . "$(basename "$PROJECT_ROOT")" "$GIT_DIR/env.hash"
for service in dexUnifiedApi dexMonitor dexTakerController dexFiatController; do
  encrypt_env "$service" "$service" "$GIT_DIR/env.$service.hash"
done

cd "$PROJECT_ROOT"
((${#updated[@]})) || exit 0
# Re-encrypting unchanged values can produce identical files.
git diff --cached --quiet -- "${updated_files[@]}" && exit 0
# Name the paths so other staged work in the monorepo stays out of this commit.
git commit -m ".env values update ${updated[*]}" -- "${updated_files[@]}"
