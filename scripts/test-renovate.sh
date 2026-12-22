#!/usr/bin/env bash
# Exercise the shared runner offline. Only npm/ncu and Docker are stubbed.
set -Eeuo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work"/{bin,scripts,frontend,tools}
cp -r renovate "$work/"
cp -r scripts/renovate{,-run.sh} "$work/scripts/"
cd "$work"
export PATH="$work/bin:$PATH" RENOVATE_IMAGE=fixture RENOVATE_TOKEN=fixture
unset RENOVATE_CACHE_DIR DOCKERHUB_TOKEN
git init -q
for dir in frontend tools; do
  echo '{"packages":{"node_modules/typescript":{"version":"5.9.3"}}}' > "$dir/package-lock.json"
  echo '{}' > "$dir/package.json"
done
git add frontend tools

cat > bin/npm <<'SH'
#!/usr/bin/env bash
[[ -z "${RENOVATE_TOKEN:-}" && "$*" == "ci "* && "$*" == *--strict-peer-deps* ]]
SH
cat > bin/npx <<'SH'
#!/usr/bin/env bash
case "$(cat package.json)" in
  fail) exit 1 ;;
  invalid) echo '[]' ;;
  blocked)
    if [[ "$*" == *--peer* ]]; then
      echo '{"react":"19.1.0","other":"2.0.0"}'
    else
      echo '{"typescript":"7.1.2","react":"20.0.0","other":"2.0.0"}'
    fi ;;
  *) echo '{"typescript":"7.1.2"}' ;;
esac
SH
cat > bin/docker <<'SH'
#!/usr/bin/env bash
case "$1" in
  create) echo fixture ;;
  cp) if [[ "$3" == fixture:/tmp/renovate-config.json ]]; then cp "$2" actual.json; fi ;;
  start) touch ran ;;
esac
SH
chmod +x bin/*

echo blocked > frontend/package.json
bash scripts/renovate-run.sh
jq -e '
  [.packageRules[] | select(.matchManagers == ["npm"])] as $rules
  | ($rules | length == 2 and all(.matchFileNames == ["frontend/package.json"]))
    and any($rules[]; .matchPackageNames == ["typescript"] and .allowedVersions == "<=5.9.3")
    and any($rules[]; .matchPackageNames == ["react"] and .allowedVersions == "<=19.1.0")
    and any(.packageRules[]; .groupSlug == "all")
    and .rebaseWhen == "behind-base-branch"
    and any(.packageRules[]; .dependencyDashboardApproval)
    and any(.packageRules[]; .matchManagers == ["gomod"])
    and (.npmrc | contains("strict-peer-deps=true"))
' actual.json >/dev/null
# Compatible peers on a later run must lift the cap.
echo compatible > frontend/package.json
RENOVATE_PLATFORM=gitea bash scripts/renovate-run.sh
jq -e 'all(.packageRules[]; .matchManagers != ["npm"])' actual.json >/dev/null

# Partial failure still runs Renovate, but fails the job so it won't stamp.
for failure in fail invalid; do
  rm ran actual.json
  echo "$failure" > tools/package.json
  if bash scripts/renovate-run.sh > failure.log 2>&1; then exit 1; fi
  grep -q "Peer discovery failed for tools/package.json" failure.log
  test -f ran
  jq -e '[.packageRules[] | select(.matchManagers == ["npm"])] ==
    [{matchManagers:["npm"], matchFileNames:["tools/package.json"], enabled:false}]' actual.json >/dev/null
done
echo "Renovate peer and fallback checks passed"
