package btcwallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	bwmock "github.com/btcsuite/btcwallet/bwtest/mock"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/snacl"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightninglabs/neutrino"
	"github.com/lightninglabs/neutrino/blockntfns"
	"github.com/lightninglabs/neutrino/headerfs"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnmock"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// newGenesisMockChain adds the chain lifecycle expectations owned by
// the regtest wallet fixtures to btcwallet's genesis mock.
func newGenesisMockChain(t testing.TB) *bwmock.Chain {
	t.Helper()

	chainSrc := bwmock.NewGenesisChain(t, true)
	chainSrc.On("Start", mock.Anything).Return(nil).Once()
	chainSrc.On("Stop").Return().Once()
	chainSrc.On("WaitForShutdown").Return().Once()

	return chainSrc
}

// derivePrivKeyByBIP32PathForTest resolves path via BtcWallet.resolveBIP32Path
// and derives the corresponding private key from the internal wallet for test
// fixtures.
func derivePrivKeyByBIP32PathForTest(w *BtcWallet,
	path []uint32) (*btcec.PrivateKey, error) {

	ctx := context.Background()

	walletPath, err := w.resolveBIP32Path(path)
	if err != nil {
		return nil, err
	}

	privKey, err := w.derivePrivKeyByBIP32Path(ctx, walletPath)
	if err != nil {
		return nil, err
	}

	return privKey, nil
}

// newSQLiteUnitTestWallet creates and starts an unlocked SQLite-backed
// BtcWallet in t.TempDir() using MockChain for fast unit tests.
func newSQLiteUnitTestWallet(t *testing.T) *BtcWallet {
	t.Helper()

	params := &chaincfg.RegressionNetParams
	chainSrc := newGenesisMockChain(t)
	mgrCfg := wallet.ManagerConfig{
		Backend:    wallet.DBBackendSQLite,
		DataSource: filepath.Join(t.TempDir(), "wallet.sqlite"),
	}
	cfg := Config{
		PrivatePass:   []byte("unit-test-pass"),
		HdSeed:        seedBytes,
		NetParams:     params,
		CoinType:      params.HDCoinType,
		ChainSource:   chainSrc,
		ManagerConfig: &mgrCfg,
	}

	w, err := New(cfg, blockcache.NewBlockCache(1024))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, w.Stop())
	})

	require.NoError(t, w.Start())

	return w
}

// TestMapLeaseErrorUnknownOutputError verifies that LeaseOutput translates
// managed wallet unknown-output errors onto the wtxmgr.ErrUnknownOutput
// sentinel expected by callers.
func TestMapLeaseErrorUnknownOutputError(t *testing.T) {
	t.Parallel()

	// Arrange: Create an initialized SQLite wallet with no UTXOs.
	w := newSQLiteUnitTestWallet(t)

	// Act: Attempt to lease an unknown output.
	_, err := w.LeaseOutput(
		wtxmgr.LockID{1}, wire.OutPoint{Index: 7}, time.Minute,
	)

	// Assert: Verify wtxmgr.ErrUnknownOutput is returned.
	require.ErrorIs(t, err, wtxmgr.ErrUnknownOutput)
}

// neutrinoTipMock replaces the tip snapshot and feed used by startup.
type neutrinoTipMock struct {
	neutrino.ChainSource
	mock.Mock
}

// BestBlock returns the tip visible at the requested snapshot.
func (m *neutrinoTipMock) BestBlock() (*headerfs.BlockStamp, error) {
	args := m.Called()
	tip, _ := args.Get(0).(*headerfs.BlockStamp)

	return tip, args.Error(1)
}

// Subscribe supplies the ordered feed that delivers subsequent chain tips.
func (m *neutrinoTipMock) Subscribe(height uint32) (*blockntfns.Subscription,
	error) {

	args := m.Called(height)
	sub, _ := args.Get(0).(*blockntfns.Subscription)

	return sub, args.Error(1)
}

