package btcwallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/pkg/btcunit"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
)

var (
	// PsbtKeyTypeInputSignatureTweakSingle is a custom/proprietary PSBT key
	// for an input that specifies what single tweak should be applied to
	// the key before signing the input. The value 51 is leet speak for
	// "si", short for "single".
	PsbtKeyTypeInputSignatureTweakSingle = []byte{0x51}

	// PsbtKeyTypeInputSignatureTweakDouble is a custom/proprietary PSBT key
	// for an input that specifies what double tweak should be applied to
	// the key before signing the input. The value d0 is leet speak for
	// "do", short for "double".
	PsbtKeyTypeInputSignatureTweakDouble = []byte{0xd0}

	// ErrInputMissingUTXOInfo is returned if a PSBT input is supplied that
	// does not specify the witness UTXO info.
	ErrInputMissingUTXOInfo = errors.New(
		"input doesn't specify any UTXO info",
	)

	// ErrScriptSpendFeeEstimationUnsupported is returned if a PSBT input is
	// of a script spend type.
	ErrScriptSpendFeeEstimationUnsupported = errors.New(
		"cannot estimate fee for script spend inputs",
	)

	// ErrUnsupportedScript is returned if a supplied pk script is not
	// known or supported.
	ErrUnsupportedScript = errors.New("unsupported or unknown pk script")
)

// FundPsbt creates a fully populated PSBT packet that contains enough inputs to
// fund the outputs specified in the passed in packet with the specified fee
// rate. If there is change left, a change output from the internal wallet is
// added and the index of the change output is returned. Otherwise no additional
// output is created and the index -1 is returned. If no custom change
// scope is specified, the BIP0084 will be used for default accounts and single
// imported public keys. For custom account, no key scope should be provided
// as the coin selection key scope will always be used to generate the change
// address.
// The function argument `allowUtxo` specifies a filter function for utxos
// during coin selection. It should return true for utxos that can be used and
// false for those that should be excluded.
//
// NOTE: If the packet doesn't contain any inputs, coin selection is performed
// automatically. The account parameter must be non-empty as it determines which
// set of coins are eligible for coin selection. If the packet does contain any
// inputs, it is assumed that full coin selection happened externally and no
// additional inputs are added. If the specified inputs aren't enough to fund
// the outputs with the given fee rate, an error is returned. No lock lease is
// acquired for any of the selected/validated inputs. It is in the caller's
// responsibility to lock the inputs before handing them out.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) FundPsbt(packet *psbt.Packet, minConfs int32,
	feeRate chainfee.SatPerKWeight, accountName string,
	changeScope *waddrmgr.KeyScope,
	strategy wallet.CoinSelectionStrategy,
	allowUtxo func(wallet.Utxo) bool) (int32, error) {

	if minConfs < 0 {
		return 0, lnwallet.ErrInvalidMinconf
	}
	if err := psbt.VerifyInputOutputLen(packet, false, false); err != nil {
		return 0, err
	}

	ctx := context.Background()
	feeSatPerKB := btcunit.NewSatPerKVByte(
		btcutil.Amount(feeRate.FeePerKVByte()),
	)

	var changeSource *wallet.ScopedAccount
	switch accountName {
	case lnwallet.DefaultAccountName, waddrmgr.ImportedAddrAccountName:
		scope := waddrmgr.KeyScopeBIP0084
		if changeScope != nil {
			scope = *changeScope
		}
		changeSource = &wallet.ScopedAccount{
			KeyScope:    scope,
			AccountName: lnwallet.DefaultAccountName,
		}

	default:
		if changeScope != nil {
			return 0, fmt.Errorf("couldn't select a " +
				"custom change type for custom accounts")
		}

		account, err := b.lookupCustomAccountInfo(ctx, accountName)
		if err != nil {
			return 0, err
		}
		changeSource = &wallet.ScopedAccount{
			KeyScope:    account.KeyScope,
			AccountName: accountName,
		}
	}

	intent := &wallet.FundIntent{
		Packet:       packet,
		FeeRate:      feeSatPerKB,
		ChangeSource: changeSource,
		NoLease:      true,
	}

	// When no inputs are pre-populated in the packet, select from all
	// eligible witness UTXOs belonging to the requested account across key
	// scopes, applying any caller-supplied UTXO filter.
	if len(packet.UnsignedTx.TxIn) == 0 {
		utxos, err := b.wallet.ListUnspent(ctx, wallet.UtxoQuery{
			Account:  accountName,
			MinConfs: minConfs,
			MaxConfs: math.MaxInt32,
		})
		if err != nil {
			return 0, err
		}

		eligible := make([]wire.OutPoint, 0, len(utxos))
		for _, u := range utxos {
			if !b.isEligibleAutoCoin(ctx, u) {
				continue
			}
			if allowUtxo != nil && !allowUtxo(*u) {
				continue
			}

			eligible = append(eligible, u.OutPoint)
		}
		if len(eligible) == 0 {
			return 0, insufficientFundsError{}
		}

		intent.Policy = &wallet.InputsPolicy{
			Strategy: strategy,
			MinConfs: uint32(minConfs),
			Source: &wallet.CoinSourceUTXOs{
				UTXOs: eligible,
			},
		}
	}

	result, err := b.wallet.FundPsbt(ctx, intent)
	if err != nil {
		return 0, err
	}

	// Keep the caller's packet intact if the remaining origin lookup fails.
	err = b.populateFundedOrigins(result.Packet, result.ChangeIndex)
	if err != nil {
		return 0, err
	}

	*packet = *result.Packet

	return result.ChangeIndex, nil
}

