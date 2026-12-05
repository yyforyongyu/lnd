//go:build kvdb_sqlite

package lncfg_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/kvdb/sqlbase"
	"github.com/lightningnetwork/lnd/kvdb/sqlite"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/stretchr/testify/require"
)

// TestGetBackendsSqliteWalletSelectionSuccess verifies that SQLite database
// configuration defaults to DBBackendKVDB and uses native SQLite in
// wallet.sqlite without creating KV wallet tables when opted in.
func TestGetBackendsSqliteWalletSelectionSuccess(t *testing.T) {
	sqlbase.Init(0)

	// Arrange: Prepare two fresh wallet directories and a legacy wallet
	// directory whose chain.sqlite holds the waddrmgr namespace bucket.
	ctx := t.Context()
	freshKVDir := t.TempDir()
	freshNativeDir := t.TempDir()
	legacyKVDir := t.TempDir()

	legacyDB, err := kvdb.Open(
		kvdb.SqliteBackendName, ctx,
		&sqlite.Config{
			Timeout:     time.Minute,
			BusyTimeout: time.Minute,
		},
		legacyKVDir, lncfg.SqliteChainDBName, lncfg.NSWalletDB,
	)
	require.NoError(t, err)
	err = walletdb.Update(legacyDB, func(tx walletdb.ReadWriteTx) error {
		_, bErr := tx.CreateTopLevelBucket(waddrmgr.NamespaceKey)

		return bErr
	})
	require.NoError(t, err)
	require.NoError(t, legacyDB.Close())

	testCases := []struct {
		name               string
		walletDir          string
		useNativeSQLWallet bool
		expBackend         wallet.DBBackend
		expDataSource      string
		expHasOpenKVDB     bool
		expHasKVTable      bool
	}{
		{
			name:               "fresh default selects kvdb",
			walletDir:          freshKVDir,
			useNativeSQLWallet: false,
			expBackend:         wallet.DBBackendKVDB,
			expDataSource:      "",
			expHasOpenKVDB:     true,
			expHasKVTable:      false,
		},
		{
			name:               "legacy kv selects kvdb",
			walletDir:          legacyKVDir,
			useNativeSQLWallet: false,
			expBackend:         wallet.DBBackendKVDB,
			expDataSource:      "",
			expHasOpenKVDB:     true,
			expHasKVTable:      true,
		},
		{
			name:               "fresh opt-in native sqlite",
			walletDir:          freshNativeDir,
			useNativeSQLWallet: true,
			expBackend:         wallet.DBBackendSQLite,
			expDataSource: filepath.Join(
				freshNativeDir, lncfg.SqliteWalletDBName,
			),
			expHasOpenKVDB: false,
			expHasKVTable:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange: Configure db.backend=sqlite and the opt-in
			// native SQL wallet toggle for tc.walletDir.
			dbCfg := lncfg.DefaultDB()
			dbCfg.Backend = lncfg.SqliteBackend
			dbCfg.UseNativeSQLWallet = tc.useNativeSQLWallet

			// Act: Open database backends for tc.walletDir.
			backends, err := dbCfg.GetBackends(
				t.Context(), t.TempDir(), tc.walletDir,
				t.TempDir(), false, false, btclog.Disabled,
			)
			require.NoError(t, err)
			t.Cleanup(func() {
				for _, closeFn := range backends.CloseFuncs {
					require.NoError(t, closeFn())
				}
			})

			// Assert: Verify backend selection and inspect
			// sqlite_master to confirm probing created no walletdb
			// KV table on fresh directories.
			require.Equal(
				t, tc.expBackend, backends.WalletDBCfg.Backend,
			)
			require.Equal(
				t, tc.expDataSource,
				backends.WalletDBCfg.DataSource,
			)
			require.Equal(
				t, tc.expHasOpenKVDB,
				backends.WalletDBCfg.OpenKVDB != nil,
			)

			rawConn, openErr := sql.Open(
				"sqlite", filepath.Join(
					tc.walletDir, lncfg.SqliteChainDBName,
				),
			)
			require.NoError(t, openErr)
			defer func() {
				require.NoError(t, rawConn.Close())
			}()

			var hasTable bool
			queryErr := rawConn.QueryRowContext(
				t.Context(),
				"SELECT EXISTS (SELECT 1 FROM sqlite_master "+
					"WHERE type = 'table' "+
					"AND name = 'walletdb_kv')",
			).Scan(&hasTable)
			require.NoError(t, queryErr)
			require.Equal(t, tc.expHasKVTable, hasTable)
		})
	}
}