// TestWaitForNeutrinoSync verifies that reorgs cannot use an obsolete fresh
// tip to finish startup. A stale wait ends on cancellation or wallet stop.
func TestWaitForNeutrinoSync(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		wantErr error
	}{
		{
			name: "fresh tip after reorgs",
		},
		{
			name:    "canceled",
			wantErr: context.Canceled,
		},
		{
			name:    "wallet stopped",
			wantErr: wallet.ErrWalletStopped,
		},
	}
	for _, tc := range cases {
		run := func(t *testing.T) {
			// Arrange a stale initial snapshot and an
			// ordered feed whose release we can verify.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			tipTime := time.Now().Add(-3 * time.Hour)
			staleHeader := wire.BlockHeader{Timestamp: tipTime}
			freshHeader := wire.BlockHeader{Timestamp: time.Now()}
			connect := blockntfns.NewBlockConnected(freshHeader, 2)
			events := make(chan blockntfns.BlockNtfn, 2)
			txs := make(chan *wallet.TxEvent)
			release := make(chan struct{}, 1)
			defer close(release)
			source := &neutrinoTipMock{}
			enrolled := source.On("Subscribe", uint32(0)).
				Return(&blockntfns.Subscription{
					Notifications: events,
					Cancel: func() {
						source.MethodCalled("Cancel")
					},
				}, nil).Once()
			source.On("BestBlock").Return(
				&headerfs.BlockStamp{Timestamp: tipTime}, nil,
			).Once().NotBefore(enrolled)
			if tc.wantErr == nil {
				expectTip := func(ts time.Time) *mock.Call {
					return source.On("BestBlock").Return(
						&headerfs.BlockStamp{
							Timestamp: ts,
						}, nil,
					).Once()
				}
				// Hold the first readiness call across a reorg.
				firstReady := source.On("WaitForSync", ctx).
					Return(nil).Once().
					Run(func(mock.Arguments) { <-release })
				secondReady := source.On("WaitForSync", ctx).
					Return(nil).Once()
				mock.InOrder(
					expectTip(tipTime),
					expectTip(freshHeader.Timestamp),
					firstReady,
					expectTip(tipTime),
					expectTip(freshHeader.Timestamp),
					secondReady,
					expectTip(freshHeader.Timestamp),
				)
			}
			source.On("Cancel").Return().Once()
			t.Cleanup(func() { source.AssertExpectations(t) })

			// Act by waiting on the stale tip before canceling,
			// stopping the wallet, or delivering the reorgs.
			waitForWallet := func(waitCtx context.Context) error {
				return source.MethodCalled(
					"WaitForSync", waitCtx,
				).Error(0)
			}
			result := make(chan error, 1)
			go func() {
				result <- waitForNeutrinoSync(
					ctx, source, waitForWallet, txs,
				)
			}()
			synctest.Wait()

			// Assert the wait blocks on the stale tip. Wallet
			// shutdown must release it with the chain feed open.
			require.Empty(t, result)
			switch {
			case errors.Is(tc.wantErr, context.Canceled):
				cancel()
			case errors.Is(tc.wantErr, wallet.ErrWalletStopped):
				close(txs)
			default:
				disconnect := blockntfns.NewBlockDisconnected(
					freshHeader, 2, staleHeader,
				)

				// Check the current tip after the detach.
				events <- connect
				events <- disconnect
				synctest.Wait()
				require.Empty(t, result)

				// The fresh snapshot starts readiness. Undo
				// that tip before releasing the wallet call.
				events <- connect
				synctest.Wait()
				events <- disconnect
				release <- struct{}{}
				synctest.Wait()
				require.Empty(t, result)

				events <- connect
			}
			require.ErrorIs(t, <-result, tc.wantErr)
		}
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, run)
		})
	}
}

// TestIsSyncedWalletNotSyncedSuccess verifies that checkWalletSynced reports
// unsynced wallets as false and returns the chain tip header timestamp for
// catch-up progress reporting.
func TestIsSyncedWalletNotSyncedSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Configure a lagging wallet snapshot and mock the chain tip
	// lookup needed during catch-up.
	bestHash := chainhash.Hash{1}
	otherHash := chainhash.Hash{2}
	now := time.Unix(1_700_000_000, 0)
	tipTime := now.Add(time.Hour)

	chainBackend := &lnmock.MockChain{}
	chainBackend.On("GetBestBlock").Return(
		&bestHash, int32(10), nil,
	).Once()
	chainBackend.On("GetBlockHeader", &bestHash).Return(
		&wire.BlockHeader{Timestamp: tipTime}, nil,
	).Once()

	info := &wallet.SyncInfo{
		Synced: false,
		SyncedTo: waddrmgr.BlockStamp{
			Hash:      otherHash,
			Height:    9,
			Timestamp: now,
		},
	}

	// Act: Evaluate sync status from the controller's live snapshot
	// while the wallet lags behind the chain tip.
	synced, bestTs, err := checkWalletSynced(info, chainBackend)

	// Assert: Verify false is returned with the chain tip timestamp.
	require.NoError(t, err)
	require.False(t, synced)
	require.Equal(t, tipTime.Unix(), bestTs)
	chainBackend.AssertExpectations(t)
}

