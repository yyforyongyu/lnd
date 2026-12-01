package lncfg_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnmock"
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

// TestGetBackendsBoltWalletSelectionSuccess verifies that bbolt database
// configuration keeps selecting DBBackendKVDB for both fresh directories and
// directories containing an existing wallet.db file.
func TestGetBackendsBoltWalletSelectionSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Prepare a fresh wallet directory and a directory with an
	// existing bbolt wallet.db file.
	freshWalletDir := t.TempDir()
	legacyWalletDir := t.TempDir()

	legacyBolt, err := kvdb.GetBoltBackend(&kvdb.BoltBackendConfig{
		DBPath:         legacyWalletDir,
		DBFileName:     lncfg.WalletDBName,
		DBTimeout:      kvdb.DefaultDBTimeout,
		NoFreelistSync: true,
	})
	require.NoError(t, err)
	require.NoError(t, legacyBolt.Close())

	testCases := []struct {
		name      string
		walletDir string
	}{
		{
			name:      "fresh directory selects kvdb",
			walletDir: freshWalletDir,
		},
		{
			name:      "existing wallet db selects kvdb",
			walletDir: legacyWalletDir,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Construct a default bolt DB configuration.
			dbCfg := lncfg.DefaultDB()
			chanDir := t.TempDir()
			towerDir := t.TempDir()

			// Act: Resolve database backends for tc.walletDir.
			backends, err := dbCfg.GetBackends(
				t.Context(), chanDir, tc.walletDir, towerDir,
				false, false, btclog.Disabled,
			)
			require.NoError(t, err)
			t.Cleanup(func() {
				for _, closeFn := range backends.CloseFuncs {
					require.NoError(t, closeFn())
				}
			})

			// Assert: Verify KVDB backend and OpenKVDB callback.
			require.Equal(
				t, wallet.DBBackendKVDB,
				backends.WalletDBCfg.Backend,
			)
			require.Empty(t, backends.WalletDBCfg.DataSource)
			require.NotNil(t, backends.WalletDBCfg.OpenKVDB)
		})
	}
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

// TestSignetManagerConfigDigestSuccess verifies that SignetChallengeDigest
// matches chaincfg.CustomSignetParams and passes wallet.NewManager validation
// for both the 71-byte default challenge and a custom challenge >= 253 bytes.
func TestSignetManagerConfigDigestSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Build a 260-byte custom Signet challenge exceeding Bitcoin's
	// 253-byte CompactSize threshold alongside the 71-byte default.
	customChallenge := bytes.Repeat([]byte{0x51}, 260)

	testCases := []struct {
		name      string
		challenge []byte
	}{
		{
			name:      "default 71-byte signet challenge",
			challenge: chaincfg.DefaultSignetChallenge,
		},
		{
			name:      "custom 260-byte signet challenge",
			challenge: customChallenge,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Derive custom Signet chain parameters and
			// compute the challenge digest for native SQLite.
			params := chaincfg.CustomSignetParams(
				tc.challenge, nil,
			)
			digest := lncfg.SignetChallengeDigest(tc.challenge)
			chainSrc := &lnmock.MockChain{}

			mgrCfg := wallet.ManagerConfig{
				Backend: wallet.DBBackendSQLite,
				DataSource: filepath.Join(
					t.TempDir(), lncfg.SqliteWalletDBName,
				),
				ChainParams:           params,
				ChainSource:           chainSrc,
				SignetChallengeDigest: digest,
			}

			// Act: Construct and start wallet.Manager with the
			// computed SignetChallengeDigest.
			ctx := t.Context()
			mgr, err := wallet.NewManager(ctx, mgrCfg)
			require.NoError(t, err)

			wallets, startErr := mgr.Start(ctx)
			require.NoError(t, startErr)
			require.NoError(t, mgr.Stop())

			// Assert: Verify wallet.Manager started cleanly with
			// the computed digest and empty wallet set.
			require.Empty(t, wallets)
			chainSrc.AssertExpectations(t)
		})
	}
}
