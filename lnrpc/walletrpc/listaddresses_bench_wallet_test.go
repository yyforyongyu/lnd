//go:build walletrpc

package walletrpc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	bwmock "github.com/btcsuite/btcwallet/bwtest/mock"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// openListAddressesWallet opens the selected managed wallet outside the RPC
// timer. The runner restores PostgreSQL before opening that wallet.
func openListAddressesWallet(b *testing.B,
	fixtureDir, workload, backend string) lnwallet.WalletController {

	b.Helper()

	// Copy file-backed snapshots before wallet startup. PostgreSQL uses
	// the restored database selected by the runner.
	var cfg wallet.ManagerConfig
	switch backend {
	case "kvdb":
		cfg.Backend = wallet.DBBackendKVDB
		cfg.DataSource = copyListAddressesFixture(
			b, filepath.Join(fixtureDir, "kvdb", workload+".db"),
			"wallet.db",
		)

	case "sqlite":
		cfg.Backend = wallet.DBBackendSQLite
		cfg.DataSource = copyListAddressesFixture(
			b, filepath.Join(fixtureDir, "sqlite", workload+".db"),
			"wallet.sqlite",
		)

	case "postgres":
		cfg.Backend = wallet.DBBackendPostgres
		cfg.DataSource = os.Getenv("BTCWALLET_BENCH_POSTGRES_DSN")
		require.NotEmpty(b, cfg.DataSource,
			"PostgreSQL requires BTCWALLET_BENCH_POSTGRES_DSN")
	}

	// Keep chain sync idle so the wallet reads the synthetic confirmed
	// history without competing writes.
	chain := bwmock.NewGenesisChain(b, false)
	chain.On("Start", mock.Anything).Return(nil).Once()
	chain.On("Stop").Return().Once()
	chain.On("WaitForShutdown").Return().Once()
	params := &chaincfg.RegressionNetParams
	managedWallet, err := btcwallet.New(btcwallet.Config{
		PrivatePass:   []byte("private"),
		ChainSource:   chain,
		NetParams:     params,
		CoinType:      params.HDCoinType,
		ManagerConfig: &cfg,
	}, blockcache.NewBlockCache(1024))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, managedWallet.Stop()) })
	require.NoError(b, managedWallet.Start())

	return managedWallet
}