// TestIsSyncedHeaderFreshnessSuccess ensures that checkWalletSynced checks the
// 2-hour freshness window directly against SyncedTo.Hash without issuing a
// duplicate GetBestBlock call when the controller already reports synced.
func TestIsSyncedHeaderFreshnessSuccess(t *testing.T) {
	t.Parallel()

	bestHash := chainhash.Hash{1}
	now := time.Now()

	testCases := []struct {
		name      string
		hdrTime   time.Time
		expSynced bool
	}{
		{
			name:      "fresh header reports synced",
			hdrTime:   now,
			expSynced: true,
		},
		{
			name:      "stale header reports unsynced",
			hdrTime:   now.Add(-3 * time.Hour),
			expSynced: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Mock only GetBlockHeader on the synced tip
			// hash to assert no duplicate GetBestBlock is called.
			chainBackend := &lnmock.MockChain{}
			chainBackend.On("GetBlockHeader", &bestHash).Return(
				&wire.BlockHeader{Timestamp: tc.hdrTime}, nil,
			).Once()

			info := &wallet.SyncInfo{
				Synced: true,
				SyncedTo: waddrmgr.BlockStamp{
					Hash:      bestHash,
					Height:    10,
					Timestamp: tc.hdrTime,
				},
			}

			// Act: Evaluate sync status for the synced snapshot.
			synced, bestTs, err := checkWalletSynced(
				info, chainBackend,
			)

			// Assert: Verify freshness verdict and timestamp match
			// expectations.
			require.NoError(t, err)
			require.Equal(t, tc.expSynced, synced)
			require.Equal(t, tc.hdrTime.Unix(), bestTs)
			chainBackend.AssertExpectations(t)
		})
	}
}

