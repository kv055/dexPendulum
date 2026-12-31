#!/usr/bin/env bash
# Run from the repository root. Only the disposable container receives schema writes.
set -euo pipefail
module=${1:?expected dexTakerController, dexFiatController or dexMonitor}
password=$(openssl rand -hex 24)
pg=$(docker run --rm -d -e POSTGRES_PASSWORD="$password" -p 127.0.0.1::5432 postgres:17-alpine)
trap 'docker rm -f "$pg" >/dev/null' EXIT
for i in {1..30}; do
  if docker exec "$pg" pg_isready -h 127.0.0.1 -U postgres >/dev/null; then break; fi
  sleep 1
done
docker exec "$pg" pg_isready -h 127.0.0.1 -U postgres
port=$(docker port "$pg" 5432/tcp | cut -d: -f2)
dsn="host=127.0.0.1 port=$port user=postgres password=$password dbname=postgres sslmode=disable"
case "$module" in
  dexFiatController)
    cat dexUnifiedApi/db/schema/{00,01,02,18,20,25}_*.sql \
        dexUnifiedApi/db/migrations/{20260829210000,20261221120000}_*.sql |
      docker exec -i "$pg" psql -v ON_ERROR_STOP=1 -U postgres
    cd "$module"
    PUSHPUSH_TEST_DB="$dsn" go test -count=1 -v -run '^TestEventStoreChannelGateIntegration$' ./internal/paymentevents
    ;;
  dexTakerController)
    cd "$module"
    BISQ_TEST_DATABASE_URL="$dsn" IDEMPOTENCY_TEST_DATABASE_URL="$dsn" \
      MOSTRO_TEST_DATABASE_URL="$dsn" ROBOSATS_TEST_DATABASE_URL="$dsn" \
      go test -count=1 -v ./internal/db
    ;;
  dexMonitor)
    cat dexUnifiedApi/db/schema/{00,01,08,09,10,11,13,14,15,20}_*.sql \
        dexUnifiedApi/db/migrations/20261231120000_*.sql |
      docker exec -i "$pg" psql -v ON_ERROR_STOP=1 -U postgres
    cd "$module"
    ACCOUNTS_TEST_DATABASE_URL="$dsn" go test -count=1 -v -run '^TestAccountsOnRealSchema$' ./internal/tradingaccounts
    ;;
  *) echo "Unsupported module $module" >&2; exit 1 ;;
esac
