# WalletKit list RPCs and wallet startup benchmarks

The benchmarks send empty `ListAddresses` and `ListUnspent` requests through
the generated WalletKit client to a loopback gRPC server. Timing includes
wallet reads, WalletKit response conversion, and gRPC encoding and decoding.
The warm call records the row count, total satoshis, and a digest sorted by
address and balance or by outpoint and amount. The last timed reply must
match the warm response.

| Engine | Legacy wallet | Candidate wallet |
| --- | --- | --- |
| bbolt | Legacy KVDB | Maintained KVDB |
| SQLite | Legacy SQLite KVDB adapter | Native SQLite |
| PostgreSQL | Legacy PostgreSQL KVDB adapter | Native PostgreSQL |

The legacy checkout is lnd
`6cd23b1728704dad5d400efbd13bb6ad5f1420d7` with released btcwallet v0.18.1.
The candidate pins btcwallet `695b063aab19079297f43359f8d7e2303fc6a1c9`.
Both run the same RPC benchmark source. The legacy setup copies the
wallet's v2 bbolt fixture into an empty SQL KVDB adapter before measuring
each legacy SQL sample. The native candidates use the v1 SQL snapshots.

## Prepare the worktrees

Run from the candidate lnd checkout. Set `benchmark_runner` to the absolute
path to btcwallet's `scripts/benchmark.sh` at `a7290b5efd22` and use the
existing `btcwallet-bench-fixtures` volume. The commands use OrbStack on macOS.

```bash
set -euo pipefail
export DOCKER_CONTEXT=orbstack
candidate_checkout="$(pwd -P)"
repo_root="$(dirname "$(git rev-parse --path-format=absolute --git-common-dir)")"
legacy_checkout="$repo_root/.worktrees/listaddresses-bench-legacy"
bench_package=lnrpc/walletrpc

# Use a disposable baseline checkout so both revisions share the timer
# and each can open its wallet through the API it ships.
git worktree add --detach "$legacy_checkout" \
    6cd23b1728704dad5d400efbd13bb6ad5f1420d7
cp "$bench_package/listaddresses_bench_test.go" \
    "$legacy_checkout/$bench_package/"
cp "$bench_package/testdata/listaddresses_legacy_wallet_test.go" \
    "$legacy_checkout/$bench_package/"
```

If the three Bolt v2 snapshots are missing, prepare them from the pinned
btcwallet checkout with the runner's built-in fixture setup. These calls
produce btcwallet diagnostics separate from the lnd measurements.

```bash
(
    cd "$(dirname "$benchmark_runner")/.."
    for workload in small-node medium-node large-node; do
        # Give the largest fixture enough time to seed before it is saved.
        sed 's/-test.timeout=20m/-test.timeout=90m/' "$benchmark_runner" |
            bash -s -- list-unspent kvdb "$workload" '' 1x
    done
)
```

## Collect one sample per configuration

Run the next block in the same Bash session. It runs each RPC across all six
configurations on the 203-address, 2,030-address, and 20,300-address workloads.
Each invocation uses the same pinned client and a three-second benchmark
target. The runner emits one sample per invocation.

```bash
sqlite_key=0571a9401d7108c590e75f9bd15649a74c3b16c4d9e64ed10a4a550a69971789
pg_key=7df0e6c8b88044dc5f1d942cfc32046eaeaa39de33863d6f1a8bd9b7cb99ef39
pg_image=postgres:18-alpine@sha256:9a8afca54e7861fd90fab5fdf4c42477a6b1cb7d293595148e674e0a3181de15
pg_container=lnd-wallet-list-bench-pg
out="$(mktemp -d /tmp/lnd-wallet-list-rpc.XXXXXX)"

# Share the PostgreSQL version and server settings. Each sample uses a new
# database in this disposable container.
docker run --rm -d --name "$pg_container" -p 127.0.0.1:6544:5432 \
    -e POSTGRES_PASSWORD=postgres "$pg_image" postgres -c fsync=on
trap 'docker stop "$pg_container" >/dev/null' EXIT
until docker exec "$pg_container" pg_isready -h 127.0.0.1 -U postgres; do
    sleep 1
done

# The legacy large address call can exceed the default timeout across
# warmup and timing. Change only the runner's outer deadline for that case.
run_benchmark() {
    if [[ "$method" == list-addresses && "$workload" == large-node &&
        "$variant" == legacy ]]; then
        sed 's/-test.timeout=20m/-test.timeout=6h/' "$benchmark_runner" |
            bash -s -- "$@"
    else
        "$benchmark_runner" "$@"
    fi
}

# Select a single leaf. All three legacy cases read the runner's v2 bbolt
# input, and the backend name selects the production adapter.
sample() {
    local checkout=$1 variant=$2 backend=$3 fixture=$4
    local schema_key=${5:-} dsn=${6:-} tags=walletrpc
    if [[ "$variant" == legacy ]]; then
        tags+=' kvdb_sqlite kvdb_postgres'
    fi
    (
        cd "$checkout"
        BENCH_PACKAGE="./$bench_package" \
        BENCH_BUILD_TAGS="$tags" \
        BENCH_CASE="^${benchmark}$/^${workload}$/^${backend}$" \
        BENCH_SCHEMA_KEY="$schema_key" \
        BTCWALLET_BENCH_POSTGRES_DSN="$dsn" \
            run_benchmark "$method-rpc-$variant-$backend" \
                "$fixture" "$workload" '' 3s "$out"
    ) 2>&1 | tee "$out/$method-$variant-$backend-$workload.log"
}

for method in list-unspent list-addresses; do
    benchmark=BenchmarkListUnspentRPC
    if [[ "$method" == list-addresses ]]; then
        benchmark=BenchmarkListAddressesRPC
    fi
    for workload in small-node medium-node large-node; do
        sample "$legacy_checkout" legacy kvdb legacy
        sample "$candidate_checkout" maintained kvdb kvdb
        sample "$legacy_checkout" legacy sqlite legacy
        sample "$candidate_checkout" native sqlite sqlite "$sqlite_key"

        # Each RPC gets an empty legacy namespace and a private native
        # restore, so setup never touches an earlier sample's database.
        suffix="${method//-/_}_${workload//-/_}"
        legacy_db="legacy_$suffix"
        native_db="native_$suffix"
        docker exec "$pg_container" createdb -U postgres "$legacy_db"
        docker exec "$pg_container" createdb -U postgres "$native_db"
        archive="/fixtures/lnd-wallet/v1/$pg_key/postgres/$workload.db"
        docker run --rm -v btcwallet-bench-fixtures:/fixtures:ro \
            --entrypoint cat "$pg_image" "$archive" |
            docker exec -i "$pg_container" pg_restore -U postgres \
                -d "$native_db" --exit-on-error --no-owner --no-acl
        docker exec "$pg_container" psql -X -U postgres -d "$native_db" \
            -v ON_ERROR_STOP=1 -c ANALYZE

        pg_dsn=postgres://postgres:postgres@host.docker.internal:6544
        sample "$legacy_checkout" legacy postgres legacy '' \
            "$pg_dsn/$legacy_db?sslmode=disable"
        sample "$candidate_checkout" native postgres postgres "$pg_key" \
            "$pg_dsn/$native_db?sslmode=disable"
    done
done
docker stop "$pg_container" >/dev/null
trap - EXIT
```