// TestWalletTxDetailToLnwalletSuccess verifies that walletTxDetailToLnwallet
// preserves owned and foreign previous outpoint flags, output details, and
// optional confirmation block metadata.
func TestWalletTxDetailToLnwalletSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Pre-configure an unconfirmed mixed-ownership tx fixture
	// (whose fee is left zero by btcwallet when any input is foreign) and
	// a confirmed tx fixture whose block timestamp overrides receipt time.
	ourAddr, err := address.NewAddressWitnessPubKeyHash(
		make([]byte, 20), &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	ourPkScript, err := txscript.PayToAddrScript(ourAddr)
	require.NoError(t, err)
	const ourOutType = txscript.WitnessV0PubKeyHashTy
	ourAddrs := []address.Address{ourAddr}

	in1Op := wire.OutPoint{Hash: chainhash.Hash{0x01}, Index: 0}
	in2Op := wire.OutPoint{Hash: chainhash.Hash{0x02}, Index: 1}
	mixedTx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: in1Op},
			{PreviousOutPoint: in2Op},
		},
		TxOut: []*wire.TxOut{{
			Value:    42_000,
			PkScript: ourPkScript,
		}},
	}
	var rawMixed bytes.Buffer
	require.NoError(t, mixedTx.Serialize(&rawMixed))
	mixedRawTx := rawMixed.Bytes()
	mixedHash := mixedTx.TxHash()

	in3Op := wire.OutPoint{Hash: chainhash.Hash{0x03}, Index: 0}
	confirmedTx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: in3Op},
		},
		TxOut: []*wire.TxOut{{
			Value:    10_000,
			PkScript: ourPkScript,
		}},
	}
	var rawConfirmed bytes.Buffer
	require.NoError(t, confirmedTx.Serialize(&rawConfirmed))
	confirmedRawTx := rawConfirmed.Bytes()
	confirmedHash := confirmedTx.TxHash()

	blockHash := chainhash.Hash{0xbb}
	receivedAt := time.Unix(1_700_000_000, 0)

	testCases := []struct {
		name      string
		detail    *wallet.TxDetail
		expResult *lnwallet.TransactionDetail
	}{
		{
			name: "unconfirmed mixed owned and foreign prevouts",
			detail: &wallet.TxDetail{
				Hash:         mixedHash,
				Value:        42_000,
				Fee:          0,
				ReceivedTime: receivedAt,
				RawTx:        mixedRawTx,
				Label:        "mixed-inputs",
				PrevOuts: []wallet.PrevOut{
					{
						OutPoint: in1Op,
						IsOurs:   true,
					},
					{
						OutPoint: in2Op,
						IsOurs:   false,
					},
				},
				Outputs: []wallet.Output{
					{
						Type:      ourOutType,
						Addresses: ourAddrs,
						Index:     0,
						Amount:    42_000,
						PkScript:  ourPkScript,
						IsOurs:    true,
					},
				},
			},
			expResult: &lnwallet.TransactionDetail{
				Hash:      mixedHash,
				Value:     42_000,
				TotalFees: 0,
				Timestamp: receivedAt.Unix(),
				RawTx:     mixedRawTx,
				Label:     "mixed-inputs",
				PreviousOutpoints: []lnwallet.PreviousOutPoint{
					{
						OutPoint:    in1Op.String(),
						IsOurOutput: true,
					},
					{
						OutPoint:    in2Op.String(),
						IsOurOutput: false,
					},
				},
				OutputDetails: []lnwallet.OutputDetail{
					{
						OutputType:   ourOutType,
						Addresses:    ourAddrs,
						OutputIndex:  0,
						Value:        42_000,
						PkScript:     ourPkScript,
						IsOurAddress: true,
					},
				},
			},
		},
		{
			name: "confirmed block overrides timestamp",
			detail: &wallet.TxDetail{
				Hash:          confirmedHash,
				Value:         10_000,
				Confirmations: 3,
				ReceivedTime:  receivedAt,
				RawTx:         confirmedRawTx,
				PrevOuts: []wallet.PrevOut{{
					OutPoint: in3Op,
					IsOurs:   false,
				}},
				Outputs: []wallet.Output{{
					Type:      ourOutType,
					Addresses: ourAddrs,
					Index:     0,
					Amount:    10_000,
					PkScript:  ourPkScript,
					IsOurs:    true,
				}},
				Block: &wallet.BlockDetails{
					Hash:      blockHash,
					Height:    120,
					Timestamp: 1_700_000_600,
				},
			},
			expResult: &lnwallet.TransactionDetail{
				Hash:             confirmedHash,
				Value:            10_000,
				NumConfirmations: 3,
				BlockHash:        &blockHash,
				BlockHeight:      120,
				Timestamp:        1_700_000_600,
				RawTx:            confirmedRawTx,
				PreviousOutpoints: []lnwallet.PreviousOutPoint{
					{
						OutPoint:    in3Op.String(),
						IsOurOutput: false,
					},
				},
				OutputDetails: []lnwallet.OutputDetail{{
					OutputType:   ourOutType,
					Addresses:    ourAddrs,
					OutputIndex:  0,
					Value:        10_000,
					PkScript:     ourPkScript,
					IsOurAddress: true,
				}},
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			// Act: Convert the managed wallet detail into an
			// lnwallet.TransactionDetail.
			got := walletTxDetailToLnwallet(testCase.detail)

			// Assert: Verify per-input ownership flags, output
			// details, and confirmed block timestamp override match
			// expected values.
			require.Equal(t, testCase.expResult, got)
		})
	}
}

