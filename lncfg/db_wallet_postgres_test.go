//go:build kvdb_postgres

package lncfg_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/kvdb/postgres"
	"github.com/lightningnetwork/lnd/kvdb/sqlbase"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnmock"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/lightningnetwork/lnd/walletunlocker"
	"github.com/stretchr/testify/require"
)

// TestGetBackendsPostgresWalletSelectionSuccess verifies that PostgreSQL
// database configuration defaults to DBBackendKVDB and uses native PostgreSQL
// without creating KV wallet tables when opted in.
func TestGetBackendsPostgresWalletSelectionSuccess(t *testing.T) {
	sqlbase.Init(0)

	// Arrange: Isolate default and opt-in PostgreSQL selection.
	freshKVFix := sqldb.NewTestPgFixture(
		t, sqldb.DefaultPostgresFixtureLifetime,
	)
	t.Cleanup(func() {
		freshKVFix.TearDown(t)
	})
	freshNativeFix := sqldb.NewTestPgFixture(
		t, sqldb.DefaultPostgresFixtureLifetime,
	)
	t.Cleanup(func() {
		freshNativeFix.TearDown(t)
	})
	freshKVDsn := freshKVFix.GetConfig("test").Dsn
	freshNativeDsn := freshNativeFix.GetConfig("test").Dsn
	defaultMaxConns := lncfg.DefaultDB().Postgres.MaxConnections

	testCases := []struct {
		name               string
		dsn                string
		useNativeSQLWallet bool
		expBackend         wallet.DBBackend
		expDataSource      string
		expMaxConns        int
		expHasOpenKVDB     bool
	}{
		{
			name:               "fresh default selects kvdb",
			dsn:                freshKVDsn,
			useNativeSQLWallet: false,
			expBackend:         wallet.DBBackendKVDB,
			expDataSource:      "",
			expMaxConns:        0,
			expHasOpenKVDB:     true,
		},
		{
			name:               "fresh opt-in native postgres",
			dsn:                freshNativeDsn,
			useNativeSQLWallet: true,
			expBackend:         wallet.DBBackendPostgres,
			expDataSource:      freshNativeDsn,
			expMaxConns:        defaultMaxConns,
			expHasOpenKVDB:     false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange: Configure db.backend=postgres and opt-in
			// native SQL wallet toggle for tc.dsn.
			dbCfg := lncfg.DefaultDB()
			dbCfg.Backend = lncfg.PostgresBackend
			dbCfg.Postgres.Dsn = tc.dsn
			dbCfg.UseNativeSQLWallet = tc.useNativeSQLWallet

			// Act: Open database backends for the PostgreSQL DSN.
			backends, err := dbCfg.GetBackends(
				t.Context(), t.TempDir(), t.TempDir(),
				t.TempDir(), false, false, btclog.Disabled,
			)
			require.NoError(t, err)
			t.Cleanup(func() {
				for _, closeFn := range backends.CloseFuncs {
					require.NoError(t, closeFn())
				}
			})

			// Assert: Verify backend selection, connection pool
			// propagation, and information_schema absence of the
			// walletdb_kv table on fresh DSNs.
			require.Equal(
				t, tc.expBackend, backends.WalletDBCfg.Backend,
			)
			require.Equal(
				t, tc.expDataSource,
				backends.WalletDBCfg.DataSource,
			)
			require.Equal(
				t, tc.expMaxConns,
				backends.WalletDBCfg.MaxConnections,
			)
			require.Equal(
				t, tc.expHasOpenKVDB,
				backends.WalletDBCfg.OpenKVDB != nil,
			)

			rawConn, openErr := sql.Open("pgx", tc.dsn)
			require.NoError(t, openErr)
			defer func() {
				require.NoError(t, rawConn.Close())
			}()

			var hasTable bool
			queryErr := rawConn.QueryRowContext(
				t.Context(),
				"SELECT EXISTS (SELECT 1 FROM "+
					"information_schema.tables "+
					"WHERE table_schema = 'public' "+
					"AND table_name = 'walletdb_kv')",
			).Scan(&hasTable)
			require.NoError(t, queryErr)
			require.False(t, hasTable)
		})
	}
}