// clonePsbtPacket deep-copies packet through wire serialization on a detached
// header copy whose sortable input and output slices are cloned first so
// psbt.Packet.Serialize never reorders caller-owned metadata in place.
func clonePsbtPacket(packet *psbt.Packet) (*psbt.Packet, error) {
	detached := *packet
	detached.Inputs = slices.Clone(packet.Inputs)
	for i := range detached.Inputs {
		in := &detached.Inputs[i]
		in.PartialSigs = slices.Clone(in.PartialSigs)
		in.Bip32Derivation = slices.Clone(in.Bip32Derivation)
		in.TaprootScriptSpendSig = slices.Clone(
			in.TaprootScriptSpendSig,
		)
		in.TaprootLeafScript = slices.Clone(in.TaprootLeafScript)
		in.TaprootBip32Derivation = slices.Clone(
			in.TaprootBip32Derivation,
		)
	}
	detached.Outputs = slices.Clone(packet.Outputs)
	for i := range detached.Outputs {
		out := &detached.Outputs[i]
		out.Bip32Derivation = slices.Clone(out.Bip32Derivation)
		out.TaprootBip32Derivation = slices.Clone(
			out.TaprootBip32Derivation,
		)
	}

	var raw bytes.Buffer
	if err := detached.Serialize(&raw); err != nil {
		return nil, err
	}

	return psbt.NewFromRawBytes(&raw, false)
}

// isNonMatchingOriginErr reports whether err indicates that rawPath belongs to
// an absent, watch-only, or invalid-child co-signer key rather than an
// operational Store or vault failure.
func isNonMatchingOriginErr(err error) bool {
	return keychain.IsAccountNotFoundErr(err) ||
		errors.Is(err, wallet.ErrWatchOnlyAccount) ||
		errors.Is(err, hdkeychain.ErrInvalidChild)
}

// psbtOriginMatch captures the resolved wallet path, base public key, and
// computed tweak for a spendable PSBT origin owned by this wallet.
type psbtOriginMatch struct {
	walletPath wallet.BIP32Path
	basePub    *btcec.PublicKey
	tweak      wallet.KeyTweak
}

// signerXOnly returns the x-only Schnorr public key for m.basePub after
// applying tweak when non-zero.
func (m psbtOriginMatch) signerXOnly(tweak wallet.KeyTweak) ([]byte, error) {
	signerPub := m.basePub
	if tweak != (wallet.KeyTweak{}) {
		tweakedPub, err := tweak.PubKey(m.basePub)
		if err != nil {
			return nil, err
		}
		signerPub = tweakedPub
	}

	return schnorr.SerializePubKey(signerPub), nil
}

// psbtPreparedInput captures the computed tweak, optional narrowed SegWit v0
// derivation, and optional single spendable Taproot origin for one PSBT input.
type psbtPreparedInput struct {
	tweak            wallet.KeyTweak
	firstSegwitLocal *psbt.Bip32Derivation
	taprootOrig      *psbtOriginMatch
	taprootDeriv     *psbt.TaprootBip32Derivation
}

// evaluateSpendablePsbtOrigin checks whether rawPath resolves to a spendable
// key in this wallet whose untweaked public key matches wantKey and returns
// the matched origin details.
func (b *BtcWallet) evaluateSpendablePsbtOrigin(ctx context.Context, idx int,
	rawPath []uint32, wantKey []byte, taproot bool,
	doubleTweak *btcec.PrivateKey,
	singleKeyTweak wallet.KeyTweak) (psbtOriginMatch, bool, error) {

	walletPath, err := b.resolveBIP32Path(rawPath)
	if err != nil {
		return psbtOriginMatch{}, false, nil
	}

	derivedPub, err := b.deriveSpendablePubKeyByBIP32Path(ctx, walletPath)
	if err != nil {
		if isNonMatchingOriginErr(err) {
			return psbtOriginMatch{}, false, nil
		}

		return psbtOriginMatch{}, false, err
	}

	compressed := derivedPub.SerializeCompressed()
	keyMatches := bytes.Equal(compressed, wantKey)
	if taproot {
		keyMatches = bytes.Equal(compressed[1:], wantKey)
	}
	if !keyMatches {
		return psbtOriginMatch{}, false, nil
	}

	candTweak := singleKeyTweak
	if doubleTweak != nil {
		candTweak, err = buildKeyTweak(derivedPub, nil, doubleTweak)
		if err != nil {
			return psbtOriginMatch{}, false, fmt.Errorf(
				"input %d invalid key tweak: %w", idx, err,
			)
		}
	}

	return psbtOriginMatch{
		walletPath: walletPath,
		basePub:    derivedPub,
		tweak:      candTweak,
	}, true, nil
}

