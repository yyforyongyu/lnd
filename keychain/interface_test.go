package keychain_test

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcwallet/snacl"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnmock"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var (
	testHDSeed = chainhash.Hash{
		0xb7, 0x94, 0x38, 0x5f, 0x2d, 0x1e, 0xf7, 0xab,
		0x4d, 0x92, 0x73, 0xd1, 0x90, 0x63, 0x81, 0xb4,
		0x4f, 0x2f, 0x6f, 0x25, 0x98, 0xa3, 0xef, 0xb9,
		0x69, 0x49, 0x18, 0x83, 0x31, 0x98, 0x47, 0x53,
	}

	fastScryptOnce sync.Once
)

// newGenesisMockChain builds a mock.Mock-backed chain.Interface anchored at
// params's genesis block for managed SQLite wallet tests and benchmarks.
func newGenesisMockChain(t testing.TB,
	params *chaincfg.Params) *lnmock.MockChain {

	t.Helper()

	genesisHash := params.GenesisHash
	genesisHeader := &params.GenesisBlock.Header

	chainSrc := &lnmock.MockChain{}
	eventSub := lnmock.NewIdleEventSubscription(chainSrc)
	t.Cleanup(func() {
		eventSub.AssertExpectations(t)
		chainSrc.AssertExpectations(t)
	})

	chainSrc.On("BackEnd").Return("mock").Maybe()
	chainSrc.On("SubscribeChainEvents",
		mock.Anything,
	).Return(eventSub).Maybe()
	chainSrc.On("WatchAddrsFromTip",
		mock.Anything, mock.Anything,
	).Return(nil).Maybe()
	chainSrc.On("NotifySpent", mock.Anything).Return(nil).Maybe()
	chainSrc.On("NotifyBlocks").Return(nil).Maybe()
	chainSrc.On("IsCurrent").Return(true).Maybe()
	chainSrc.On("GetBestBlock").Return(genesisHash, int32(0), nil).Maybe()
	chainSrc.On("GetBlockHash", int64(0)).Return(genesisHash, nil).Maybe()
	chainSrc.On("GetBlockHeader",
		genesisHash,
	).Return(genesisHeader, nil).Maybe()

	return chainSrc
}

// createTestBtcWallet creates and unlocks a managed SQLite wallet for keychain
// tests and benchmarks.
func createTestBtcWallet(t testing.TB) (*wallet.Wallet, error) {
	// Configure fast scrypt once for both legacy waddrmgr and SQL keyvault
	// derivation in unit tests and benchmarks.
	fastScryptOnce.Do(func() {
		fastScrypt := waddrmgr.FastScryptOptions
		waddrmgr.DefaultScryptOptions = fastScrypt
		keyGen := func(passphrase *[]byte, _ *waddrmgr.ScryptOptions) (
			*snacl.SecretKey, error) {

			return snacl.NewSecretKey(
				passphrase, fastScrypt.N, fastScrypt.R,
				fastScrypt.P,
			)
		}
		waddrmgr.SetSecretKeyGen(keyGen)
	})

	ctx := t.Context()
	chainSrc := newGenesisMockChain(t, &chaincfg.SimNetParams)

	mgr, err := wallet.NewManager(ctx, wallet.ManagerConfig{
		Backend:     wallet.DBBackendSQLite,
		DataSource:  filepath.Join(t.TempDir(), "wallet.sqlite"),
		ChainParams: chaincfg.SimNetParams,
		ChainSource: chainSrc,
	})
	if err != nil {
		return nil, err
	}

	if _, err := mgr.Start(ctx); err != nil {
		return nil, err
	}

	t.Cleanup(func() {
		_ = mgr.Stop()
	})

	pass := []byte("test-passphrase")
	baseWallet, err := mgr.Create(wallet.CreateWalletParams{
		Name:              "default",
		Mode:              wallet.ModeImportSeed,
		Seed:              testHDSeed[:],
		Birthday:          time.Now(),
		PubPassphrase:     pass,
		PrivatePassphrase: pass,
	})
	if err != nil {
		return nil, err
	}

	err = baseWallet.Unlock(ctx, wallet.UnlockRequest{
		Passphrase: pass,
		Timeout:    -1,
	})
	if err != nil {
		return nil, err
	}

	return baseWallet, nil
}