Compare row counts, total satoshis, and digests across all six samples for
each RPC and workload before comparing latency or allocations. Retain the
logs, fixture keys, and the lnd, wallet, and runner revisions.

The native schema keys above are from the pinned wallet source. To check a
key, concatenate that backend's `bootstrap/*.sql` followed by
`migrations/*.sql` under `wallet/internal/sql/{sqlite,pg}` in the runner's
glob order and hash the result with SHA-256.

## Measure wallet startup

The startup case uses a real regtest daemon with a funded, seeded wallet.
It measures from process launch through wallet unlock to the first harness
`GetInfo` observation that is synced at the target tip. The wallet starts
ten blocks behind. Wallet creation, mining, and teardown are outside the
timer. The sample includes the normal RPC readiness and polling delays.

Use the same Bitcoin Core version on `PATH` for both checkouts and the
default btcd miner. Run serially with a disposable PostgreSQL server on the
itest port. Use the same Bash variables as the RPC setup, and keep fixture
preparation and RPC measurements idle during startup timing.

```bash
cp "$candidate_checkout/itest/lnd_wallet_startup_bench_test.go" \
    "$legacy_checkout/itest/"
startup_pg=lnd-wallet-startup-bench-pg
docker run --rm -d --name "$startup_pg" -p 127.0.0.1:6432:5432 \
    -e POSTGRES_PASSWORD=postgres "$pg_image" postgres -N 1500 \
    -c max_pred_locks_per_transaction=1024 \
    -c max_locks_per_transaction=128 -c enable_seqscan=off
trap 'docker stop "$startup_pg" >/dev/null' EXIT
until docker exec "$startup_pg" pg_isready -h 127.0.0.1 -U postgres; do
    sleep 1
done

startup() (
    cd "$1/itest"
    local label=$2
    local test_case='^TestLightningNetworkDaemon$/^tranche.*$/^.*$/^bitcoind$'
    shift 2
    ./itest.test -test.count=1 -test.v -logoutput \
        -test.run="$test_case/^wallet_startup_benchmark$" \
        -logdir="$out/startup-$label-logs" \
        -lndexec="$PWD/lnd-itest" -btcdexec="$PWD/btcd-itest" "$@" \
        2>&1 | tee "$out/startup-$label.log"
)

for checkout in "$legacy_checkout" "$candidate_checkout"; do
    (cd "$checkout" && make build-itest backend=bitcoind \
        tags='walletstartupbench kvdb_sqlite kvdb_postgres')
done
startup "$legacy_checkout" legacy-bbolt -dbbackend=bbolt
startup "$candidate_checkout" maintained-bbolt -dbbackend=bbolt
startup "$legacy_checkout" legacy-sqlite -dbbackend=sqlite
startup "$candidate_checkout" native-sqlite -dbbackend=sqlite -nativesqlwallet
startup "$legacy_checkout" legacy-postgres -dbbackend=postgres
startup "$candidate_checkout" native-postgres -dbbackend=postgres -nativesqlwallet
```

Retain the `start_to_synced_ns` line with its gap and tip for each sample.
Compare startup separately from the saved-fixture RPC results.
