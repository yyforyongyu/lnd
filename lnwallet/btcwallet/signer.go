package btcwallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
)

// isOwnedDefaultScopeOutput reports whether out belongs to the wallet outside
// non-default internal key scopes (such as purpose 1017 on KVDB).
func (b *BtcWallet) isOwnedDefaultScopeOutput(ctx context.Context,
	out *base.Output) bool {

	if out == nil || !out.IsOurs {
		return false
	}

	if len(out.Addresses) > 0 &&
		b.isInternalScopeKVDBAddr(ctx, out.Addresses[0]) {

		return false
	}

	return true
}

// FetchOutpointInfo queries for the WalletController's knowledge of the passed
// outpoint. If the base wallet determines this output is under its control,
// then the original txout should be returned. Otherwise, a non-nil error value
// of ErrNotMine should be returned instead.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) FetchOutpointInfo(prevOut *wire.OutPoint) (*lnwallet.Utxo,
	error) {

	ctx := context.Background()

	// Resolve wallet ownership and output metadata from the parent tx
	// history rather than the unspent UTXO set so prevout lookups continue
	// succeeding after an unconfirmed or confirmed spend.
	detail, err := b.wallet.GetTx(ctx, prevOut.Hash)
	if err != nil {
		if errors.Is(err, base.ErrTxNotFound) {
			return nil, base.ErrNotMine
		}

		return nil, err
	}

	var matched *base.Output
	for i := range detail.Outputs {
		if uint32(detail.Outputs[i].Index) == prevOut.Index {
			matched = &detail.Outputs[i]
			break
		}
	}
	if !b.isOwnedDefaultScopeOutput(ctx, matched) {
		return nil, base.ErrNotMine
	}

	prevTx := wire.NewMsgTx(2)
	err = prevTx.Deserialize(bytes.NewReader(detail.RawTx))
	if err != nil {
		return nil, err
	}

	addressType := witnessAddressType(matched.PkScript)

	return &lnwallet.Utxo{
		AddressType:   addressType,
		Value:         matched.Amount,
		PkScript:      matched.PkScript,
		Confirmations: int64(detail.Confirmations),
		OutPoint:      *prevOut,
		PrevTx:        prevTx,
	}, nil
}

// FetchDerivationInfo queries for the wallet's knowledge of the passed
// pkScript and constructs the derivation info and returns it.
func (b *BtcWallet) FetchDerivationInfo(
	pkScript []byte) (*psbt.Bip32Derivation, error) {

	_, addrs, _, err := txscript.ExtractPkScriptAddrs(pkScript, b.netParams)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("unable to extract address from "+
			"pkScript %x", pkScript)
	}

	ctx := context.Background()
	deriv, err := b.wallet.GetDerivationInfo(ctx, addrs[0])
	if err == nil {
		return deriv, nil
	}
	if !errors.Is(err, base.ErrDerivationPathNotFound) {
		return nil, err
	}

	// A named child may lack the account index in wallet storage.
	info, infoErr := b.AddressInfo(addrs[0])
	if infoErr != nil {
		return nil, infoErr
	}

	bip32Deriv, _, _, derivErr := Bip32DerivationFromAddress(info)
	if derivErr != nil {
		return nil, err
	}

	return bip32Deriv, nil
}

// ScriptForOutput returns the address, witness program and redeem script for a
// given UTXO. An error is returned if the UTXO does not belong to our wallet or
// it is not a managed pubKey address.
func (b *BtcWallet) ScriptForOutput(output *wire.TxOut) (
	*base.OutputScriptInfo, error) {

	if output == nil {
		return nil, errors.New("output cannot be nil")
	}

	ctx := context.Background()
	info, err := b.wallet.ScriptForOutput(ctx, *output)
	if err != nil {
		return nil, err
	}
	err = b.enrichAddressDerivation(ctx, &info.AddressInfo, nil)
	if err != nil {
		return nil, err
	}

	return &info, nil
}

