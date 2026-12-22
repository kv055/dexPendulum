#!/usr/bin/env bash
# Emit temporary Renovate packageRules for a single npm project. Run in a
# separate process so a failed lookup can defer just this project's updates.
set -Eeuo pipefail

manifest=${1:?usage: npm-peer-rules.sh path/to/package.json}
# renovate: datasource=npm depName=npm-check-updates
NCU="npm-check-updates@23.1.1"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp "$manifest" "$(dirname "$manifest")/package-lock.json" "$work/"
cd "$work"

# ncu --peer reads installed packages. Keep its temporary install and config
# separate from the checkout, and never run package lifecycle hooks.
npm ci --ignore-scripts --no-audit --no-fund --legacy-peer-deps=false \
  --strict-peer-deps --allow-remote=all >&2
ncu=(npx --yes "$NCU" --target latest --removeRange --jsonUpgraded
     --cooldown "${NPM_PEER_SYNC_COOLDOWN_DAYS:-3}d")
"${ncu[@]}" > latest.json
if jq -e '. == {}' latest.json >/dev/null; then
  echo '[]'
  exit 0
fi
"${ncu[@]}" --peer > compatible.json

# Leave normal updates to Renovate. Only cap proposals filtered by --peer,
# using the compatible alternative or the installed version if none exists.
jq -en --arg file "$manifest" --slurpfile latest latest.json \
  --slurpfile peers compatible.json --slurpfile lock package-lock.json '
  if ([$latest, $peers] | any(length != 1 or (.[0] | type) != "object"))
  then error("invalid npm-check-updates output") else
  [ $latest[0] | to_entries[]
    | .key as $name
    | select(.value != $peers[0][$name])
    | ($peers[0][$name] // $lock[0].packages["node_modules/" + $name].version
       // error("missing locked version for " + $name)) as $version
    | {matchManagers: ["npm"], matchFileNames: [$file],
       matchPackageNames: [$name], allowedVersions: ("<=" + $version)}
  ] end'
