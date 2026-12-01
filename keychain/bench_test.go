package keychain_test

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// BenchmarkDerivePrivKey benchmarks steady-state private key derivation via
// BtcWalletKeyRing.
func BenchmarkDerivePrivKey(t *testing.B) {
	wallet, err := createTestBtcWallet(t)
	require.NoError(t, err, "unable to create wallet")

	keyRing := keychain.NewBtcWalletKeyRing(
		wallet, keychain.CoinTypeBitcoin,
	)

	var (
		privKey *btcec.PrivateKey
	)

	keyDesc := keychain.KeyDescriptor{
		KeyLocator: keychain.KeyLocator{
			Family: keychain.KeyFamilyMultiSig,
			Index:  1,
		},
	}

	// Pre-warm the purpose-1017 account once before starting the benchmark
	// timer so the benchmark measures steady-state private key derivation.
	_, err = keyRing.DerivePrivKey(keyDesc)
	require.NoError(t, err)

	t.ReportAllocs()
	t.ResetTimer()

	for i := 0; i < t.N; i++ {
		privKey, err = keyRing.DerivePrivKey(keyDesc)
	}
	require.NoError(t, err)
	require.NotNil(t, privKey)
}