// resolveBIP32Path validates a 5-element hardened-prefix BIP32 path and
// converts it into a wallet.BIP32Path for this wallet's configured scopes.
func (b *BtcWallet) resolveBIP32Path(path []uint32) (base.BIP32Path, error) {
	const expectedDerivationPathDepth = 5
	if len(path) != expectedDerivationPathDepth {
		return base.BIP32Path{}, fmt.Errorf("invalid BIP32 "+
			"derivation path, expected path length %d, instead "+
			"was %d", expectedDerivationPathDepth, len(path))
	}

	if err := assertHardened(path[0], path[1], path[2]); err != nil {
		return base.BIP32Path{}, fmt.Errorf("invalid BIP32 "+
			"derivation path, expected first three elements to "+
			"be hardened: %w", err)
	}

	purpose := path[0] - hdkeychain.HardenedKeyStart
	coinType := path[1] - hdkeychain.HardenedKeyStart
	account := path[2] - hdkeychain.HardenedKeyStart
	change, index := path[3], path[4]

	switch purpose {
	case keychain.BIP0043Purpose:
		if coinType != b.chainKeyScope.Coin {
			return base.BIP32Path{}, fmt.Errorf("invalid BIP32 "+
				"derivation path, expected coin type %d, "+
				"instead was %d", b.chainKeyScope.Coin,
				coinType)
		}

		return keychain.LightningBIP32Path(
			b.chainKeyScope, keychain.KeyLocator{
				Family: keychain.KeyFamily(account),
				Index:  index,
			},
		), nil

	case waddrmgr.KeyScopeBIP0044.Purpose,
		waddrmgr.KeyScopeBIP0049Plus.Purpose,
		waddrmgr.KeyScopeBIP0084.Purpose,
		waddrmgr.KeyScopeBIP0086.Purpose:

	default:
		return base.BIP32Path{}, fmt.Errorf("invalid BIP32 "+
			"derivation path, unknown purpose %d", purpose)
	}

	if coinType != 0 {
		return base.BIP32Path{}, fmt.Errorf("invalid BIP32 " +
			"derivation path, coin type must be 0 for BIP49/84 " +
			"btcwallet keys")
	}

	scope := waddrmgr.KeyScope{
		Purpose: purpose,
		Coin:    coinType,
	}

	return base.BIP32Path{
		KeyScope: scope,
		DerivationPath: waddrmgr.DerivationPath{
			InternalAccount: account,
			Account:         account,
			Branch:          change,
			Index:           index,
		},
	}, nil
}

// assertHardened makes sure each given element is >= 2^31.
func assertHardened(elements ...uint32) error {
	for idx, element := range elements {
		if element < hdkeychain.HardenedKeyStart {
			return fmt.Errorf("element at index %d is not hardened",
				idx)
		}
	}

	return nil
}

// locatorBIP32Path converts a Lightning KeyLocator into a wallet.BIP32Path.
func (b *BtcWallet) locatorBIP32Path(
	keyLoc keychain.KeyLocator) base.BIP32Path {

	return keychain.LightningBIP32Path(b.chainKeyScope, keyLoc)
}

// newDerivePubKeyParams builds Wallet.DerivePubKey parameters for a numeric
// BIP-0032 wallet path.
func newDerivePubKeyParams(walletPath base.BIP32Path) base.DerivePubKeyParams {
	derivPath := walletPath.DerivationPath

	return base.DerivePubKeyParams{
		Account: base.NewAccountSelectorByNumber(
			walletPath.KeyScope,
			base.AccountNumber(derivPath.Account),
		),
		Branch: derivPath.Branch,
		Index:  derivPath.Index,
	}
}

// findAccountByNumber returns the account snapshot in scope matching
// accountNum, or base.ErrAccountNotFound when absent.
func (b *BtcWallet) findAccountByNumber(ctx context.Context,
	scope waddrmgr.KeyScope, accountNum uint32) (base.AccountInfo, error) {

	accounts, err := b.wallet.ListAccountsByScope(ctx, scope)
	if err != nil {
		return base.AccountInfo{}, err
	}

	for i := range accounts {
		num := accounts[i].AccountNumber
		if num != nil && uint32(*num) == accountNum {
			return accounts[i], nil
		}
	}

	return base.AccountInfo{}, base.ErrAccountNotFound
}

