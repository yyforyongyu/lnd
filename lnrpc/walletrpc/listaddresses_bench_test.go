//go:build walletrpc

package walletrpc

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	bwmock "github.com/btcsuite/btcwallet/bwtest/mock"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// BenchmarkListAddressesRPC measures WalletKit address listing over loopback
// gRPC on the small and medium native wallet fixtures.
func BenchmarkListAddressesRPC(b *testing.B) {
	fixtureDir := os.Getenv("BTCWALLET_BENCH_FIXTURE_DIR")
	if fixtureDir == "" {
		b.Skip("run with the btcwallet benchmark fixture directory")
	}

	cases := []struct {
		name string
		rows int
	}{
		{
			name: "small-node",
			rows: 203,
		},
		{
			name: "medium-node",
			rows: 2030,
		},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			client := openListAddressesRPC(b, fixtureDir, tc.name)
			request := &ListAddressesRequest{}

			// Warm the connection and database before timing. The
			// census also gives both backends a comparable receipt.
			res, err := client.ListAddresses(b.Context(), request)
			require.NoError(b, err)
			count, balance, digest := addressListDigest(res)
			require.Equal(b, tc.rows, count)
			b.Logf("rows=%d balance_sat=%d sha256=%x", count,
				balance, digest)

			// Time the generated client, handler and serialized
			// reply together, including the on-chain balances.
			b.ReportAllocs()
			for b.Loop() {
				res, err = client.ListAddresses(
					b.Context(), request,
				)
				if err != nil {
					b.Fatal(err)
				}
			}

			// The timed response must still describe the same
			// addresses and balances as the warm request.
			gotCount, gotBalance, gotDigest := addressListDigest(
				res,
			)
			require.Equal(b, count, gotCount)
			require.Equal(b, balance, gotBalance)
			require.Equal(b, digest, gotDigest)
		})
	}
}

// addressListDigest fingerprints the visible response without relying on
// the order in which the stores return individual address rows.
func addressListDigest(response *ListAddressesResponse) (
	int, int64, [32]byte) {

	var rows []string
	var total int64
	for _, account := range response.AccountWithAddresses {
		for _, row := range account.Addresses {
			total += row.Balance
			rows = append(rows, fmt.Sprintf(
				"%s %d", row.Address, row.Balance,
			))
		}
	}

	slices.Sort(rows)

	return len(rows), total, sha256.Sum256([]byte(strings.Join(rows, "\n")))
}

// openListAddressesRPC gives each sample a private native wallet and a
// loopback client. The runner restores Postgres before launching the test.
func openListAddressesRPC(b *testing.B,
	fixtureDir, workload string) WalletKitClient {

	b.Helper()

	backend := wallet.DBBackendSQLite
	dsn := os.Getenv("BTCWALLET_BENCH_POSTGRES_DSN")
	if dsn == "" {
		// Copy the closed fixture so wallet startup cannot mutate it.
		fixture := filepath.Join(fixtureDir, "sqlite", workload+".db")
		data, err := os.ReadFile(fixture)
		require.NoError(b, err)
		dsn = filepath.Join(b.TempDir(), "wallet.sqlite")
		require.NoError(b, os.WriteFile(dsn, data, 0o600))
	} else {
		backend = wallet.DBBackendPostgres
	}

	// Reuse btcwallet's idle genesis chain so no sync traffic competes
	// with reads of the fixture's synthetic confirmed history.
	chain := bwmock.NewGenesisChain(b, false)
	chain.On("Start", mock.Anything).Return(nil).Once()
	chain.On("Stop").Return().Once()
	chain.On("WaitForShutdown").Return().Once()
	params := &chaincfg.RegressionNetParams
	managedWallet, err := btcwallet.New(btcwallet.Config{
		PrivatePass: []byte("private"),
		ChainSource: chain,
		NetParams:   params,
		CoinType:    params.HDCoinType,
		ManagerConfig: &wallet.ManagerConfig{
			Backend:    backend,
			DataSource: dsn,
		},
	}, blockcache.NewBlockCache(1024))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, managedWallet.Stop()) })
	require.NoError(b, managedWallet.Start())

	kit, _, err := New(&Config{Wallet: managedWallet, ChainParams: params})
	require.NoError(b, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(b, err)
	server := grpc.NewServer()
	RegisterWalletKitServer(server, kit)

	// Shutdown joins the serving goroutine before closing the wallet.
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	b.Cleanup(func() {
		server.Stop()
		require.NoError(b, <-served)
	})

	connection, err := grpc.NewClient(
		listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, connection.Close()) })

	return NewWalletKitClient(connection)
}
