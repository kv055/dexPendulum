#!/usr/bin/env bash
# Run a fresh simulation on loopback. No application services or .env required.
set -euo pipefail
cd "$(dirname "$0")/.."
usage() {
  cat <<'HELP'
Run scripts/trade-simulation.sh to start the local simulation at http://127.0.0.1:8787.
Choose a mode, fetch a quote, then advance the trade through receipt and settlement.
Use --failures for recovery tests or --check for settlement, recovery and local Binance tests.

Requires Docker and OpenSSL. The launcher can build with Go locally or in Docker.
Ctrl+C removes the temporary database. No application credentials are needed.
HELP
}
if (( $# > 1 )); then usage >&2; exit 2; fi
case "${1:-}" in
  ""|--check|--failures) ;;
  -h|--help) usage; exit 0 ;;
  *) usage >&2; exit 2 ;;
esac
cache=${XDG_CACHE_HOME:-$HOME}
mkdir -p "$cache"
work=$(mktemp -d "$cache/tradesim.XXXXXXXX")
pg=
trap 'if [[ -n "$pg" ]]; then docker rm -f "$pg" >/dev/null || true; fi; rm -rf "$work"' EXIT
trap 'exit 130' INT TERM
mkdir "$work/bin"
build() {
  local module=$1 package=$2 binary=$3
  local -a action=(build -tags tradesim)
  if [[ $binary == binance-simulation ]]; then action=(test -c); fi
  if command -v go >/dev/null; then
    (cd "$module" && CGO_ENABLED=0 go "${action[@]}" -o "$work/bin/$binary" "$package")
  else
    docker run --rm -v "$work/src":/src:ro -v "$work/bin":/out \
      -v dexarb-gomod:/go/pkg/mod -v dexarb-gocache:/cache -e GOCACHE=/cache \
      -e CGO_ENABLED=0 -e GOMAXPROCS=4 -w "/src/$module" golang:1.27.4 \
      go "${action[@]}" -o "/out/$binary" "$package"
  fi
}
if ! command -v go >/dev/null; then
  mkdir "$work/src"
  git ls-files -co --exclude-standard -z commons dexTakerController dexUnifiedApi |
    tar --exclude='.env*' --null -T - -cf - | tar -xf - -C "$work/src"
fi
build dexUnifiedApi ./cmd/server tradesim-quote
build dexTakerController ./cmd/tradesim tradesim
if [[ ${1:-} == --check ]]; then
  build dexTakerController ./internal/tradeflow binance-simulation
  if ! env -i "$work/bin/binance-simulation" -test.run '^TestBinanceSimulation' -test.v -test.timeout=90s >"$work/binance.log" 2>&1; then
    cat "$work/binance.log" >&2
    exit 1
  fi
  grep '^--- PASS: TestBinanceSimulation' "$work/binance.log"
fi
password=$(openssl rand -hex 24)
pg=$(docker run --rm -d -e POSTGRES_USER=simulator -e POSTGRES_DB=trade_sim \
  -e POSTGRES_PASSWORD="$password" -p 127.0.0.1::5432 postgres:17-alpine)
for i in {1..60}; do
  if docker exec "$pg" pg_isready -h 127.0.0.1 -U simulator -d trade_sim >/dev/null; then break; fi
  sleep 0.5
done
docker exec "$pg" pg_isready -h 127.0.0.1 -U simulator -d trade_sim >/dev/null
port=$(docker port "$pg" 5432/tcp | cut -d: -f2)
cd "$work/bin"
env -i SIM_PORT="$port" SIM_PASSWORD="$password" ./tradesim-quote init
if [[ ${1:-} == --check || ${1:-} == --failures ]]; then
  cases=$(env -i ./tradesim --list-failures)
  i=0
  failed=0
  for fault in $cases; do
    i=$((i + 1))
    # A parked trade must keep blocking admission in its own database.
    docker exec "$pg" createdb -U simulator -T trade_sim "trade_sim_$i"
    if ! env -i SIM_PORT="$port" SIM_PASSWORD="$password" SIM_CASE="$i" ./tradesim --failure "$fault"; then
      echo "FAIL $fault" >&2
      failed=1
    fi
    docker exec "$pg" dropdb -U simulator "trade_sim_$i"
  done
  if [[ $i == 0 || $failed == 1 ]]; then exit 1; fi
  if [[ $1 == --failures ]]; then exit 0; fi
fi
env -i SIM_PORT="$port" SIM_PASSWORD="$password" ./tradesim "$@"
