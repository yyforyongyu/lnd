//go:build integration || lowscrypt

package btcwallet

import (
	"github.com/btcsuite/btcwallet/snacl"
	"github.com/btcsuite/btcwallet/waddrmgr"
)

func init() {
	// Instruct waddrmgr to use the cranked down scrypt parameters when
	// creating new wallet encryption keys. This will speed up the itests
	// considerably.
	fastScrypt := waddrmgr.FastScryptOptions
	keyGen := func(passphrase *[]byte, config *waddrmgr.ScryptOptions) (
		*snacl.SecretKey, error) {

		return snacl.NewSecretKey(
			passphrase, fastScrypt.N, fastScrypt.R, fastScrypt.P,
		)
	}
	// Override both the secret-key constructor and default scrypt options
	// so both legacy waddrmgr and SQL keyvault derivation stay fast in
	// tests.
	waddrmgr.DefaultScryptOptions = waddrmgr.FastScryptOptions
	waddrmgr.SetSecretKeyGen(keyGen)
}
