# WalletKit ListAddresses benchmark

The benchmark sends an empty `ListAddresses` request through the generated
WalletKit client to a loopback gRPC server backed by the native btcwallet
database. Each timed call includes address balance reads, WalletKit response
conversion, and gRPC encoding and decoding. The first call warms the connection
and produces an address count, balance sum, and digest of sorted address and
balance rows.

Use the small and medium v1 snapshots in the existing
`btcwallet-bench-fixtures` volume. Run from the lnd checkout and set
`benchmark_runner` to the absolute path to btcwallet's `scripts/benchmark.sh`.
The runner builds and runs one sample per call using the pinned Go image.
Each SQLite call copies its closed snapshot to a temporary database.

```sh
export BENCH_PACKAGE=./lnrpc/walletrpc
export BENCH_BUILD_TAGS=walletrpc
sqlite_key=800f2ca8824b2e1855ed0a847eb44711f14573cfae292602666cca66642277b6
# Select one closed snapshot per sample.
for workload in small-node medium-node; do
    export BENCH_CASE="^BenchmarkListAddressesRPC$/^${workload}$"
    BENCH_SCHEMA_KEY="$sqlite_key" "$benchmark_runner" list-addresses-rpc \
        sqlite "$workload" '' 3s /tmp/lnd-listaddresses-rpc
done
```

For Postgres, restore each saved archive into the same private test container
before invoking the runner. The following commands use Docker Desktop's host
address to reach the published port from the client container.

```sh
pg_key=7df0e6c8b88044dc5f1d942cfc32046eaeaa39de33863d6f1a8bd9b7cb99ef39
pg_image=postgres:18-alpine@sha256:9a8afca54e7861fd90fab5fdf4c42477a6b1cb7d293595148e674e0a3181de15
pg_container=lnd-listaddresses-bench-pg
docker run --rm -d --name "$pg_container" -p 127.0.0.1:6544:5432 \
    -e POSTGRES_PASSWORD=postgres "$pg_image" postgres -c fsync=on
until docker exec "$pg_container" pg_isready -h 127.0.0.1 -U postgres; do
    sleep 1
done
# Restore each workload before starting its timed client.
for workload in small-node medium-node; do
    archive="/fixtures/lnd-wallet/v1/$pg_key/postgres/$workload.db"
    docker run --rm -v btcwallet-bench-fixtures:/fixtures:ro \
        --entrypoint cat "$pg_image" "$archive" |
        docker exec -i "$pg_container" pg_restore -U postgres -d postgres \
            --exit-on-error --clean --if-exists --no-owner --no-acl
    docker exec "$pg_container" psql -X -U postgres -d postgres \
        -v ON_ERROR_STOP=1 -c ANALYZE
    export BENCH_CASE="^BenchmarkListAddressesRPC$/^${workload}$"
    export BTCWALLET_BENCH_POSTGRES_DSN=postgres://postgres:postgres@host.docker.internal:6544/postgres?sslmode=disable
    BENCH_SCHEMA_KEY="$pg_key" "$benchmark_runner" list-addresses-rpc \
        postgres "$workload" '' 3s /tmp/lnd-listaddresses-rpc
done
docker stop "$pg_container"
```

Compare the recorded addresses, balances, and digest for each workload before
comparing time and allocations. Keep the lnd, wallet pin, and runner revisions
with the results.