// assertEqualKeyLocator asserts that two KeyLocator values are identical.
func assertEqualKeyLocator(t *testing.T, a, b keychain.KeyLocator) {
	t.Helper()
	require.Equal(t, a, b)
}

// keyRingConstructor is a function signature that's used as a generic
// constructor for various implementations of the KeyRing interface. A string
// naming the returned interface, and the KeyRing interface itself are to be
// returned.
type keyRingConstructor func() (string, keychain.KeyRing, error)

// TestKeyRingDerivation tests that each known KeyRing implementation properly
// adheres to the expected behavior of the set of interfaces.
func TestKeyRingDerivation(t *testing.T) {
	t.Parallel()

	keyRingImplementations := []keyRingConstructor{
		func() (string, keychain.KeyRing, error) {
			wallet, err := createTestBtcWallet(t)
			require.NoError(t, err)

			keyRing := keychain.NewBtcWalletKeyRing(
				wallet, keychain.CoinTypeBitcoin,
			)

			return "btcwallet", keyRing, nil
		},
		func() (string, keychain.KeyRing, error) {
			wallet, err := createTestBtcWallet(t)
			require.NoError(t, err)

			keyRing := keychain.NewBtcWalletKeyRing(
				wallet, keychain.CoinTypeTestnet,
			)

			return "testwallet", keyRing, nil
		},
	}

	const numKeysToDerive = 10

	// For each implementation constructor registered above, we'll execute
	// an identical set of tests in order to ensure that the interface
	// adheres to our nominal specification.
	for _, keyRingConstructor := range keyRingImplementations {
		keyRingName, keyRing, err := keyRingConstructor()
		require.NoError(t, err)

		success := t.Run(fmt.Sprintf("%v", keyRingName), func(t *testing.T) {
			// First, we'll ensure that we're able to derive keys
			// from each of the known key families.
			for _, keyFam := range keychain.VersionZeroKeyFamilies {
				// First, we'll ensure that we can derive the
				// *next* key in the keychain.
				keyDesc, err := keyRing.DeriveNextKey(keyFam)
				require.NoError(t, err)
				assertEqualKeyLocator(t,
					keychain.KeyLocator{
						Family: keyFam,
						Index:  0,
					}, keyDesc.KeyLocator,
				)

				// We'll now re-derive that key to ensure that
				// we're able to properly access the key via
				// the random access derivation methods.
				keyLoc := keychain.KeyLocator{
					Family: keyFam,
					Index:  0,
				}
				firstKeyDesc, err := keyRing.DeriveKey(keyLoc)
				require.NoError(t, err)
				require.True(
					t,
					keyDesc.PubKey.IsEqual(
						firstKeyDesc.PubKey,
					),
				)
				assertEqualKeyLocator(t,
					keychain.KeyLocator{
						Family: keyFam,
						Index:  0,
					}, firstKeyDesc.KeyLocator,
				)

				// If we now try to manually derive the next 10
				// keys (including the original key), then we
				// should get an identical public key back and
				// their KeyLocator information
				// should be set properly.
				for i := 0; i < numKeysToDerive+1; i++ {
					keyLoc := keychain.KeyLocator{
						Family: keyFam,
						Index:  uint32(i),
					}
					keyDesc, err := keyRing.DeriveKey(keyLoc)
					require.NoError(t, err)

					// Ensure that the key locator matches
					// up as well.
					assertEqualKeyLocator(
						t, keyLoc, keyDesc.KeyLocator,
					)
				}

				// If this succeeds, then we'll also try to
				// derive a random index within the range.
				randKeyIndex := uint32(rand.Int31())
				keyLoc = keychain.KeyLocator{
					Family: keyFam,
					Index:  randKeyIndex,
				}
				keyDesc, err = keyRing.DeriveKey(keyLoc)
				require.NoError(t, err)
				assertEqualKeyLocator(
					t, keyLoc, keyDesc.KeyLocator,
				)
			}
		})
		if !success {
			break
		}
	}
}