// deriveSpendablePubKeyByBIP32Path derives the spendable public key for a
// locator path, rejecting watch-only wallets and accounts and initializing a
// missing purpose-1017 account on demand when absent.
func (b *BtcWallet) deriveSpendablePubKeyByBIP32Path(ctx context.Context,
	walletPath base.BIP32Path) (*btcec.PublicKey, error) {

	if b.wallet.IsWatchOnly() {
		return nil, base.ErrWatchOnlyAccount
	}

	acct, err := b.findAccountByNumber(
		ctx, walletPath.KeyScope, walletPath.DerivationPath.Account,
	)
	if keychain.IsAccountNotFoundErr(err) &&
		walletPath.KeyScope == b.chainKeyScope {

		if ensureErr := b.ensureChainAccount(
			ctx, walletPath.DerivationPath.Account,
		); ensureErr != nil {
			return nil, ensureErr
		}

		acct, err = b.findAccountByNumber(
			ctx, walletPath.KeyScope,
			walletPath.DerivationPath.Account,
		)
	}
	if err != nil {
		return nil, err
	}
	if acct.IsWatchOnly {
		return nil, base.ErrWatchOnlyAccount
	}

	// DerivePubKey derives from the neutered account extended public key,
	// so hardened branch or child indices must derive through the private
	// key and zero the secret immediately after extracting its public key.
	derivPath := walletPath.DerivationPath
	if derivPath.Branch >= hdkeychain.HardenedKeyStart ||
		derivPath.Index >= hdkeychain.HardenedKeyStart {

		privKey, err := b.wallet.DerivePrivKey(ctx, walletPath)
		if err != nil {
			return nil, err
		}
		defer privKey.Zero()

		return privKey.PubKey(), nil
	}

	return b.wallet.DerivePubKey(ctx, newDerivePubKeyParams(walletPath))
}

// derivePrivKeyByBIP32Path derives the private key at walletPath directly,
// initializing a missing purpose-1017 account on demand only when absent.
func (b *BtcWallet) derivePrivKeyByBIP32Path(ctx context.Context,
	walletPath base.BIP32Path) (*btcec.PrivateKey, error) {

	privKey, err := b.wallet.DerivePrivKey(ctx, walletPath)
	if keychain.IsAccountNotFoundErr(err) &&
		walletPath.KeyScope == b.chainKeyScope &&
		!b.wallet.IsWatchOnly() {

		if ensureErr := b.ensureChainAccount(
			ctx, walletPath.DerivationPath.Account,
		); ensureErr != nil {
			return nil, ensureErr
		}

		privKey, err = b.wallet.DerivePrivKey(ctx, walletPath)
	}

	return privKey, err
}

// computeRawSig executes Wallet.ComputeRawSig directly, creating a missing
// purpose-1017 account on demand only when signing via an HD path whose custom
// Lightning account has not yet been initialized.
func (b *BtcWallet) computeRawSig(ctx context.Context,
	params *base.RawSigParams) ([]byte, error) {

	rawSig, err := b.wallet.ComputeRawSig(ctx, params)
	if keychain.IsAccountNotFoundErr(err) &&
		params.Path.KeyScope == b.chainKeyScope &&
		!b.wallet.IsWatchOnly() {

		if ensureErr := b.ensureChainAccount(
			ctx, params.Path.DerivationPath.Account,
		); ensureErr != nil {
			return nil, ensureErr
		}

		rawSig, err = b.wallet.ComputeRawSig(ctx, params)
	}

	return rawSig, err
}

// deriveKeyByLocator attempts to derive a key stored in the wallet given a
// valid key locator.
func (b *BtcWallet) deriveKeyByLocator(
	keyLoc keychain.KeyLocator) (*btcec.PrivateKey, error) {

	return b.derivePrivKeyByBIP32Path(
		context.Background(), b.locatorBIP32Path(keyLoc),
	)
}