// ensurePsbtChainAccounts ensures any purpose-1017 key-family accounts
// referenced by in's derivation records exist on spendable wallets before
// delegating to Wallet.SignPsbt.
func (b *BtcWallet) ensurePsbtChainAccounts(ctx context.Context,
	in *psbt.PInput, ensured map[uint32]struct{}) error {

	if b.wallet.IsWatchOnly() {
		return nil
	}

	ensurePath := func(rawPath []uint32) error {
		walletPath, err := b.resolveBIP32Path(rawPath)
		if err != nil || walletPath.KeyScope != b.chainKeyScope {
			return nil
		}

		acct := walletPath.DerivationPath.Account
		if _, ok := ensured[acct]; ok {
			return nil
		}

		if err := b.ensureChainAccount(ctx, acct); err != nil {
			return err
		}
		ensured[acct] = struct{}{}

		return nil
	}

	for _, d := range in.Bip32Derivation {
		if err := ensurePath(d.Bip32Path); err != nil {
			return err
		}
	}
	for _, d := range in.TaprootBip32Derivation {
		if err := ensurePath(d.Bip32Path); err != nil {
			return err
		}
	}

	return nil
}

// extractPsbtInputTweaks parses proprietary single or double key tweaks from
// in.Unknowns.
func extractPsbtInputTweaks(in *psbt.PInput) ([]byte, *btcec.PrivateKey) {
	for _, u := range in.Unknowns {
		if bytes.Equal(u.Key, PsbtKeyTypeInputSignatureTweakSingle) {
			return u.Value, nil
		}
		if bytes.Equal(u.Key, PsbtKeyTypeInputSignatureTweakDouble) {
			doubleTweak, _ := btcec.PrivKeyFromBytes(u.Value)

			return nil, doubleTweak
		}
	}

	return nil, nil
}

// preparePsbtInput computes any key tweak for origIn, returns the first
// spendable local derivation when a pure SegWit v0 input lists multiple local
// keys, and captures a single spendable Taproot origin for candidate
// synthetic-control-block inputs before calling Wallet.SignPsbt.
func (b *BtcWallet) preparePsbtInput(ctx context.Context, idx int,
	origIn *psbt.PInput,
	ensured map[uint32]struct{}) (psbtPreparedInput, error) {

	if err := b.ensurePsbtChainAccounts(ctx, origIn, ensured); err != nil {
		return psbtPreparedInput{}, err
	}

	singleTweak, doubleTweak := extractPsbtInputTweaks(origIn)

	var (
		selectedTweak wallet.KeyTweak
		haveTweak     bool
	)
	if singleTweak != nil {
		var err error
		selectedTweak, err = buildKeyTweak(nil, singleTweak, nil)
		if err != nil {
			return psbtPreparedInput{}, fmt.Errorf(
				"input %d invalid key tweak: %w", idx, err,
			)
		}
		haveTweak = true
	}

	pureSegWitMulti := len(origIn.TaprootBip32Derivation) == 0 &&
		len(origIn.Bip32Derivation) > 1
	needDoublePub := doubleTweak != nil

	// Count up to two spendable local BIP32 derivations on pure SegWit v0
	// inputs so 2-of-2 local P2WSH inputs can narrow to the first local
	// key while still resolving any double-tweak base pubkey.
	var (
		firstSegwitLocal *psbt.Bip32Derivation
		localSegwitCount int
	)
	if pureSegWitMulti || needDoublePub {
		for _, d := range origIn.Bip32Derivation {
			match, ok, err := b.evaluateSpendablePsbtOrigin(
				ctx, idx, d.Bip32Path, d.PubKey, false,
				doubleTweak, selectedTweak,
			)
			if err != nil {
				return psbtPreparedInput{}, err
			}
			if !ok {
				continue
			}

			if !haveTweak && needDoublePub {
				selectedTweak = match.tweak
				haveTweak = true
			}
			localSegwitCount++
			if localSegwitCount == 1 {
				cloned := *d
				firstSegwitLocal = &cloned
			}
			if !pureSegWitMulti || localSegwitCount > 1 {
				break
			}
		}
	}

	hasSyntheticLeafCandidate := len(origIn.TaprootLeafScript) == 1 &&
		len(origIn.TaprootLeafScript[0].ControlBlock) == 33 &&
		len(origIn.TaprootBip32Derivation) > 0

	// Taproot selects a synthetic-leaf candidate only when localTapCount ==
	// 1 so inputs carrying more than one spendable local Taproot origin
	// stay un-narrowed for Wallet.SignPsbt to reject, while also resolving
	// doubleTweak's base public key if BIP32 records did not supply it.
	var (
		singleTapMatch psbtOriginMatch
		singleTapDeriv *psbt.TaprootBip32Derivation
		localTapCount  int
	)
	if hasSyntheticLeafCandidate || (needDoublePub && !haveTweak) {
		for _, d := range origIn.TaprootBip32Derivation {
			match, ok, err := b.evaluateSpendablePsbtOrigin(
				ctx, idx, d.Bip32Path, d.XOnlyPubKey, true,
				doubleTweak, selectedTweak,
			)
			if err != nil {
				return psbtPreparedInput{}, err
			}
			if !ok {
				continue
			}

			if !haveTweak && needDoublePub {
				selectedTweak = match.tweak
				haveTweak = true
			}
			if !hasSyntheticLeafCandidate {
				break
			}

			localTapCount++
			if localTapCount == 1 {
				singleTapMatch = match
				cloned := *d
				singleTapDeriv = &cloned
			}
			if localTapCount > 1 {
				break
			}
		}
	}

	res := psbtPreparedInput{
		tweak: selectedTweak,
	}
	if localSegwitCount > 1 {
		res.firstSegwitLocal = firstSegwitLocal
	}
	if localTapCount == 1 {
		res.taprootOrig = &singleTapMatch
		res.taprootDeriv = singleTapDeriv
	}

	return res, nil
}