// secretKeyRingConstructor is a function signature that's used as a generic
// constructor for various implementations of the SecretKeyRing interface. A
// string naming the returned interface, and the SecretKeyRing interface itself
// are to be returned.
type secretKeyRingConstructor func() (string, keychain.SecretKeyRing, error)

// TestSecretKeyRingDerivation tests that each known SecretKeyRing
// implementation properly adheres to the expected behavior of the set of
// interface.
func TestSecretKeyRingDerivation(t *testing.T) {
	t.Parallel()

	secretKeyRingImplementations := []secretKeyRingConstructor{
		func() (string, keychain.SecretKeyRing, error) {
			wallet, err := createTestBtcWallet(t)
			require.NoError(t, err)

			keyRing := keychain.NewBtcWalletKeyRing(
				wallet, keychain.CoinTypeBitcoin,
			)

			return "btcwallet", keyRing, nil
		},
		func() (string, keychain.SecretKeyRing, error) {
			wallet, err := createTestBtcWallet(t)
			require.NoError(t, err)

			keyRing := keychain.NewBtcWalletKeyRing(
				wallet, keychain.CoinTypeTestnet,
			)

			return "testwallet", keyRing, nil
		},
	}

	// For each implementation constructor registered above, we'll execute
	// an identical set of tests in order to ensure that the interface
	// adheres to our nominal specification.
	for _, secretKeyRingConstructor := range secretKeyRingImplementations {
		keyRingName, secretKeyRing, err := secretKeyRingConstructor()
		require.NoError(t, err)

		success := t.Run(fmt.Sprintf("%v", keyRingName), func(t *testing.T) {
			// For, each key family, we'll ensure that we're able
			// to obtain the private key of a randomly select child
			// index within the key family.
			for _, keyFam := range keychain.VersionZeroKeyFamilies {
				randKeyIndex := uint32(rand.Int31())
				keyLoc := keychain.KeyLocator{
					Family: keyFam,
					Index:  randKeyIndex,
				}

				// First, we'll query for the public key for
				// this target key locator.
				pubKeyDesc, err := secretKeyRing.DeriveKey(keyLoc)
				require.NoError(t, err)

				// With the public key derive, ensure that
				// we're able to obtain the corresponding
				// private key correctly.
				privKey, err := secretKeyRing.DerivePrivKey(
					keychain.KeyDescriptor{
						KeyLocator: keyLoc,
					},
				)
				require.NoError(t, err)

				// Finally, ensure that the keys match up
				// properly.
				require.True(
					t,
					pubKeyDesc.PubKey.IsEqual(
						privKey.PubKey(),
					),
				)

				// Next, we'll test that we're able to derive a
				// key given only the public key and key
				// family.
				//
				// Derive a new key from the key ring.
				keyDesc, err := secretKeyRing.DeriveNextKey(keyFam)
				require.NoError(t, err)

				// We'll now construct a key descriptor that
				// requires us to scan the key range, and query
				// for the key, we should be able to find it as
				// it's valid.
				keyDesc = keychain.KeyDescriptor{
					PubKey: keyDesc.PubKey,
					KeyLocator: keychain.KeyLocator{
						Family: keyFam,
					},
				}
				privKey, err = secretKeyRing.DerivePrivKey(keyDesc)
				require.NoError(t, err)

				// Having to resort to scanning, we should be
				// able to find the target public key.
				require.True(
					t,
					keyDesc.PubKey.IsEqual(
						privKey.PubKey(),
					),
				)

				// We'll try again, but this time with an
				// unknown public key.
				_, pub := btcec.PrivKeyFromBytes(
					testHDSeed[:],
				)
				keyDesc.PubKey = pub

				// If we attempt to query for this key, then we
				// should get ErrCannotDerivePrivKey.
				_, err = secretKeyRing.DerivePrivKey(
					keyDesc,
				)
				require.ErrorIs(
					t, err, keychain.ErrCannotDerivePrivKey,
				)

				// TODO(roasbeef): scalar mult once integrated
			}
		})
		if !success {
			break
		}
	}
}

func init() {
	// We'll clamp the max range scan to constrain the run time of the
	// private key scan test.
	keychain.MaxKeyRangeScan = 3
}
