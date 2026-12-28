#!/usr/bin/env bash
set -euo pipefail

# Lefthook's post-checkout hook passes:
#   $1 old HEAD, $2 new HEAD, $3 branch checkout flag (1 for branch checkout)
old_revision=${1:-}
new_revision=${2:-}
branch_checkout=${3:-0}

if [[ "$branch_checkout" != "1" ]]; then
	exit 0
fi

# Linked worktrees share the Compose project name with the main checkout, so a
# rebuild from one would replace the main checkout's running dev stack.
if [[ "$(git rev-parse --path-format=absolute --git-dir)" != "$(git rev-parse --path-format=absolute --git-common-dir)" ]]; then
	exit 0
fi

root_dir=$(git rev-parse --show-toplevel)
compose_file="$root_dir/docker-compose.yml"

if [[ ! -f "$compose_file" || "$old_revision" =~ ^0+$ || "$new_revision" =~ ^0+$ ]]; then
	echo "dev-server: checkout has no comparable commit; skipping automatic rebuild" >&2
	exit 0
fi

compose=(docker compose --project-directory "$root_dir" -f "$compose_file" -f "$root_dir/docker-compose.override.yml")

# Keep this in sync with the allowlist in dev-server.sh. External-image-only
# services such as postgres and lnd are intentionally excluded.
dev_services=(
	tor
	unified-api
	unified-snapshot
	taker-controller
	fiat-controller
	dexmonitor
)

mapfile -t running_services < <("${compose[@]}" ps --status running --services 2>/dev/null || true)
if ((${#running_services[@]} == 0)); then
	exit 0
fi

is_running() {
	local candidate=$1 running
	for running in "${running_services[@]}"; do
		if [[ "$running" == "$candidate" ]]; then
			return 0
		fi
	done
	return 1
}

affected_services=()
add_service() {
	local candidate=$1 existing
	if ! is_running "$candidate"; then
		return
	fi
	for existing in "${affected_services[@]}"; do
		if [[ "$existing" == "$candidate" ]]; then
			return
		fi
	done
	affected_services+=("$candidate")
}

add_all_buildable_services() {
	local service
	for service in "${dev_services[@]}"; do
		add_service "$service"
	done
}

# Same image-input map as CI and the VPS deploy, so docs, tests and other
# services' folders do not trigger a rebuild.
source "$root_dir/scripts/image-service-inputs.sh"

cd "$root_dir"
if parent_paths_changed "$old_revision" "$new_revision" \
	docker-compose.yml docker-compose.override.yml; then
	add_all_buildable_services
else
	for service in "${dev_services[@]}"; do
		if image_service_inputs_changed "$service" "$old_revision" "$new_revision"; then
			add_service "$service"
		fi
	done
fi

if ((${#affected_services[@]} == 0)); then
	echo "dev-server: branch checkout changed no running dev service inputs"
	exit 0
fi

echo "dev-server: branch checkout changed: ${affected_services[*]}"
for service in "${affected_services[@]}"; do
	case "$service" in
		unified-api|unified-snapshot)
			echo "dev-server: migrating the local database before restarting $service"
			bash "$root_dir/scripts/migrate-local-db.sh"
			break
			;;
	esac
done
echo "dev-server: rebuilding affected running services"
"${compose[@]}" up -d --build "${affected_services[@]}"