// TestTransactionDetailsPage verifies the bounds returned for transaction
// pagination, including requests that would overflow with uint32 addition.
func TestTransactionDetailsPage(t *testing.T) {
	t.Parallel()

	txDetails := []*lnwallet.TransactionDetail{{}, {}, {}, {}}

	testCases := []struct {
		name          string
		offset        uint32
		limit         uint32
		expectedPage  []*lnwallet.TransactionDetail
		expectedFirst uint64
		expectedLast  uint64
	}{
		{
			name:          "zero limit returns remainder",
			offset:        1,
			expectedPage:  txDetails[1:],
			expectedFirst: 1,
			expectedLast:  3,
		},
		{
			name:          "limit selects page",
			offset:        1,
			limit:         2,
			expectedPage:  txDetails[1:3],
			expectedFirst: 1,
			expectedLast:  2,
		},
		{
			name:          "limit exceeds remainder",
			offset:        2,
			limit:         10,
			expectedPage:  txDetails[2:],
			expectedFirst: 2,
			expectedLast:  3,
		},
		{
			name:          "offset plus limit exceeds uint32",
			offset:        1,
			limit:         math.MaxUint32,
			expectedPage:  txDetails[1:],
			expectedFirst: 1,
			expectedLast:  3,
		},
		{
			name:         "offset equals transaction count",
			offset:       uint32(len(txDetails)),
			limit:        1,
			expectedPage: []*lnwallet.TransactionDetail{},
		},
		{
			name:         "maximum offset",
			offset:       math.MaxUint32,
			limit:        1,
			expectedPage: []*lnwallet.TransactionDetail{},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			page, first, last := transactionDetailsPage(
				txDetails, testCase.offset, testCase.limit,
			)

			require.Equal(t, testCase.expectedPage, page)
			require.Equal(t, testCase.expectedFirst, first)
			require.Equal(t, testCase.expectedLast, last)
		})
	}
}

// mockTxPublisher mocks base.TxPublisher for adapter forwarding tests.
type mockTxPublisher struct {
	ManagedWallet
	mock.Mock
}

// CheckMempoolAcceptance records a mempool acceptance preflight call.
func (m *mockTxPublisher) CheckMempoolAcceptance(ctx context.Context,
	tx *wire.MsgTx) error {

	args := m.Called(ctx, tx)

	return args.Error(0)
}

// TestCheckMempoolAcceptance verifies that CheckMempoolAcceptance forwards the
// tx to the wallet's TxPublisher and propagates acceptance and rejection
// outcomes.
func TestCheckMempoolAcceptance(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		mockErr error
		expErr  error
	}{
		{
			name:    "accepted",
			mockErr: nil,
			expErr:  nil,
		},
		{
			name:    "rejected",
			mockErr: chain.ErrInsufficientFee,
			expErr:  chain.ErrInsufficientFee,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Build a BtcWallet with a wallet mock
			// configured to return tc.mockErr once for the tx.
			publisher := &mockTxPublisher{}
			w := &BtcWallet{
				wallet: publisher,
			}
			tx := wire.NewMsgTx(2)
			publisher.On("CheckMempoolAcceptance",
				mock.Anything, tx,
			).Return(tc.mockErr).Once()

			// Act: Forward the mempool acceptance check.
			err := w.CheckMempoolAcceptance(tx)

			// Assert: Verify the returned verdict matches tc.expErr
			// and the publisher mock expectation was satisfied.
			require.ErrorIs(t, err, tc.expErr)
			publisher.AssertExpectations(t)
		})
	}
}