// taprootLeafCommittedByControlBlock reports whether ctrl proves leafScript
// into spentOut's P2TR output key. Callers must pass a non-nil P2TR spentOut
// and parsed ctrl.
func taprootLeafCommittedByControlBlock(spentOut *wire.TxOut,
	ctrl *txscript.ControlBlock, leafScript []byte) bool {

	rootHash := ctrl.RootHash(leafScript)
	outKey := txscript.ComputeTaprootOutputKey(
		ctrl.InternalKey, rootHash,
	)

	return bytes.Equal(
		schnorr.SerializePubKey(outKey), spentOut.PkScript[2:34],
	)
}

// isRemoteSignerPlaceholderControlBlock reports whether ctrl matches the
// synthetic 33-byte control block produced by RPCKeyRing.remoteSign, whose
// internal key and parity mirror basePub with no Merkle proof bytes. Callers
// must pass a non-nil basePub and parsed ctrl.
func isRemoteSignerPlaceholderControlBlock(basePub *btcec.PublicKey,
	ctrl *txscript.ControlBlock) bool {

	if len(ctrl.InclusionProof) != 0 {
		return false
	}

	expectedOdd := basePub.SerializeCompressed()[0] ==
		input.PubKeyFormatCompressedOdd

	return ctrl.OutputKeyYIsOdd == expectedOdd && bytes.Equal(
		schnorr.SerializePubKey(ctrl.InternalKey),
		schnorr.SerializePubKey(basePub),
	)
}

// signSyntheticTaprootLeafInput signs a single-leaf Taproot script-path input
// whose control block matches the RPCKeyRing.remoteSign placeholder (an empty
// inclusion proof mirroring the signer's base public key) directly through
// Wallet.ComputeRawSig. It returns (handled, stagedSig, err).
func (b *BtcWallet) signSyntheticTaprootLeafInput(ctx context.Context,
	packet *psbt.Packet, idx int, spentOut *wire.TxOut,
	prevOutFetcher *txscript.MultiPrevOutFetcher,
	sigHashes **txscript.TxSigHashes,
	prepared psbtPreparedInput) (bool, *psbt.TaprootScriptSpendSig,
	error) {

	in := &packet.Inputs[idx]
	if len(prepared.taprootDeriv.LeafHashes) != 1 || spentOut == nil {
		return false, nil, nil
	}

	if !txscript.IsPayToTaproot(spentOut.PkScript) {
		return false, nil, nil
	}

	tapDeriv := prepared.taprootDeriv
	leafScript := in.TaprootLeafScript[0]
	leaf := txscript.TapLeaf{
		LeafVersion: leafScript.LeafVersion,
		Script:      leafScript.Script,
	}
	leafHash := leaf.TapHash()
	if !bytes.Equal(leafHash[:], tapDeriv.LeafHashes[0]) {
		return false, nil, nil
	}

	ctrl, err := txscript.ParseControlBlock(leafScript.ControlBlock)
	if err != nil || ctrl.LeafVersion != leafScript.LeafVersion {
		return false, nil, nil
	}

	// Standard PSBT inputs with a valid control block stay on
	// Wallet.SignPsbt. Genuine malformed or mismatched control blocks
	// that do not match the remote-signer placeholder also stay on
	// Wallet.SignPsbt so commitment checks are not bypassed.
	committed := taprootLeafCommittedByControlBlock(
		spentOut, ctrl, leafScript.Script,
	)
	placeholder := isRemoteSignerPlaceholderControlBlock(
		prepared.taprootOrig.basePub, ctrl,
	)
	if committed || !placeholder {
		return false, nil, nil
	}

	signerXOnly, err := prepared.taprootOrig.signerXOnly(prepared.tweak)
	if err != nil {
		return true, nil, err
	}

	for _, existing := range in.TaprootScriptSpendSig {
		if bytes.Equal(existing.XOnlyPubKey, signerXOnly) &&
			bytes.Equal(existing.LeafHash, leafHash[:]) {

			return true, nil, nil
		}
	}

	if *sigHashes == nil {
		*sigHashes = txscript.NewTxSigHashes(
			packet.UnsignedTx, prevOutFetcher,
		)
	}

	rawSig, err := b.computeRawSig(ctx, &wallet.RawSigParams{
		Tx:         packet.UnsignedTx,
		InputIndex: idx,
		Output:     spentOut,
		SigHashes:  *sigHashes,
		HashType:   in.SighashType,
		Path:       prepared.taprootOrig.walletPath,
		Tweak:      prepared.tweak,
		Details: wallet.TaprootSpendDetails{
			SpendPath:     wallet.ScriptPathSpend,
			WitnessScript: leafScript.Script,
		},
	})
	if err != nil {
		if isNonMatchingOriginErr(err) {
			return true, nil, nil
		}

		return true, nil, err
	}

	sigBytes := bytes.Clone(rawSig[:schnorr.SignatureSize])
	stagedSig := &psbt.TaprootScriptSpendSig{
		XOnlyPubKey: signerXOnly,
		LeafHash:    bytes.Clone(leafHash[:]),
		Signature:   sigBytes,
		SigHash:     in.SighashType,
	}

	return true, stagedSig, nil
}

