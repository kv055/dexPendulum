#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=image-service-inputs.sh
source "$repo_root/scripts/image-service-inputs.sh"

fixture="$(mktemp -d)"
cleanup() { rm -rf "$fixture"; }
trap cleanup EXIT

cd "$fixture"
git init -q
git config user.name test
git config user.email test@example.invalid

commit() { # <message> <path>...
  local message="$1"
  shift
  git add "$@"
  git commit -qm "$message"
  git rev-parse HEAD
}

mkdir -p commons dexMonitor/internal
printf 'workspace-old\n' >go.work
printf 'commons-old\n' >commons/mod.go
printf 'ui-old\n' >dexMonitor/internal/app.go
git add go.work commons dexMonitor
# Before the monorepo merge dexUnifiedApi was a submodule (gitlink).
git update-index --add --cacheinfo "160000,$(printf '%040d' 1),dexUnifiedApi"
git commit -qm "legacy: dexUnifiedApi submodule"
legacy="$(git rev-parse HEAD)"

git rm -q --cached dexUnifiedApi
mkdir -p dexUnifiedApi/cmd/server dexUnifiedApi/bisqseed
printf 'tor-old\n' >dexUnifiedApi/Dockerfile.tor
printf 'bisq2-old\n' >dexUnifiedApi/Dockerfile.bisq2
printf 'startup-old\n' >dexUnifiedApi/bisqseed/bisq2-startup.sh
printf 'go-old\n' >dexUnifiedApi/cmd/server/main.go
base="$(commit "monorepo merge" dexUnifiedApi)"

# A range that crosses the merge cannot be compared file by file: every image
# built from the former submodule rebuilds, other folders are compared as usual.
for service in unified-api unified-snapshot postgres-backup tor bisq bisq2; do
  image_service_inputs_changed "$service" "$legacy" "$base" || {
    echo "submodule -> folder must rebuild $service" >&2; exit 1;
  }
done
if image_service_inputs_changed dexmonitor "$legacy" "$base"; then
  echo "submodule -> folder in dexUnifiedApi must not rebuild dexmonitor" >&2
  exit 1
fi

# Go-only UnifiedApi change must rebuild API images, not daemons.
printf 'go-new\n' >dexUnifiedApi/cmd/server/main.go
go_only="$(commit "go only" dexUnifiedApi)"

image_service_inputs_changed unified-api "$base" "$go_only" || {
  echo "expected unified-api to change on a Go-only change" >&2
  exit 1
}
if image_service_inputs_changed unified-snapshot "$base" "$go_only"; then
  echo "server-only change must not rebuild snapshot" >&2
  exit 1
fi
if image_service_inputs_changed postgres-backup "$base" "$go_only"; then
  echo "cmd/server/main.go must not rebuild postgres-backup" >&2
  exit 1
fi
if image_service_inputs_changed bisq2 "$base" "$go_only"; then
  echo "Go-only UnifiedApi change must not rebuild bisq2" >&2
  exit 1
fi
if image_service_inputs_changed tor "$base" "$go_only"; then
  echo "Go-only UnifiedApi change must not rebuild tor" >&2
  exit 1
fi
if image_service_inputs_changed bisq "$base" "$go_only"; then
  echo "Go-only UnifiedApi change must not rebuild bisq" >&2
  exit 1
fi
if image_service_inputs_changed dexmonitor "$base" "$go_only"; then
  echo "Go-only UnifiedApi change must not rebuild dexmonitor" >&2
  exit 1
fi

# Daemon Dockerfile / version pin rebuilds only that daemon.
printf 'bisq2-new\n' >dexUnifiedApi/Dockerfile.bisq2
bisq2_only="$(commit "bisq2 version" dexUnifiedApi)"

image_service_inputs_changed bisq2 "$go_only" "$bisq2_only" || {
  echo "expected bisq2 to change when Dockerfile.bisq2 changes" >&2
  exit 1
}
if image_service_inputs_changed unified-api "$go_only" "$bisq2_only"; then
  echo "Dockerfile.bisq2 must not rebuild unified-api" >&2
  exit 1
fi
if image_service_inputs_changed tor "$go_only" "$bisq2_only"; then
  echo "Dockerfile.bisq2 must not rebuild tor" >&2
  exit 1
fi

# A monitor change rebuilds only dexmonitor.
printf 'ui-new\n' >dexMonitor/internal/app.go
monitor_only="$(commit "ui" dexMonitor)"

image_service_inputs_changed dexmonitor "$bisq2_only" "$monitor_only" || {
  echo "expected dexmonitor to change on a monitor change" >&2
  exit 1
}
if image_service_inputs_changed unified-api "$bisq2_only" "$monitor_only"; then
  echo "monitor change must not rebuild unified-api" >&2
  exit 1
fi

# go.work is not copied into these images. It affects test selection only.
printf 'workspace-new\n' >go.work
gowork="$(commit "go.work" go.work)"

if image_service_inputs_changed unified-api "$monitor_only" "$gowork"; then
  echo "go.work must not rebuild unified-api" >&2
  exit 1
fi
if image_service_inputs_changed dexmonitor "$monitor_only" "$gowork"; then
  echo "go.work must not rebuild dexmonitor" >&2
  exit 1
fi
if image_service_inputs_changed bisq2 "$monitor_only" "$gowork"; then
  echo "go.work must not rebuild bisq2" >&2
  exit 1
fi

# Shared source must invalidate every consumer, even when its folder did not change.
printf 'commons-new\n' >commons/mod.go
shared="$(commit commons commons/mod.go)"
for service in unified-api unified-snapshot postgres-backup dexmonitor taker-controller fiat-controller; do
  image_service_inputs_changed "$service" "$gowork" "$shared" || {
    echo "commons must rebuild $service" >&2; exit 1;
  }
done
if image_service_inputs_changed bisq2 "$gowork" "$shared"; then
  echo 'commons must not rebuild bisq2' >&2; exit 1
fi

printf 'module new\n' >dexUnifiedApi/go.mod
dependencies="$(commit dependencies dexUnifiedApi/go.mod)"
image_service_inputs_changed postgres-backup "$shared" "$dependencies" || {
  echo 'module manifest must rebuild postgres-backup' >&2; exit 1;
}

printf 'test only\n' >dexUnifiedApi/cmd/server/main_test.go
tests="$(commit tests dexUnifiedApi/cmd/server/main_test.go)"
if image_service_inputs_changed unified-api "$dependencies" "$tests"; then
  echo 'test-only change must not rebuild unified-api' >&2; exit 1
fi

printf 'ignore new\n' >.dockerignore
ignores="$(commit ignores .dockerignore)"
for service in unified-api unified-snapshot postgres-backup dexmonitor taker-controller fiat-controller; do
  image_service_inputs_changed "$service" "$tests" "$ignores" || {
    echo "root context rules must rebuild $service" >&2; exit 1;
  }
done

echo "image service input tests passed"