// TestFetchTxSuccess verifies that BtcWallet.FetchTx maps missing wallet txns
// to (nil, nil) per the WalletController.FetchTx contract and returns the
// matching tx when present.
func TestFetchTxSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Start a wallet and publish one valid tx paying an owned
	// P2WPKH address so FetchTx can query both missing and stored txids.
	w := newSQLiteUnitTestWallet(t)
	mockChain, ok := w.chain.(*bwmock.Chain)
	require.True(t, ok)
	mockChain.On("NotifyReceived", mock.Anything).Return(nil).Maybe()

	addr, err := w.NewAddress(
		lnwallet.WitnessPubKey, false, lnwallet.DefaultAccountName,
	)
	require.NoError(t, err)

	pkScript, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	existingTx := wire.NewMsgTx(2)
	existingTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{0x11},
			Index: 0,
		},
	})
	existingTx.AddTxOut(wire.NewTxOut(10_000, pkScript))
	txHash := existingTx.TxHash()

	var rawTx bytes.Buffer
	require.NoError(t, existingTx.Serialize(&rawTx))

	canonicalTx := wire.NewMsgTx(2)
	err = canonicalTx.Deserialize(bytes.NewReader(rawTx.Bytes()))
	require.NoError(t, err)

	acceptResults := []*btcjson.TestMempoolAcceptResult{{
		Txid:    txHash.String(),
		Allowed: true,
	}}
	mockChain.On("TestMempoolAccept",
		[]*wire.MsgTx{existingTx}, float64(0),
	).Return(acceptResults, nil).Once()
	mockChain.On("SendRawTransaction",
		existingTx, false,
	).Return(&txHash, nil).Once()

	// Allow optional startup rebroadcast of the DB-deserialized unmined
	// tx if syncer enters live mode after PublishTransaction.
	mockChain.On("TestMempoolAccept",
		[]*wire.MsgTx{canonicalTx}, float64(0),
	).Return(acceptResults, nil).Maybe()
	mockChain.On("SendRawTransaction",
		canonicalTx, false,
	).Return(&txHash, nil).Maybe()

	require.NoError(t, w.PublishTransaction(existingTx, ""))

	testCases := []struct {
		name   string
		txHash chainhash.Hash
		expTx  *wire.MsgTx
	}{
		{
			name:   "missing tx returns nil",
			txHash: chainhash.Hash{0xaa},
			expTx:  nil,
		},
		{
			name:   "found tx returns stored tx",
			txHash: txHash,
			expTx:  canonicalTx,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Call FetchTx with the case's txid to verify missing
			// vs stored tx lookup behavior.
			gotTx, err := w.FetchTx(tc.txHash)

			// Confirm FetchTx returns no error and matches the
			// expected nil or stored tx.
			require.NoError(t, err)
			require.Equal(t, tc.expTx, gotTx)
		})
	}
}

// TestFetchTxError verifies that BtcWallet.FetchTx propagates unexpected
// backend lookup errors unchanged.
func TestFetchTxError(t *testing.T) {
	t.Parallel()

	// Create a wallet and stop its manager so FetchTx hits a stopped-wallet
	// failure rather than a missing-tx result.
	w := newSQLiteUnitTestWallet(t)
	require.NoError(t, w.manager.Stop())

	// Query FetchTx against the stopped wallet manager to trigger the
	// backend error path.
	gotTx, err := w.FetchTx(chainhash.Hash{0xbb})

	// Verify FetchTx returns a nil tx alongside wallet.ErrWalletStopped.
	require.Nil(t, gotTx)
	require.ErrorIs(t, err, wallet.ErrWalletStopped)
}

var fastScryptTestOnce sync.Once

// configureFastScryptForTest configures fast scrypt parameters once for wallet
// unit tests so global waddrmgr key-gen hooks remain race-free.
func configureFastScryptForTest() {
	fastScryptTestOnce.Do(func() {
		fastScrypt := waddrmgr.FastScryptOptions
		keyGen := func(passphrase *[]byte,
			_ *waddrmgr.ScryptOptions) (*snacl.SecretKey, error) {

			return snacl.NewSecretKey(
				passphrase, fastScrypt.N, fastScrypt.R,
				fastScrypt.P,
			)
		}
		waddrmgr.SetSecretKeyGen(keyGen)
		waddrmgr.DefaultScryptOptions = fastScrypt
	})
}