// resolveSigningKey resolves the BIP-32 derivation path, deriving the base
// public key only when needBasePub is true (for revocation double tweaks)
// without exporting private key material from the wallet.
func (b *BtcWallet) resolveSigningKey(ctx context.Context,
	keyDesc *keychain.KeyDescriptor, needBasePub bool) (base.BIP32Path,
	*btcec.PublicKey, error) {

	if !keyDesc.KeyLocator.IsEmpty() || keyDesc.PubKey == nil {
		path := b.locatorBIP32Path(keyDesc.KeyLocator)

		pubKey := keyDesc.PubKey
		if needBasePub && pubKey == nil {
			var err error
			pubKey, err = b.deriveSpendablePubKeyByBIP32Path(
				ctx, path,
			)
			if err != nil {
				return base.BIP32Path{}, nil, err
			}
		}

		return path, pubKey, nil
	}

	hash160 := address.Hash160(keyDesc.PubKey.SerializeCompressed())
	addr, err := address.NewAddressWitnessPubKeyHash(hash160, b.netParams)
	if err != nil {
		return base.BIP32Path{}, nil, err
	}

	addrInfo, err := b.wallet.GetAddressInfo(ctx, base.GetAddressInfoQuery{
		Addr:        addr,
		SkipBalance: true,
	})
	switch {
	case errors.Is(err, base.ErrAddressNotFound):
		return b.locatorBIP32Path(keyDesc.KeyLocator),
			keyDesc.PubKey, nil

	case err != nil:
		return base.BIP32Path{}, nil, err

	case addrInfo.Derivation != nil:
		return base.BIP32Path{
			KeyScope: addrInfo.Derivation.KeyScope,
			DerivationPath: waddrmgr.DerivationPath{
				InternalAccount: addrInfo.Derivation.Account,
				Account:         addrInfo.Derivation.Account,
				Branch:          addrInfo.Derivation.Branch,
				Index:           addrInfo.Derivation.Index,
			},
		}, addrInfo.PubKey, nil

	default:
		return base.BIP32Path{}, nil, fmt.Errorf("address %v "+
			"has no derivation path", addr)
	}
}

// fetchPrivKey attempts to retrieve the raw private key corresponding to the
// passed public key if populated, or the key descriptor path (if non-empty).
func (b *BtcWallet) fetchPrivKey(
	keyDesc *keychain.KeyDescriptor) (*btcec.PrivateKey, error) {

	ctx := context.Background()

	if !keyDesc.KeyLocator.IsEmpty() || keyDesc.PubKey == nil {
		return b.deriveKeyByLocator(keyDesc.KeyLocator)
	}

	hash160 := address.Hash160(keyDesc.PubKey.SerializeCompressed())
	addr, err := address.NewAddressWitnessPubKeyHash(hash160, b.netParams)
	if err != nil {
		return nil, err
	}

	key, err := b.wallet.GetPrivKeyForAddress(ctx, addr)
	switch {
	case errors.Is(err, base.ErrAddressNotFound):
		return b.deriveKeyByLocator(keyDesc.KeyLocator)

	case err != nil:
		return nil, err

	default:
		return key, nil
	}
}

// buildKeyTweak constructs a wallet.KeyTweak applying the revocation double
// tweak first and the additive single tweak second using only public key
// metadata and tweak scalars so the base private key remains inside keyVault.
func buildKeyTweak(basePub *btcec.PublicKey, singleTweak []byte,
	doubleTweak *btcec.PrivateKey) (base.KeyTweak, error) {

	if singleTweak == nil && doubleTweak == nil {
		return base.KeyTweak{}, nil
	}

	var singleScalar btcec.ModNScalar
	if singleTweak != nil {
		singleScalar.SetByteSlice(singleTweak)
	}

	if doubleTweak == nil {
		return base.NewAddTweak(singleScalar.Bytes())
	}

	// Lightning revocation private keys follow BOLT 3's two-party blinding
	// equation (input.DeriveRevocationPrivKey):
	//   revocationPriv = basePriv * H(basePub || revokePub) +
	//                    revokePriv * H(revokePub || basePub)
	// Because keyVault holds basePriv internally and evaluates
	// mul*basePriv + add, set mul = H(basePub || revokePub) so it scales
	// the vault-held base key, and set add = revokePriv * H(revokePub ||
	// basePub) (+ singleTweak when present) as the additive scalar.
	revokeTweakBytes := input.SingleTweakBytes(
		basePub, doubleTweak.PubKey(),
	)
	var revokeMulScalar btcec.ModNScalar
	revokeMulScalar.SetByteSlice(revokeTweakBytes)

	commitTweakBytes := input.SingleTweakBytes(
		doubleTweak.PubKey(), basePub,
	)
	var commitAddScalar btcec.ModNScalar
	commitAddScalar.SetByteSlice(commitTweakBytes)
	commitAddScalar.Mul(&doubleTweak.Key)

	if singleTweak != nil {
		commitAddScalar.Add(&singleScalar)
	}

	return base.NewMulAddTweak(
		revokeMulScalar.Bytes(), commitAddScalar.Bytes(),
	)
}