// psbtSigningStage manages optional lazy working-copy cloning and staged
// synthetic-Taproot signatures during SignPsbt.
type psbtSigningStage struct {
	origPacket     *psbt.Packet
	workingPacket  *psbt.Packet
	prevOutFetcher *txscript.MultiPrevOutFetcher
	sigHashes      *txscript.TxSigHashes
	syntheticSigs  map[int]*psbt.TaprootScriptSpendSig
}

// working returns a lazily cloned copy of origPacket, preserving caller
// inputs while staging derivation filtering or signature mutations safely.
func (s *psbtSigningStage) working() (*psbt.Packet, error) {
	if s.workingPacket == nil {
		cloned, err := clonePsbtPacket(s.origPacket)
		if err != nil {
			return nil, err
		}
		s.workingPacket = cloned
	}

	return s.workingPacket, nil
}

// tryStageSyntheticTaprootInput signs a single-leaf synthetic-Taproot input
// directly when its control block matches the remote-signer placeholder and
// strips Taproot signing fields on the delegated working packet.
func (b *BtcWallet) tryStageSyntheticTaprootInput(ctx context.Context,
	stage *psbtSigningStage, idx int,
	prepared psbtPreparedInput) (bool, error) {

	if prepared.taprootOrig == nil {
		return false, nil
	}

	if stage.prevOutFetcher == nil {
		fetcher, err := wallet.PsbtPrevOutputFetcher(stage.origPacket)
		if err != nil {
			return false, err
		}
		stage.prevOutFetcher = fetcher
	}

	outPoint := stage.origPacket.UnsignedTx.TxIn[idx].PreviousOutPoint
	spentOut := stage.prevOutFetcher.FetchPrevOutput(outPoint)

	// Stage remote-signer synthetic-Taproot signatures outside the
	// delegated packet and clear the input's Taproot fields there so
	// Wallet.SignPsbt skips control-block validation while the caller
	// packet stays untouched until all inputs succeed.
	handled, stagedSig, err := b.signSyntheticTaprootLeafInput(
		ctx, stage.origPacket, idx, spentOut, stage.prevOutFetcher,
		&stage.sigHashes, prepared,
	)
	if err != nil || !handled {
		return false, err
	}

	working, err := stage.working()
	if err != nil {
		return false, err
	}

	workIn := &working.Inputs[idx]
	workIn.Bip32Derivation = nil
	workIn.TaprootBip32Derivation = nil
	workIn.TaprootLeafScript = nil
	workIn.TaprootScriptSpendSig = nil
	if stagedSig != nil {
		stage.syntheticSigs[idx] = stagedSig
	}

	return true, nil
}

// SignPsbt expects a partial transaction with all inputs and outputs fully
// declared and tries to sign all unsigned inputs that have all required fields
// (UTXO information, BIP32 derivation information, witness or sig scripts) set.
// If no error is returned, the PSBT is ready to be given to the next signer or
// to be finalized if lnd was the last signer.
//
// NOTE: This method only signs inputs (and only those it can sign), it does not
// perform any other tasks (such as coin selection, UTXO locking or
// input/output/fee value validation, PSBT finalization). Any input that is
// incomplete will be skipped.
func (b *BtcWallet) SignPsbt(packet *psbt.Packet) ([]uint32, error) {
	err := psbt.InputsReadyToSign(packet)
	if err != nil {
		return nil, err
	}

	ctx := context.Background()

	stage := &psbtSigningStage{
		origPacket:    packet,
		syntheticSigs: make(map[int]*psbt.TaprootScriptSpendSig),
	}
	var (
		walletTweaks map[int]wallet.KeyTweak
		ensuredAccts = make(map[uint32]struct{})
	)
	for idx := range packet.Inputs {
		in := &packet.Inputs[idx]
		if len(in.FinalScriptSig) > 0 ||
			len(in.FinalScriptWitness) > 0 {

			continue
		}
		if len(in.Bip32Derivation) == 0 &&
			len(in.TaprootBip32Derivation) == 0 {

			continue
		}

		prepared, err := b.preparePsbtInput(
			ctx, idx, in, ensuredAccts,
		)
		if err != nil {
			return nil, err
		}

		// Wallet.SignPsbt accepts at most one spendable local BIP32
		// origin on an input, so lazily clone packet only when a pure
		// SegWit v0 input has multiple spendable local origins.
		if prepared.firstSegwitLocal != nil {
			working, err := stage.working()
			if err != nil {
				return nil, err
			}
			working.Inputs[idx].Bip32Derivation =
				[]*psbt.Bip32Derivation{
					prepared.firstSegwitLocal,
				}
		}

		handled, err := b.tryStageSyntheticTaprootInput(
			ctx, stage, idx, prepared,
		)
		if err != nil {
			return nil, err
		}
		if handled {
			continue
		}

		if prepared.tweak != (wallet.KeyTweak{}) {
			if walletTweaks == nil {
				walletTweaks = make(map[int]wallet.KeyTweak)
			}
			walletTweaks[idx] = prepared.tweak
		}
	}

	targetPacket := packet
	if stage.workingPacket != nil {
		targetPacket = stage.workingPacket
	}

	res, err := b.wallet.SignPsbt(ctx, &wallet.SignPsbtParams{
		Packet:      targetPacket,
		InputTweaks: walletTweaks,
	})
	if err != nil {
		return nil, err
	}

	// Copy staged signatures onto packet only after signing succeeds so
	// caller-supplied metadata stays intact.
	signedInputs := slices.Clone(res.SignedInputs)
	if stage.workingPacket != nil {
		for _, signedIdx := range res.SignedInputs {
			idx := int(signedIdx)
			packet.Inputs[idx].PartialSigs =
				stage.workingPacket.Inputs[idx].PartialSigs
			packet.Inputs[idx].TaprootKeySpendSig =
				stage.workingPacket.Inputs[idx].
					TaprootKeySpendSig
			packet.Inputs[idx].TaprootScriptSpendSig =
				stage.workingPacket.Inputs[idx].
					TaprootScriptSpendSig
		}
	}
	for idx, stagedSig := range stage.syntheticSigs {
		packet.Inputs[idx].TaprootScriptSpendSig = append(
			packet.Inputs[idx].TaprootScriptSpendSig, stagedSig,
		)
		signedInputs = append(signedInputs, uint32(idx))
	}

	slices.Sort(signedInputs)

	return signedInputs, nil
}