// TestGetBackendsSqliteWalletSelectionError verifies that SQLite database
// configuration fails fast when legacy KV and opt-in native SQLite wallet
// states conflict.
func TestGetBackendsSqliteWalletSelectionError(t *testing.T) {
	sqlbase.Init(0)

	// Arrange: Prepare three conflicting directories: legacy wallet.db
	// with opt-in enabled, chain.sqlite KV wallet with opt-in enabled, and
	// wallet.sqlite present with opt-in disabled.
	ctx := t.Context()

	legacyBoltDir := t.TempDir()
	boltBackend, err := kvdb.GetBoltBackend(&kvdb.BoltBackendConfig{
		DBPath:         legacyBoltDir,
		DBFileName:     lncfg.WalletDBName,
		DBTimeout:      kvdb.DefaultDBTimeout,
		NoFreelistSync: true,
	})
	require.NoError(t, err)
	require.NoError(t, boltBackend.Close())

	legacySqliteKVDir := t.TempDir()
	legacyDB, err := kvdb.Open(
		kvdb.SqliteBackendName, ctx,
		&sqlite.Config{
			Timeout:     time.Minute,
			BusyTimeout: time.Minute,
		},
		legacySqliteKVDir, lncfg.SqliteChainDBName, lncfg.NSWalletDB,
	)
	require.NoError(t, err)
	err = walletdb.Update(legacyDB, func(tx walletdb.ReadWriteTx) error {
		_, bErr := tx.CreateTopLevelBucket(waddrmgr.NamespaceKey)

		return bErr
	})
	require.NoError(t, err)
	require.NoError(t, legacyDB.Close())

	existingNativeDir := t.TempDir()
	nativePath := filepath.Join(
		existingNativeDir, lncfg.SqliteWalletDBName,
	)
	require.NoError(t, os.WriteFile(nativePath, []byte("sqlite"), 0600))

	testCases := []struct {
		name               string
		walletDir          string
		useNativeSQLWallet bool
		expErrSubstr       string
	}{
		{
			name:               "opt-in rejects legacy bolt wallet",
			walletDir:          legacyBoltDir,
			useNativeSQLWallet: true,
			expErrSubstr:       "legacy bbolt wallet",
		},
		{
			name:               "opt-in rejects legacy sqlite kv",
			walletDir:          legacySqliteKVDir,
			useNativeSQLWallet: true,
			expErrSubstr:       "legacy sqlite KV wallet",
		},
		{
			name:               "default rejects native file",
			walletDir:          existingNativeDir,
			useNativeSQLWallet: false,
			expErrSubstr:       "--db.use-native-sql-wallet",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange: Configure db.backend=sqlite matching the
			// conflicting flag combination.
			dbCfg := lncfg.DefaultDB()
			dbCfg.Backend = lncfg.SqliteBackend
			dbCfg.UseNativeSQLWallet = tc.useNativeSQLWallet

			// Act: Attempt to resolve database backends.
			backends, err := dbCfg.GetBackends(
				t.Context(), t.TempDir(), tc.walletDir,
				t.TempDir(), false, false, btclog.Disabled,
			)

			// Assert: Verify GetBackends rejects the conflict.
			require.Nil(t, backends)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.expErrSubstr)
		})
	}
}