// SignOutputRaw generates a signature for the passed transaction according to
// the data within the passed SignDescriptor.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) SignOutputRaw(tx *wire.MsgTx,
	signDesc *input.SignDescriptor) (input.Signature, error) {

	ctx := context.Background()
	witnessScript := signDesc.WitnessScript

	path, basePub, err := b.resolveSigningKey(
		ctx, &signDesc.KeyDesc, signDesc.DoubleTweak != nil,
	)
	if err != nil {
		return nil, err
	}

	tweak, err := buildKeyTweak(
		basePub, signDesc.SingleTweak, signDesc.DoubleTweak,
	)
	if err != nil {
		return nil, err
	}

	if txscript.IsPayToTaproot(signDesc.Output.PkScript) {
		sigHashes := signDesc.SigHashes
		if sigHashes == nil && signDesc.PrevOutputFetcher != nil {
			sigHashes = txscript.NewTxSigHashes(
				tx, signDesc.PrevOutputFetcher,
			)
		}

		var details base.TaprootSpendDetails
		switch signDesc.SignMethod {
		case input.TaprootKeySpendBIP0086SignMethod:
			details = base.TaprootSpendDetails{
				SpendPath: base.KeyPathSpend,
			}

		case input.TaprootKeySpendSignMethod:
			details = base.TaprootSpendDetails{
				SpendPath: base.KeyPathSpend,
				Tweak:     signDesc.TapTweak,
			}

		case input.TaprootScriptSpendSignMethod:
			details = base.TaprootSpendDetails{
				SpendPath:     base.ScriptPathSpend,
				WitnessScript: witnessScript,
			}

		default:
			return nil, fmt.Errorf("unknown sign method: %v",
				signDesc.SignMethod)
		}

		rawSig, err := b.computeRawSig(ctx, &base.RawSigParams{
			Tx:         tx,
			InputIndex: signDesc.InputIndex,
			Output:     signDesc.Output,
			SigHashes:  sigHashes,
			HashType:   signDesc.HashType,
			Path:       path,
			Tweak:      tweak,
			Details:    details,
		})
		if err != nil {
			return nil, err
		}

		sig, err := schnorr.ParseSignature(
			rawSig[:schnorr.SignatureSize],
		)
		if err != nil {
			return nil, err
		}

		return sig, nil
	}

	rawSig, err := b.computeRawSig(ctx, &base.RawSigParams{
		Tx:         tx,
		InputIndex: signDesc.InputIndex,
		Output:     signDesc.Output,
		SigHashes:  signDesc.SigHashes,
		HashType:   signDesc.HashType,
		Path:       path,
		Tweak:      tweak,
		Details: base.SegwitV0SpendDetails{
			WitnessScript: witnessScript,
		},
	})
	if err != nil {
		return nil, err
	}

	return ecdsa.ParseDERSignature(rawSig)
}