// validateSigningMethod attempts to detect the signing method that is required
// to sign for the given PSBT input and makes sure all information is available
// to do so.
func validateSigningMethod(in *psbt.PInput) (input.SignMethod, error) {
	script, err := txscript.ParsePkScript(in.WitnessUtxo.PkScript)
	if err != nil {
		return 0, fmt.Errorf("error detecting signing method, "+
			"couldn't parse pkScript: %v", err)
	}

	switch script.Class() {
	case txscript.WitnessV0PubKeyHashTy, txscript.ScriptHashTy,
		txscript.WitnessV0ScriptHashTy:

		return input.WitnessV0SignMethod, nil

	case txscript.WitnessV1TaprootTy:
		if len(in.TaprootBip32Derivation) == 0 {
			return 0, fmt.Errorf("cannot sign for taproot input " +
				"without taproot BIP0032 derivation info")
		}

		// Currently, we only support creating one signature per input.
		//
		// TODO(guggero): Should we support signing multiple paths at
		// the same time? What are the performance and security
		// implications?
		if len(in.TaprootBip32Derivation) > 1 {
			return 0, fmt.Errorf("unsupported multiple taproot " +
				"BIP0032 derivation info found, can only " +
				"sign for one at a time")
		}

		derivation := in.TaprootBip32Derivation[0]
		switch {
		// No leaf hashes means this is the internal key we're signing
		// with, so it's a key spend. And no merkle root means this is
		// a BIP0086 output we're signing for.
		case len(derivation.LeafHashes) == 0 &&
			len(in.TaprootMerkleRoot) == 0:

			return input.TaprootKeySpendBIP0086SignMethod, nil

		// A non-empty merkle root means we committed to a taproot hash
		// that we need to use in the tap tweak.
		case len(derivation.LeafHashes) == 0:
			// Getting here means the merkle root isn't empty, but
			// is it exactly the length we need?
			if len(in.TaprootMerkleRoot) != sha256.Size {
				return 0, fmt.Errorf("invalid taproot merkle "+
					"root length, got %d expected %d",
					len(in.TaprootMerkleRoot), sha256.Size)
			}

			return input.TaprootKeySpendSignMethod, nil

		// Currently, we only support signing for one leaf at a time.
		//
		// TODO(guggero): Should we support signing multiple paths at
		// the same time? What are the performance and security
		// implications?
		case len(derivation.LeafHashes) == 1:
			// If we're supposed to be signing for a leaf hash, we
			// also expect the leaf script that hashes to that hash
			// in the appropriate field.
			if len(in.TaprootLeafScript) != 1 {
				return 0, fmt.Errorf("specified leaf hash in " +
					"taproot BIP0032 derivation but " +
					"missing taproot leaf script")
			}

			leafScript := in.TaprootLeafScript[0]
			leaf := txscript.TapLeaf{
				LeafVersion: leafScript.LeafVersion,
				Script:      leafScript.Script,
			}
			leafHash := leaf.TapHash()
			if !bytes.Equal(leafHash[:], derivation.LeafHashes[0]) {
				return 0, fmt.Errorf("specified leaf hash in" +
					"taproot BIP0032 derivation but " +
					"corresponding taproot leaf script " +
					"was not found")
			}

			return input.TaprootScriptSpendSignMethod, nil

		default:
			return 0, fmt.Errorf("unsupported number of leaf " +
				"hashes in taproot BIP0032 derivation info, " +
				"can only sign for one at a time")
		}

	default:
		return 0, fmt.Errorf("unsupported script class for signing "+
			"PSBT: %v", script.Class())
	}
}