// TestMigrateWatchOnlyKVDBPurgesKeysSuccess verifies that reopening a spendable
// KVDB wallet with WatchOnly and MigrateWatchOnly converts the wallet inside
// btcwallet.New before InternalWallet() is captured by BtcWalletKeyRing,
// preserving KeyFamilyNodeKey public-key derivation while purging private keys.
func TestMigrateWatchOnlyKVDBPurgesKeysSuccess(t *testing.T) {
	// Arrange: Configure fast scrypt, create a spendable legacy bbolt
	// wallet, and record the expected KeyFamilyNodeKey public key before
	// migrating to watch-only.
	configureFastScryptForTest()

	seedBytes, err := hex.DecodeString("4a7611b6979ba7c4bc5c5cd2239b2973")
	require.NoError(t, err)

	pubPass := []byte("kvdb-migrate-pub-pass")
	privPass := []byte("kvdb-migrate-priv-pass")
	params := &chaincfg.RegressionNetParams
	boltDir := t.TempDir()

	loader := wallet.NewLoader(params, boltDir, true, time.Minute, 0)
	_, err = loader.CreateNewWallet(
		pubPass, privPass, seedBytes, time.Time{},
	)
	require.NoError(t, err)
	require.NoError(t, loader.UnloadWallet())
	require.FileExists(t, filepath.Join(boltDir, "wallet.db"))

	boltCfg := &kvdb.BoltBackendConfig{
		DBPath:     boltDir,
		DBFileName: "wallet.db",
		DBTimeout:  kvdb.DefaultDBTimeout,
	}

	mgrCfg := wallet.ManagerConfig{
		Backend: wallet.DBBackendKVDB,
		OpenKVDB: func(openCtx context.Context) (
			walletdb.DB, error) {

			if err := openCtx.Err(); err != nil {
				return nil, err
			}

			return kvdb.GetBoltBackend(boltCfg)
		},
	}

	nodeKeyLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyNodeKey,
		Index:  0,
	}

	refChain := newGenesisMockChain(t)
	refWC, err := New(Config{
		PrivatePass:   privPass,
		PublicPass:    pubPass,
		NetParams:     params,
		CoinType:      params.HDCoinType,
		ChainSource:   refChain,
		ManagerConfig: &mgrCfg,
	}, blockcache.NewBlockCache(1024))
	require.NoError(t, err)
	require.NoError(t, refWC.Start())

	refKeyRing := keychain.NewBtcWalletKeyRing(
		refWC.InternalWallet(), params.HDCoinType,
	)
	expectedNodeDesc, err := refKeyRing.DeriveKey(nodeKeyLoc)
	require.NoError(t, err)
	require.NoError(t, refWC.Stop())

	// Act: Reopen with WatchOnly and MigrateWatchOnly, bind
	// BtcWalletKeyRing to wc.InternalWallet() immediately after New and
	// before Start(), then start wc and derive KeyFamilyNodeKey index 0.
	chainSrc := newGenesisMockChain(t)
	wc, err := New(Config{
		PrivatePass:      privPass,
		PublicPass:       pubPass,
		NetParams:        params,
		CoinType:         params.HDCoinType,
		ChainSource:      chainSrc,
		ManagerConfig:    &mgrCfg,
		WatchOnly:        true,
		MigrateWatchOnly: true,
	}, blockcache.NewBlockCache(1024))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, wc.Stop())
	})

	keyRing := keychain.NewBtcWalletKeyRing(
		wc.InternalWallet(), params.HDCoinType,
	)
	require.NoError(t, wc.Start())

	nodeDesc, err := keyRing.DeriveKey(nodeKeyLoc)
	require.NoError(t, err)

	_, privErr := keyRing.DerivePrivKey(keychain.KeyDescriptor{
		KeyLocator: nodeKeyLoc,
	})

	// Assert: Verify watch-only state, public-key parity, and purged
	// private-key material.
	expectedPubHex := hex.EncodeToString(
		expectedNodeDesc.PubKey.SerializeCompressed(),
	)
	actualPubHex := hex.EncodeToString(
		nodeDesc.PubKey.SerializeCompressed(),
	)
	require.True(t, wc.InternalWallet().IsWatchOnly())
	require.Equal(t, expectedPubHex, actualPubHex)
	require.Error(t, privErr)
}

// TestMigrateWatchOnlyKVDBDataSourceRetry verifies that a failed migration
// releases the Bolt file so a retry can convert the same wallet.
func TestMigrateWatchOnlyKVDBDataSourceRetry(t *testing.T) {
	// Arrange: Create a spendable legacy wallet and give New a file-backed
	// config. A short open timeout makes a leaked Bolt lock fail promptly.
	params := &chaincfg.RegressionNetParams
	boltDir := t.TempDir()
	pubPass := []byte("migration-public")
	privPass := []byte("migration-private")
	const boltTimeout = 500 * time.Millisecond
	loader := wallet.NewLoader(params, boltDir, true, boltTimeout, 0)
	_, err := loader.CreateNewWallet(
		pubPass, privPass, seedBytes, time.Time{},
	)
	require.NoError(t, err)
	require.NoError(t, loader.UnloadWallet())

	mgrCfg := wallet.ManagerConfig{
		Backend:    wallet.DBBackendKVDB,
		DataSource: filepath.Join(boltDir, "wallet.db"),
		Timeout:    boltTimeout,
	}
	cfg := Config{
		PrivatePass:      []byte("wrong-private"),
		PublicPass:       pubPass,
		NetParams:        params,
		CoinType:         params.HDCoinType,
		ChainSource:      newGenesisMockChain(t),
		ManagerConfig:    &mgrCfg,
		WatchOnly:        true,
		MigrateWatchOnly: true,
	}

	// Act: Fail conversion with the wrong private passphrase, then retry
	// with the correct credentials and a fresh chain source.
	cache := blockcache.NewBlockCache(1024)
	failed, migrateErr := New(cfg, cache)
	require.Nil(t, failed)
	cfg.PrivatePass = privPass
	cfg.ChainSource = newGenesisMockChain(t)
	migrated, err := New(cfg, cache)

	// Assert: The retry can acquire the Bolt lock and finish conversion.
	// The first error confirms the wallet reached private-key validation.
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, migrated.Stop())
	})
	require.True(t, migrated.InternalWallet().IsWatchOnly())

	var passErr waddrmgr.ManagerError
	require.ErrorAs(t, migrateErr, &passErr)
	require.Equal(t, waddrmgr.ErrWrongPassphrase, passErr.ErrorCode)
}