// ComputeInputScript generates a complete InputScript for the passed
// transaction with the signature as defined within the passed SignDescriptor.
// This method is capable of generating the proper input script for both
// regular p2wkh output and p2wkh outputs nested within a regular p2sh output.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ComputeInputScript(tx *wire.MsgTx,
	signDesc *input.SignDescriptor) (*input.Script, error) {

	ctx := context.Background()

	// Untweaked single-key spends can use ComputeUnlockingScript directly.
	if signDesc.SingleTweak == nil && signDesc.DoubleTweak == nil {
		script, err := b.wallet.ComputeUnlockingScript(
			ctx, &base.UnlockingScriptParams{
				Tx:         tx,
				InputIndex: signDesc.InputIndex,
				Output:     signDesc.Output,
				SigHashes:  signDesc.SigHashes,
				HashType:   signDesc.HashType,
			},
		)
		if err != nil {
			return nil, err
		}

		return &input.Script{
			Witness:   script.Witness,
			SigScript: script.SigScript,
		}, nil
	}

	// When a tweak is specified, resolve the owned output metadata and sign
	// through ComputeRawSig with KeyTweak so private keys stay in keyVault.
	scriptInfo, err := b.ScriptForOutput(signDesc.Output)
	if err != nil {
		return nil, err
	}
	if scriptInfo.Derivation == nil || scriptInfo.PubKey == nil {
		return nil, errors.New("tweaked input script requires " +
			"derived pubkey address")
	}

	path := base.BIP32Path{
		KeyScope: scriptInfo.Derivation.KeyScope,
		DerivationPath: waddrmgr.DerivationPath{
			InternalAccount: scriptInfo.Derivation.Account,
			Account:         scriptInfo.Derivation.Account,
			Branch:          scriptInfo.Derivation.Branch,
			Index:           scriptInfo.Derivation.Index,
		},
	}

	tweak, err := buildKeyTweak(
		scriptInfo.PubKey, signDesc.SingleTweak, signDesc.DoubleTweak,
	)
	if err != nil {
		return nil, err
	}
	tweakedPub, err := tweak.PubKey(scriptInfo.PubKey)
	if err != nil {
		return nil, err
	}

	sigHashes := signDesc.SigHashes
	if sigHashes == nil {
		sigHashes = txscript.NewTxSigHashes(
			tx, txscript.NewCannedPrevOutputFetcher(
				signDesc.Output.PkScript, signDesc.Output.Value,
			),
		)
	}

	if txscript.IsPayToTaproot(signDesc.Output.PkScript) {
		rawSig, err := b.wallet.ComputeRawSig(ctx, &base.RawSigParams{
			Tx:         tx,
			InputIndex: signDesc.InputIndex,
			Output:     signDesc.Output,
			SigHashes:  sigHashes,
			HashType:   signDesc.HashType,
			Path:       path,
			Tweak:      tweak,
			Details: base.TaprootSpendDetails{
				SpendPath: base.KeyPathSpend,
			},
		})
		if err != nil {
			return nil, err
		}

		return &input.Script{
			Witness: wire.TxWitness{rawSig},
		}, nil
	}

	p2pkhAddr, err := address.NewAddressPubKeyHash(
		address.Hash160(tweakedPub.SerializeCompressed()), b.netParams,
	)
	if err != nil {
		return nil, err
	}
	subScript, err := txscript.PayToAddrScript(p2pkhAddr)
	if err != nil {
		return nil, err
	}

	rawSig, err := b.wallet.ComputeRawSig(ctx, &base.RawSigParams{
		Tx:         tx,
		InputIndex: signDesc.InputIndex,
		Output:     signDesc.Output,
		SigHashes:  sigHashes,
		HashType:   signDesc.HashType,
		Path:       path,
		Tweak:      tweak,
		Details: base.SegwitV0SpendDetails{
			WitnessScript: subScript,
		},
	})
	if err != nil {
		return nil, err
	}

	sigWithHashType := make([]byte, len(rawSig)+1)
	copy(sigWithHashType, rawSig)
	sigWithHashType[len(rawSig)] = byte(signDesc.HashType)

	return &input.Script{
		Witness: wire.TxWitness{
			sigWithHashType, tweakedPub.SerializeCompressed(),
		},
		SigScript: scriptInfo.SigScript,
	}, nil
}

// A compile time check to ensure that BtcWallet implements the Signer
// interface.
var _ input.Signer = (*BtcWallet)(nil)