// EstimateInputWeight estimates the weight of a PSBT input and adds it to the
// passed in TxWeightEstimator. It returns an error if the input type is
// unknown or unsupported. Only inputs that have a known witness size are
// supported, which is P2WKH, NP2WKH and P2TR (key spend path).
func EstimateInputWeight(in *psbt.PInput, w *input.TxWeightEstimator) error {
	if in.WitnessUtxo == nil {
		return ErrInputMissingUTXOInfo
	}

	pkScript := in.WitnessUtxo.PkScript
	switch {
	case txscript.IsPayToScriptHash(pkScript):
		w.AddNestedP2WKHInput()

	case txscript.IsPayToWitnessPubKeyHash(pkScript):
		w.AddP2WKHInput()

	case txscript.IsPayToWitnessScriptHash(pkScript):
		return fmt.Errorf("P2WSH inputs are not supported, cannot "+
			"estimate witness size for script spend: %w",
			ErrScriptSpendFeeEstimationUnsupported)

	case txscript.IsPayToTaproot(pkScript):
		signMethod, err := validateSigningMethod(in)
		if err != nil {
			return fmt.Errorf("error determining p2tr signing "+
				"method: %w", err)
		}

		switch signMethod {
		// For p2tr key spend paths.
		case input.TaprootKeySpendBIP0086SignMethod,
			input.TaprootKeySpendSignMethod:

			w.AddTaprootKeySpendInput(in.SighashType)

		// For p2tr script spend path.
		case input.TaprootScriptSpendSignMethod:
			return fmt.Errorf("P2TR inputs are not supported, "+
				"cannot estimate witness size for script "+
				"spend: %w",
				ErrScriptSpendFeeEstimationUnsupported)

		default:
			return fmt.Errorf("unsupported signing method for "+
				"PSBT signing: %v", signMethod)
		}

	default:
		return fmt.Errorf("unknown input type for script %x: %w",
			pkScript, ErrUnsupportedScript)
	}

	return nil
}

// populateMissingInputDerivations attaches wallet-owned BIP-0032 derivation and
// script metadata to any unfinalized PSBT input that omits origin records, such
// as PSBTs funded from children of imported watch-only account xpubs with
// recoverable HD origins.
func (b *BtcWallet) populateMissingInputDerivations(packet *psbt.Packet) {
	prevOutFetcher, err := wallet.PsbtPrevOutputFetcher(packet)
	if err != nil {
		return
	}

	for idx := range packet.Inputs {
		in := &packet.Inputs[idx]
		if len(in.FinalScriptSig) > 0 ||
			len(in.FinalScriptWitness) > 0 {

			continue
		}
		if len(in.Bip32Derivation) > 0 ||
			len(in.TaprootBip32Derivation) > 0 {

			continue
		}

		spentOut := prevOutFetcher.FetchPrevOutput(
			packet.UnsignedTx.TxIn[idx].PreviousOutPoint,
		)
		if spentOut == nil {
			continue
		}

		scriptInfo, err := b.ScriptForOutput(spentOut)
		if err != nil || scriptInfo.Derivation == nil ||
			scriptInfo.PubKey == nil {

			continue
		}

		bip32Deriv, trDeriv, _, err := Bip32DerivationFromAddress(
			&scriptInfo.AddressInfo,
		)
		if err != nil {
			continue
		}

		if txscript.IsPayToTaproot(spentOut.PkScript) {
			trDerivations := []*psbt.TaprootBip32Derivation{trDeriv}
			in.TaprootBip32Derivation = trDerivations
			if len(in.TaprootInternalKey) == 0 {
				in.TaprootInternalKey = trDeriv.XOnlyPubKey
			}

			continue
		}

		in.Bip32Derivation = []*psbt.Bip32Derivation{bip32Deriv}
		if in.SighashType == txscript.SigHashDefault {
			in.SighashType = txscript.SigHashAll
		}
		if len(in.RedeemScript) == 0 &&
			len(scriptInfo.RedeemScript) > 0 {

			in.RedeemScript = scriptInfo.RedeemScript
		}
	}
}

// populateFundedOrigins completes root origins for named XPub
// children. Funding already supplies spend metadata such as redeem scripts
// and Taproot internal keys, even when it lacks the root origin.
func (b *BtcWallet) populateFundedOrigins(packet *psbt.Packet,
	changeIndex int32) error {

	b.populateMissingInputDerivations(packet)

	if changeIndex < 0 {
		return nil
	}

	out := &packet.Outputs[changeIndex]
	if len(out.Bip32Derivation) > 0 || len(out.TaprootBip32Derivation) > 0 {
		return nil
	}

	txOut := packet.UnsignedTx.TxOut[changeIndex]
	info, err := b.ScriptForOutput(txOut)
	if err != nil {
		return err
	}
	if info.Derivation == nil {
		return nil
	}

	bip32, tr, _, err := Bip32DerivationFromAddress(&info.AddressInfo)
	if err != nil {
		return err
	}

	out.Bip32Derivation = []*psbt.Bip32Derivation{bip32}
	if txscript.IsPayToTaproot(txOut.PkScript) {
		out.TaprootBip32Derivation = []*psbt.TaprootBip32Derivation{tr}
	}

	return nil
}

