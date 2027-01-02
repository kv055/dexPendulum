#!/usr/bin/env bash
# Verify the release archive before extracting any executable. Run in a
# separate CI step before loading the environment decryption keys.
set -euo pipefail
version=2.38.2
case "$(uname -sm)" in
  'Linux x86_64') arch=amd64; digest=37d8e26600b707e4ec450b1ab57571159f6ac39be736b04886a0fcc66527a1bb ;;
  'Linux aarch64') arch=arm64; digest=cb0bb6e4cf3ff5ae7be8489d91ee14d1db302be20c531bfc4e18e5ff9207be3b ;;
  *) echo "Unsupported deploy runner architecture" >&2; exit 1 ;;
esac
: "${GITHUB_PATH:?CI path file required}"
dir="$(mktemp -d "${RUNNER_TEMP:-/tmp}/dotenvx.XXXXXXXX")"
archive="$dir/dotenvx.tar.gz"
curl --fail --silent --show-error --location --retry 3 --proto '=https' \
  "https://github.com/dotenvx/dotenvx/releases/download/v$version/dotenvx-$version-linux-$arch.tar.gz" \
  --output "$archive"
printf '%s  %s\n' "$digest" "$archive" | sha256sum --check -
tar -xzf "$archive" -C "$dir" ./dotenvx
chmod 700 "$dir/dotenvx"
echo "$dir" >> "$GITHUB_PATH"