// SignMessage attempts to sign a target message with the private key that
// corresponds to the passed key locator. If the target private key is unable to
// be found, then an error will be returned. The actual digest signed is the
// double SHA-256 of the passed message.
//
// NOTE: This is a part of the MessageSigner interface.
func (b *BtcWallet) SignMessage(keyLoc keychain.KeyLocator,
	msg []byte, doubleHash bool) (*ecdsa.Signature, error) {

	ctx := context.Background()
	path := b.locatorBIP32Path(keyLoc)

	var msgDigest []byte
	if doubleHash {
		msgDigest = chainhash.DoubleHashB(msg)
	} else {
		msgDigest = chainhash.HashB(msg)
	}

	intent := &base.SignDigestIntent{
		Digest:  msgDigest,
		SigType: base.SigTypeECDSA,
	}
	sig, err := b.wallet.SignDigest(ctx, path, intent)
	if keychain.IsAccountNotFoundErr(err) && !b.wallet.IsWatchOnly() {
		if ensureErr := b.ensureChainAccount(
			ctx, path.DerivationPath.Account,
		); ensureErr != nil {
			return nil, ensureErr
		}

		sig, err = b.wallet.SignDigest(ctx, path, intent)
	}
	if err != nil {
		return nil, err
	}

	ecdsaSig, ok := sig.(base.ECDSASignature)
	if !ok {
		return nil, fmt.Errorf("unexpected signature type %T", sig)
	}

	return ecdsaSig.Signature, nil
}

// SignCompactWithAddr signs a 32-byte message digest using Bitcoin's
// recoverable ECDSA signature format for a wallet-owned address. Callers must
// supply a valid concrete address.Address and an exact 32-byte digest; as an
// exported btcwallet API taking an unconstrained []byte slice, this method
// rejects a nil address interface before wallet lookup and rejects non-32-byte
// digests rather than relying on walletrpc callers.
func (b *BtcWallet) SignCompactWithAddr(addr address.Address,
	digest []byte) ([]byte, error) {

	// Validate inputs at the exported package boundary: reject a nil
	// address interface before calling into the wallet, and require an
	// exact 32-byte digest so signing cannot silently truncate or pad a
	// wrong-length input into a signature over a different digest.
	if addr == nil {
		return nil, errors.New("address cannot be nil")
	}
	if len(digest) != chainhash.HashSize {
		return nil, fmt.Errorf("invalid digest length %d, expected %d",
			len(digest), chainhash.HashSize)
	}

	ctx := context.Background()

	addrInfo, err := b.wallet.GetAddressInfo(ctx, base.GetAddressInfoQuery{
		Addr:        addr,
		SkipBalance: true,
	})
	if err != nil {
		return nil, fmt.Errorf("address could not be found in the "+
			"wallet database: %w", err)
	}
	if addrInfo.PubKey == nil {
		return nil, errors.New("private key to address is unknown")
	}

	if addrInfo.Derivation != nil {
		path := base.BIP32Path{
			KeyScope: addrInfo.Derivation.KeyScope,
			DerivationPath: waddrmgr.DerivationPath{
				InternalAccount: addrInfo.Derivation.Account,
				Account:         addrInfo.Derivation.Account,
				Branch:          addrInfo.Derivation.Branch,
				Index:           addrInfo.Derivation.Index,
			},
		}

		sig, err := b.wallet.SignDigest(
			ctx, path, &base.SignDigestIntent{
				Digest:     digest,
				SigType:    base.SigTypeECDSA,
				CompactSig: true,
			},
		)
		if err != nil {
			return nil, fmt.Errorf("no private key could be "+
				"fetched from wallet database: %w", err)
		}

		compactSig, ok := sig.(base.CompactSignature)
		if !ok {
			return nil, fmt.Errorf("unexpected compact signature "+
				"type %T", sig)
		}

		return []byte(compactSig), nil
	}

	privKey, err := b.wallet.GetPrivKeyForAddress(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("no private key could be "+
			"fetched from wallet database: %w", err)
	}

	return ecdsa.SignCompact(privKey, digest, addrInfo.Compressed), nil
}

// Compile-time check to ensure that BtcWallet implements MessageSigner.
var _ lnwallet.MessageSigner = (*BtcWallet)(nil)