// FinalizePsbt expects a partial transaction with all inputs and outputs fully
// declared and tries to sign all inputs that belong to the specified account.
// Lnd must be the last signer of the transaction. That means, if there are any
// unsigned non-witness inputs or inputs without UTXO information attached or
// inputs without witness data that do not belong to lnd's wallet, this method
// will fail. If no error is returned, the PSBT is ready to be extracted and the
// final TX within to be broadcast.
//
// NOTE: This method does NOT publish the transaction after it's been
// finalized successfully.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) FinalizePsbt(packet *psbt.Packet, accountName string) error {
	ctx := context.Background()

	// A watch-only account may finalize supplied signatures, but it
	// cannot request that the wallet add any of its own.
	watchOnly := accountName == waddrmgr.ImportedAddrAccountName
	switch accountName {
	case lnwallet.DefaultAccountName, waddrmgr.ImportedAddrAccountName:
	default:
		account, err := b.lookupCustomAccountInfo(ctx, accountName)
		if err != nil {
			return err
		}
		watchOnly = account.IsWatchOnly
	}

	if err := psbt.InputsReadyToSign(packet); err != nil {
		return b.wallet.FinalizePsbt(ctx, packet)
	}

	// Clone the packet before enriching missing derivations so caller state
	// remains untouched if finalization fails.
	workingPacket, err := clonePsbtPacket(packet)
	if err != nil {
		return err
	}

	if watchOnly {
		// Finalize before delegation so btcwallet checks the complete
		// scripts without signing any input.
		if err := psbt.MaybeFinalizeAll(workingPacket); err != nil {
			return err
		}
	} else {
		b.populateMissingInputDerivations(workingPacket)
	}

	if err := b.wallet.FinalizePsbt(ctx, workingPacket); err != nil {
		return err
	}

	*packet = *workingPacket

	return nil
}

// DecorateInputs fetches the UTXO information of all inputs it can identify and
// adds the required information to the package's inputs. The failOnUnknown
// boolean controls whether the method should return an error if it cannot
// identify an input or if it should just skip it.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) DecorateInputs(packet *psbt.Packet,
	failOnUnknown bool) error {

	_, err := b.wallet.DecorateInputs(
		context.Background(), packet, !failOnUnknown,
	)

	return err
}

// lookupCustomAccountInfo finds the named account in default scope order.
func (b *BtcWallet) lookupCustomAccountInfo(ctx context.Context,
	name string) (wallet.AccountInfo, error) {

	accounts, err := b.wallet.ListAccountsByName(ctx, name)
	if err != nil && !keychain.IsAccountNotFoundErr(err) {
		return wallet.AccountInfo{}, err
	}

	for _, scope := range waddrmgr.DefaultKeyScopes {
		for i := range accounts {
			if accounts[i].KeyScope == scope {
				return accounts[i], nil
			}
		}
	}

	return wallet.AccountInfo{}, newAccountNotFoundError(name)
}

// Bip32DerivationFromKeyDesc returns the default and Taproot BIP-0032 key
// derivation information from the given key descriptor information.
func Bip32DerivationFromKeyDesc(keyDesc keychain.KeyDescriptor,
	coinType uint32) (*psbt.Bip32Derivation, *psbt.TaprootBip32Derivation,
	string) {

	bip32Derivation := &psbt.Bip32Derivation{
		PubKey: keyDesc.PubKey.SerializeCompressed(),
		Bip32Path: []uint32{
			keychain.BIP0043Purpose + hdkeychain.HardenedKeyStart,
			coinType + hdkeychain.HardenedKeyStart,
			uint32(keyDesc.Family) +
				uint32(hdkeychain.HardenedKeyStart),
			0,
			keyDesc.Index,
		},
	}

	derivationPath := fmt.Sprintf(
		"m/%d'/%d'/%d'/%d/%d", keychain.BIP0043Purpose, coinType,
		keyDesc.Family, 0, keyDesc.Index,
	)

	return bip32Derivation, &psbt.TaprootBip32Derivation{
		XOnlyPubKey:          bip32Derivation.PubKey[1:],
		MasterKeyFingerprint: bip32Derivation.MasterKeyFingerprint,
		Bip32Path:            bip32Derivation.Bip32Path,
		LeafHashes:           make([][]byte, 0),
	}, derivationPath
}

// Bip32DerivationFromAddress returns the default and Taproot BIP-0032 key
// derivation information from the given wallet address metadata.
func Bip32DerivationFromAddress(
	addr *wallet.AddressInfo) (*psbt.Bip32Derivation,
	*psbt.TaprootBip32Derivation, string, error) {

	if addr == nil || addr.PubKey == nil {
		return nil, nil, "", fmt.Errorf("address is not a pubkey " +
			"address")
	}

	if addr.Derivation == nil {
		return nil, nil, "", fmt.Errorf("address is an imported " +
			"public key, can't derive BIP32 path")
	}

	scope := addr.Derivation.KeyScope
	bip32Derivation := &psbt.Bip32Derivation{
		PubKey:               addr.PubKey.SerializeCompressed(),
		MasterKeyFingerprint: addr.Derivation.MasterKeyFingerprint,
		Bip32Path: []uint32{
			scope.Purpose + hdkeychain.HardenedKeyStart,
			scope.Coin + hdkeychain.HardenedKeyStart,
			addr.Derivation.Account + hdkeychain.HardenedKeyStart,
			addr.Derivation.Branch,
			addr.Derivation.Index,
		},
	}

	derivationPath := fmt.Sprintf(
		"m/%d'/%d'/%d'/%d/%d", scope.Purpose, scope.Coin,
		addr.Derivation.Account, addr.Derivation.Branch,
		addr.Derivation.Index,
	)

	return bip32Derivation, &psbt.TaprootBip32Derivation{
		XOnlyPubKey:          bip32Derivation.PubKey[1:],
		MasterKeyFingerprint: bip32Derivation.MasterKeyFingerprint,
		Bip32Path:            bip32Derivation.Bip32Path,
		LeafHashes:           make([][]byte, 0),
	}, derivationPath, nil
}
