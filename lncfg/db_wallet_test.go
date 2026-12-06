package lncfg_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/stretchr/testify/require"
)

// TestDBValidateNativeSQLWalletSuccess verifies that Validate accepts
// UseNativeSQLWallet when Backend is sqlite or postgres.
func TestDBValidateNativeSQLWalletSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Build sqlite and postgres configurations with
	// UseNativeSQLWallet enabled.
	testCases := []struct {
		name    string
		backend string
		pgDsn   string
	}{
		{
			name:    "sqlite allows opt-in native sql wallet",
			backend: lncfg.SqliteBackend,
		},
		{
			name:    "postgres allows opt-in native sql wallet",
			backend: lncfg.PostgresBackend,
			pgDsn:   "postgres://user:pass@localhost:5432/lnd",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Supply the required backend connection
			// parameters so validation isolates the opt-in native
			// SQL wallet flag on tc.backend.
			dbCfg := lncfg.DefaultDB()
			dbCfg.Backend = tc.backend
			dbCfg.Postgres.Dsn = tc.pgDsn
			dbCfg.UseNativeSQLWallet = true

			// Act: Run config validation with the native SQL wallet
			// option enabled for the SQL backend.
			err := dbCfg.Validate()

			// Assert: SQLite and PostgreSQL support native SQL
			// wallet storage without backend-compatibility errors.
			require.NoError(t, err)
		})
	}
}

// TestDBValidateNativeSQLWalletError verifies that Validate rejects
// UseNativeSQLWallet on non-SQL backends.
func TestDBValidateNativeSQLWalletError(t *testing.T) {
	t.Parallel()

	// Arrange: Build bolt and etcd configurations with UseNativeSQLWallet
	// enabled.
	testCases := []struct {
		name     string
		backend  string
		etcdHost string
	}{
		{
			name:    "bolt rejects native sql wallet",
			backend: lncfg.BoltBackend,
		},
		{
			name:     "etcd rejects native sql wallet",
			backend:  lncfg.EtcdBackend,
			etcdHost: "localhost:2379",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Supply any non-wallet backend fields (such
			// as etcd host) so validation isolates the unsupported
			// native SQL wallet flag on tc.backend.
			dbCfg := lncfg.DefaultDB()
			dbCfg.Backend = tc.backend
			dbCfg.Etcd.Host = tc.etcdHost
			dbCfg.UseNativeSQLWallet = true

			// Act: Run config validation against the non-SQL
			// storage backend.
			err := dbCfg.Validate()

			// Assert: Bolt and etcd do not support native SQL
			// wallet storage and return the wallet-specific error.
			require.Error(t, err)
			require.ErrorContains(t, err, "native SQL wallet")
		})
	}
}

// TestGetBackendsBoltWalletSelectionSuccess verifies that the default bbolt
// configuration selects the managed KVDB adapter in a fresh wallet directory.
func TestGetBackendsBoltWalletSelectionSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Use the default bbolt config and isolated directories so
	// backend selection runs without an existing native wallet.
	dbCfg := lncfg.DefaultDB()
	chanDir := t.TempDir()
	walletDir := t.TempDir()
	towerDir := t.TempDir()

	// Act: Resolve the configured backends and close the opened non-wallet
	// databases after checking the deferred wallet configuration.
	backends, err := dbCfg.GetBackends(
		t.Context(), chanDir, walletDir, towerDir, false, false,
		btclog.Disabled,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, closeFn := range backends.CloseFuncs {
			require.NoError(t, closeFn())
		}
	})

	// Assert: The config selects KVDB with a deferred opener and no
	// native SQL data source.
	require.Equal(t, wallet.DBBackendKVDB, backends.WalletDBCfg.Backend)
	require.Empty(t, backends.WalletDBCfg.DataSource)
	require.NotNil(t, backends.WalletDBCfg.OpenKVDB)
}

// TestGetBackendsBoltWalletSelectionError verifies that bbolt database
// configuration fails fast when wallet.sqlite already exists in walletDBPath.
func TestGetBackendsBoltWalletSelectionError(t *testing.T) {
	t.Parallel()

	// Arrange: Create a wallet directory containing an existing
	// wallet.sqlite file while running with the default bolt backend.
	walletDir := t.TempDir()
	nativePath := filepath.Join(walletDir, lncfg.SqliteWalletDBName)
	require.NoError(t, os.WriteFile(nativePath, []byte("sqlite"), 0600))

	dbCfg := lncfg.DefaultDB()

	// Act: Attempt to resolve database backends under the bolt backend.
	backends, err := dbCfg.GetBackends(
		t.Context(), t.TempDir(), walletDir, t.TempDir(), false, false,
		btclog.Disabled,
	)

	// Assert: Verify explicit error guiding the user to opt-in flags.
	require.Nil(t, backends)
	require.Error(t, err)
	require.ErrorContains(t, err, "--db.use-native-sql-wallet")
}