// TestMigrateWatchOnlyNativeSQLRejectedError verifies that attempting to
// convert a spendable native SQL wallet via MigrateWatchOnly fails immediately
// with an explicit error naming --remotesigner.migrate-wallet-to-watch-only.
func TestMigrateWatchOnlyNativeSQLRejectedError(t *testing.T) {
	// Arrange: Configure fast scrypt and create a spendable native SQLite
	// wallet on disk.
	configureFastScryptForTest()

	seedBytes, err := hex.DecodeString("4a7611b6979ba7c4bc5c5cd2239b2973")
	require.NoError(t, err)

	pubPass := []byte("sql-migrate-pub-pass")
	privPass := []byte("sql-migrate-priv-pass")
	params := &chaincfg.RegressionNetParams
	sqlDir := t.TempDir()
	mgrCfg := wallet.ManagerConfig{
		Backend:    wallet.DBBackendSQLite,
		DataSource: filepath.Join(sqlDir, "wallet.sqlite"),
	}

	initChain := newGenesisMockChain(t)
	wc, err := New(Config{
		PrivatePass:   privPass,
		PublicPass:    pubPass,
		HdSeed:        seedBytes,
		NetParams:     params,
		CoinType:      params.HDCoinType,
		ChainSource:   initChain,
		ManagerConfig: &mgrCfg,
	}, blockcache.NewBlockCache(1024))
	require.NoError(t, err)
	require.NoError(t, wc.Stop())

	// Act: Attempt to reopen the spendable SQLite wallet with WatchOnly and
	// MigrateWatchOnly enabled.
	reopenChain := newGenesisMockChain(t)
	reopenCfg := wallet.ManagerConfig{
		Backend:    wallet.DBBackendSQLite,
		DataSource: filepath.Join(sqlDir, "wallet.sqlite"),
	}
	migratedWC, err := New(Config{
		PrivatePass:      privPass,
		PublicPass:       pubPass,
		NetParams:        params,
		CoinType:         params.HDCoinType,
		ChainSource:      reopenChain,
		ManagerConfig:    &reopenCfg,
		WatchOnly:        true,
		MigrateWatchOnly: true,
	}, blockcache.NewBlockCache(1024))

	// Assert: Verify explicit rejection of watch-only migration on native
	// SQL storage.
	require.Nil(t, migratedWC)
	require.Error(t, err)
	require.ErrorContains(
		t, err, "--remotesigner.migrate-wallet-to-watch-only",
	)
}

// TestListAccountsLightningScope verifies that querying an explicit Lightning
// scope lists the same families available to an unfiltered account query.
func TestListAccountsLightningScope(t *testing.T) {
	// Arrange: Select the Lightning key scope on a fresh wallet.
	w := newSQLiteUnitTestWallet(t)

	// Act: Query the scope and its highest family before any unfiltered
	// listing or key derivation.
	accounts, err := w.ListAccounts("", &w.chainKeyScope)
	require.NoError(t, err)
	family, err := w.ListAccounts("act:255", &w.chainKeyScope)
	require.NoError(t, err)

	// Assert: The scope lists all families and the name selects only one.
	require.Len(t, accounts, 256)
	require.Len(t, family, 1)
	require.Equal(t, "act:255", family[0].AccountName)
}