// TestGetBackendsPostgresWalletSelectionError verifies that PostgreSQL database
// configuration fails fast when opting in alongside a legacy KV wallet or when
// running with the opt-in disabled alongside an existing native PostgreSQL
// wallet schema.
func TestGetBackendsPostgresWalletSelectionError(t *testing.T) {
	sqlbase.Init(0)

	// Arrange: Use separate DSNs for a legacy KV wallet and an initialized
	// native wallet schema so each wrong-mode conflict is isolated.
	legacyFix := sqldb.NewTestPgFixture(
		t, sqldb.DefaultPostgresFixtureLifetime,
	)
	t.Cleanup(func() {
		legacyFix.TearDown(t)
	})
	existingNativeFix := sqldb.NewTestPgFixture(
		t, sqldb.DefaultPostgresFixtureLifetime,
	)
	t.Cleanup(func() {
		existingNativeFix.TearDown(t)
	})

	legacyDsn := legacyFix.GetConfig("test").Dsn
	existingNativeDsn := existingNativeFix.GetConfig("test").Dsn

	legacyDB, err := kvdb.Open(
		kvdb.PostgresBackendName, t.Context(),
		&postgres.Config{
			Dsn:     legacyDsn,
			Timeout: time.Minute,
		},
		lncfg.NSWalletDB,
	)
	require.NoError(t, err)
	err = walletdb.Update(legacyDB, func(tx walletdb.ReadWriteTx) error {
		_, bErr := tx.CreateTopLevelBucket(waddrmgr.NamespaceKey)

		return bErr
	})
	require.NoError(t, err)
	require.NoError(t, legacyDB.Close())

	nativeChain := &lnmock.MockChain{}
	nativeMgr, err := wallet.NewManager(t.Context(), wallet.ManagerConfig{
		Backend:     wallet.DBBackendPostgres,
		DataSource:  existingNativeDsn,
		ChainParams: chaincfg.RegressionNetParams,
		ChainSource: nativeChain,
	})
	require.NoError(t, err)
	_, err = nativeMgr.Start(t.Context())
	require.NoError(t, err)
	require.NoError(t, nativeMgr.Stop())
	nativeChain.AssertExpectations(t)

	testCases := []struct {
		name               string
		dsn                string
		walletDir          string
		useNativeSQLWallet bool
		expErrSubstr       string
	}{
		{
			name:               "opt-in rejects legacy postgres kv",
			dsn:                legacyDsn,
			walletDir:          t.TempDir(),
			useNativeSQLWallet: true,
			expErrSubstr:       "legacy postgres KV wallet",
		},
		{
			name:               "default rejects native postgres",
			dsn:                existingNativeDsn,
			walletDir:          t.TempDir(),
			useNativeSQLWallet: false,
			expErrSubstr:       "--db.use-native-sql-wallet",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange: Configure db.backend=postgres with
			// tc.useNativeSQLWallet for tc.dsn and tc.walletDir.
			dbCfg := lncfg.DefaultDB()
			dbCfg.Backend = lncfg.PostgresBackend
			dbCfg.Postgres.Dsn = tc.dsn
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

// TestNativePostgresWalletDiscoveryMissing verifies that checking an
// uninitialized native PostgreSQL wallet leaves its schema absent.
func TestNativePostgresWalletDiscoveryMissing(t *testing.T) {
	// Arrange: Point the unlocker at a disposable DSN on which no wallet
	// manager has claimed the btcwallet schema.
	fixture := sqldb.NewTestPgFixture(
		t, sqldb.DefaultPostgresFixtureLifetime,
	)
	t.Cleanup(func() {
		fixture.TearDown(t)
	})
	dsn := fixture.GetConfig("test").Dsn
	params := &chaincfg.RegressionNetParams
	chainSrc := &lnmock.MockChain{}
	t.Cleanup(func() { chainSrc.AssertExpectations(t) })
	service := walletunlocker.New(params, nil, false, "")
	service.SetManagerConfig(wallet.ManagerConfig{
		Backend:     wallet.DBBackendPostgres,
		DataSource:  dsn,
		ChainParams: *params,
		ChainSource: chainSrc,
	})

	// Act: Query discovery and attempt to unlock the absent wallet.
	exists, err := service.WalletExists()
	require.NoError(t, err)
	_, _, _, err = service.LoadAndUnlockManaged(nil, nil, 0)

	// Assert: Both calls report the absent wallet and leave the schema
	// unclaimed, so default startup can still select legacy KVDB.
	require.False(t, exists)
	require.ErrorContains(t, err, "wallet not found")
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var hasSchema bool
	err = db.QueryRowContext(
		t.Context(), "SELECT to_regnamespace('btcwallet') IS NOT NULL",
	).Scan(&hasSchema)
	require.NoError(t, err)
	require.False(t, hasSchema)
}
