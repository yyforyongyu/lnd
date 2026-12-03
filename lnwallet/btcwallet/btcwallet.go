package btcwallet

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/pkg/btcunit"
	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wallet/txauthor"
	"github.com/btcsuite/btcwallet/wallet/txrules"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightninglabs/neutrino"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
)

const (
	defaultAccount = uint32(waddrmgr.DefaultAccountNum)

	// maxLightningKeyFamilyAccount is the highest purpose-1017 account
	// index eagerly initialized for Lightning key families.
	maxLightningKeyFamilyAccount = uint32(255)

	// dryRunImportAccountNumAddrs represents the number of addresses we'll
	// derive for an imported account's external and internal branch when a
	// dry run is attempted.
	dryRunImportAccountNumAddrs = 5

	// UnconfirmedHeight is the special case end height that is used to
	// obtain unconfirmed transactions from ListTransactionDetails.
	UnconfirmedHeight int32 = -1

	// NoExpiryLeaseConfs is the single positive confirmation depth
	// supported by btcwallet's persisted no-expiry output leases, which
	// release once a spending tx reaches one confirmation.
	NoExpiryLeaseConfs uint32 = 1

	// walletSyncTipMaxAge is lnd's freshness limit for a synced chain tip.
	walletSyncTipMaxAge = 2 * time.Hour
)

var (
	// LndDefaultKeyScopes is the list of default key scopes that lnd adds
	// to its wallet.
	LndDefaultKeyScopes = []waddrmgr.KeyScope{
		waddrmgr.KeyScopeBIP0049Plus,
		waddrmgr.KeyScopeBIP0084,
		waddrmgr.KeyScopeBIP0086,
	}

	// ErrUnsupportedLeaseSpendConfs is returned when a caller requests a
	// ReleaseAfterSpendConfs depth other than NoExpiryLeaseConfs.
	ErrUnsupportedLeaseSpendConfs = errors.New(
		"unsupported release-after-spend confirmation depth",
	)
)

// ManagedWallet is the wallet used by BtcWallet and its internal callers.
//
//nolint:interfacebloat // One seam composes the roles of the adapter's wallet.
type ManagedWallet interface {
	base.Controller
	base.AccountManager
	base.AddressManager
	base.UtxoManager
	base.TxCreator
	base.TxReader
	base.TxWriter
	base.TxSubscriber

	base.TxPublisher
	base.PsbtManager
	base.UnsafeSigner

	IsWatchOnly() bool
}

var _ ManagedWallet = (*base.Wallet)(nil)

// BtcWallet is an implementation of the lnwallet.WalletController interface
// backed by a managed btcwallet instance.
type BtcWallet struct {
	// wallet provides the btcwallet operations used by this adapter.
	wallet ManagedWallet

	manager *base.Manager

	backend base.DBBackend

	chain chain.Interface

	cfg *Config

	netParams *chaincfg.Params

	chainKeyScope waddrmgr.KeyScope

	// accountMtx serialises CreateAccount, ImportAccount, and on-demand
	// purpose-1017 account creation.
	accountMtx sync.Mutex

	blockCache *blockcache.BlockCache

	// lightningAcctsInit caches whether purpose-1017 accounts 0..255 have
	// already been initialized on this spendable wallet.
	lightningAcctsInit atomic.Bool

	*input.MusigSessionManager
}

// Compile-time checks to ensure that BtcWallet implements WalletController and
// BlockChainIO.
var _ lnwallet.WalletController = (*BtcWallet)(nil)
var _ lnwallet.BlockChainIO = (*BtcWallet)(nil)

// New returns a new initialized instance of BtcWallet given a valid
// configuration struct.
func New(cfg Config, blockCache *blockcache.BlockCache) (*BtcWallet, error) {
	ctx := context.Background()

	chainKeyScope := waddrmgr.KeyScope{
		Purpose: keychain.BIP0043Purpose,
		Coin:    cfg.CoinType,
	}

	pubPass := cfg.PublicPass
	if len(pubPass) == 0 {
		pubPass = defaultPubPassphrase
	}
	if len(cfg.PrivatePass) == 0 {
		cfg.PrivatePass = lnwallet.DefaultPrivatePassphrase
	}

	if cfg.ManagerConfig == nil {
		return nil, errors.New("missing wallet manager config")
	}

	mgrCfg := *cfg.ManagerConfig
	switch {
	case mgrCfg.ChainParams.Name != "" && cfg.NetParams != nil:
		if mgrCfg.ChainParams.Net != cfg.NetParams.Net ||
			mgrCfg.ChainParams.Name != cfg.NetParams.Name {

			return nil, fmt.Errorf("conflicting wallet network "+
				"parameters: config %s (%v) vs manager %s (%v)",
				cfg.NetParams.Name, cfg.NetParams.Net,
				mgrCfg.ChainParams.Name, mgrCfg.ChainParams.Net)
		}

	case mgrCfg.ChainParams.Name == "" && cfg.NetParams != nil:
		mgrCfg.ChainParams = *cfg.NetParams

	case cfg.NetParams == nil && mgrCfg.ChainParams.Name != "":
		params := mgrCfg.ChainParams
		cfg.NetParams = &params

	default:
		return nil, errors.New("missing wallet network parameters")
	}

	chainSrc := cfg.ChainSource
	if chainSrc == nil {
		chainSrc = mgrCfg.ChainSource
	}
	if chainSrc == nil {
		return nil, errors.New("missing wallet chain source")
	}
	mgrCfg.ChainSource = chainSrc

	// Resolve the effective recovery lookahead once from Config or the
	// underlying ManagerConfig so both Manager.Create and GetRecoveryInfo
	// honor a manager-supplied window when Config.RecoveryWindow is unset.
	if cfg.RecoveryWindow > 0 {
		mgrCfg.RecoveryWindow = cfg.RecoveryWindow
	} else {
		cfg.RecoveryWindow = mgrCfg.RecoveryWindow
	}
	if mgrCfg.Backend == base.DBBackendKVDB &&
		len(mgrCfg.KVDBPubPassphrase) == 0 {

		mgrCfg.KVDBPubPassphrase = pubPass
	}

	var (
		mgr = cfg.Manager
		w   = cfg.Wallet
		err error
	)
	cleanupOwned := func() {
		if cfg.Wallet != nil {
			return
		}
		_ = mgr.Stop()
		chainSrc.Stop()
		chainSrc.WaitForShutdown()
	}

	if w == nil {
		var opened *base.Wallet
		mgr, opened, err = openOrCreateManagedWallet(
			ctx, &cfg, mgrCfg, chainSrc, pubPass, cfg.PrivatePass,
		)
		if err != nil {
			return nil, err
		}
		w = opened
	}

	// Enforce watch-only custody consistency and perform any requested
	// legacy KVDB watch-only conversion before returning BtcWallet so
	// callers reading InternalWallet() observe the converted wallet.
	if w.IsWatchOnly() && !cfg.WatchOnly {
		cleanupOwned()
		return nil, fmt.Errorf("wallet is watch-only but we expect " +
			"it not to be; check if remote signing was disabled " +
			"by accident")
	}

	if !w.IsWatchOnly() && cfg.WatchOnly && cfg.MigrateWatchOnly {
		if mgrCfg.Backend != base.DBBackendKVDB {
			cleanupOwned()
			return nil, fmt.Errorf(
				"--remotesigner.migrate-wallet-to-watch-only "+
					"is only supported for legacy kvdb "+
					"wallets, not backend %v",
				mgrCfg.Backend,
			)
		}

		newMgr, newWallet, err := migrateKVDBWalletToWatchOnly(
			ctx, mgr, mgrCfg, pubPass, cfg.PrivatePass,
			cfg.NetParams,
			chainKeyScope,
		)
		if err != nil {
			cleanupOwned()
			return nil, err
		}

		mgr = newMgr
		w = newWallet
	}

	finalWallet := &BtcWallet{
		cfg:           &cfg,
		wallet:        w,
		manager:       mgr,
		backend:       mgrCfg.Backend,
		chain:         chainSrc,
		netParams:     cfg.NetParams,
		chainKeyScope: chainKeyScope,
		blockCache:    blockCache,
	}

	finalWallet.MusigSessionManager = input.NewMusigSessionManager(
		finalWallet.fetchPrivKey,
	)

	return finalWallet, nil
}

// ensureKVDBScope fetches or initializes a waddrmgr scoped key manager within
// an open read-write KVDB tx.
func ensureKVDBScope(ns walletdb.ReadWriteBucket, addrMgr *waddrmgr.Manager,
	scope waddrmgr.KeyScope, schema waddrmgr.ScopeAddrSchema) (
	waddrmgr.AccountStore, error) {

	scopedStore, err := addrMgr.FetchScopedKeyManager(scope)
	if waddrmgr.IsError(err, waddrmgr.ErrScopeNotFound) {
		scopedStore, err = addrMgr.NewScopedKeyManager(
			ns, scope, schema,
		)
	}

	return scopedStore, err
}

// ensureKVDBScopesAndAccounts initializes any missing default scopes and
// purpose-1017 Lightning key-family accounts 0..255 inside one KVDB tx before
// purging private key material.
func ensureKVDBScopesAndAccounts(ns walletdb.ReadWriteBucket,
	addrMgr *waddrmgr.Manager, privPass []byte,
	chainKeyScope waddrmgr.KeyScope) error {

	if err := addrMgr.Unlock(ns, privPass); err != nil {
		return err
	}

	for _, scope := range LndDefaultKeyScopes {
		schema := waddrmgr.ScopeAddrMap[scope]
		if _, err := ensureKVDBScope(
			ns, addrMgr, scope, schema,
		); err != nil {
			return err
		}
	}

	lnSchema := waddrmgr.ScopeAddrMap[waddrmgr.KeyScopeBIP0084]
	lnStore, err := ensureKVDBScope(ns, addrMgr, chainKeyScope, lnSchema)
	if err != nil {
		return err
	}

	lnScopedMgr, ok := lnStore.(*waddrmgr.ScopedKeyManager)
	if !ok {
		return fmt.Errorf("unexpected purpose-1017 scope store %T",
			lnStore)
	}

	for acct := uint32(1); acct <= maxLightningKeyFamilyAccount; acct++ {
		_, err := lnScopedMgr.AccountName(ns, acct)
		if err == nil {
			continue
		}
		if !waddrmgr.IsError(err, waddrmgr.ErrAccountNotFound) {
			return err
		}

		if err := lnScopedMgr.NewRawAccount(ns, acct); err != nil {
			return err
		}
	}

	return nil
}

// migrateKVDBWalletToWatchOnly stops the active Manager, ensures default scopes
// and Lightning key-family accounts 0..255 exist inside a single KVDB tx while
// converting waddrmgr to watch-only, and restarts Manager.
//
// Deprecated: Retained strictly for migrating legacy KVDB wallets (slated for
// removal when KVDB wallet support is retired); native SQL wallets enforce
// immutable watch-only custody at creation time per ADR-0012.
func migrateKVDBWalletToWatchOnly(ctx context.Context, mgr *base.Manager,
	mgrCfg base.ManagerConfig, pubPass, privPass []byte,
	netParams *chaincfg.Params,
	chainKeyScope waddrmgr.KeyScope) (*base.Manager, *base.Wallet, error) {

	// An injected wallet may lack the Manager and storage needed to
	// release its Bolt lock before converting it.
	if mgr == nil || (mgrCfg.OpenKVDB == nil && mgrCfg.DataSource == "") {
		return nil, nil, errors.New("watch-only migration requires " +
			"active KVDB manager and storage config")
	}

	if err := mgr.Stop(); err != nil {
		return nil, nil, fmt.Errorf("stop wallet manager before "+
			"watch-only migration: %w", err)
	}

	// Reopen only the configured database after the Manager releases it.
	var kvDB walletdb.DB
	var err error
	if mgrCfg.OpenKVDB != nil {
		kvDB, err = mgrCfg.OpenKVDB(ctx)
	} else {
		kvDB, err = kvdb.Open(
			kvdb.BoltBackendName, mgrCfg.DataSource,
			mgrCfg.NoFreelistSync,
			cmp.Or(mgrCfg.Timeout, kvdb.DefaultDBTimeout), false,
		)
	}

	if err != nil {
		return nil, nil, fmt.Errorf("open kvdb for watch-only "+
			"migration: %w", err)
	}

	convErr := walletdb.Update(kvDB, func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket(waddrmgr.NamespaceKey)
		if ns == nil {
			return errors.New("waddrmgr namespace bucket missing")
		}

		addrMgr, err := waddrmgr.Open(ns, pubPass, netParams)
		if err != nil {
			return err
		}
		defer func() {
			addrMgr.Close()
		}()

		err = ensureKVDBScopesAndAccounts(
			ns, addrMgr, privPass, chainKeyScope,
		)
		if err != nil {
			return err
		}

		return addrMgr.ConvertToWatchingOnly(ns)
	})
	closeErr := kvDB.Close()
	if convErr != nil {
		return nil, nil, fmt.Errorf("convert kvdb wallet to "+
			"watch-only: %w", convErr)
	}
	if closeErr != nil {
		return nil, nil, fmt.Errorf("close kvdb after watch-only "+
			"migration: %w", closeErr)
	}

	mgrCfg.KVDBPubPassphrase = pubPass
	newMgr, err := base.NewManager(ctx, mgrCfg)
	if err != nil {
		return nil, nil, err
	}
	wallets, err := newMgr.Start(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(wallets) == 0 {
		_ = newMgr.Stop()
		return nil, nil, errors.New("watch-only wallet missing after " +
			"migration")
	}
	if !wallets[0].IsWatchOnly() {
		_ = newMgr.Stop()
		return nil, nil, errors.New("wallet remained spendable after " +
			"watch-only migration")
	}

	return newMgr, wallets[0], nil
}

// openOrCreateManagedWallet starts the supplied chain source, initializes a
// wallet.Manager, and opens the existing wallet or creates a new one when the
// caller did not inject a pre-opened Wallet.
func openOrCreateManagedWallet(ctx context.Context, cfg *Config,
	mgrCfg base.ManagerConfig, chainSrc chain.Interface, pubPass,
	privPass []byte) (*base.Manager, *base.Wallet, error) {

	if err := chainSrc.Start(ctx); err != nil {
		return nil, nil, err
	}
	stopChain := func() {
		chainSrc.Stop()
		chainSrc.WaitForShutdown()
	}

	mgr, err := base.NewManager(ctx, mgrCfg)
	if err != nil {
		stopChain()

		return nil, nil, err
	}

	wallets, err := mgr.Start(ctx)
	if err != nil {
		stopChain()

		return nil, nil, err
	}

	// lnd opens a single wallet and cannot select among stored wallets.
	if len(wallets) > 1 {
		err := errors.Join(errors.New("multiple wallets"), mgr.Stop())
		stopChain()

		return nil, nil, err
	}
	if len(wallets) > 0 {
		return mgr, wallets[0], nil
	}

	createParams := base.CreateWalletParams{
		Name:              DefaultWalletName,
		Mode:              base.ModeGenSeed,
		Birthday:          cfg.Birthday,
		PubPassphrase:     pubPass,
		PrivatePassphrase: privPass,
	}
	if len(cfg.HdSeed) > 0 {
		createParams.Mode = base.ModeImportSeed
		createParams.Seed = cfg.HdSeed
	}

	w, err := mgr.Create(createParams)
	if err != nil {
		_ = mgr.Stop()
		stopChain()

		return nil, nil, err
	}

	return mgr, w, nil
}

// BackEnd returns the underlying ChainService's name as a string.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) BackEnd() string {
	if b.chain != nil {
		return b.chain.BackEnd()
	}

	return ""
}

// InternalWallet returns the internal managed wallet interface.
func (b *BtcWallet) InternalWallet() ManagedWallet {
	return b.wallet
}

// ensureDefaultScopes ensures that each default on-chain key scope has its
// account-0 "default" account initialized on spendable wallets.
func ensureDefaultScopes(ctx context.Context, w base.AccountManager) error {
	acctZero := base.AccountNumber(defaultAccount)
	for _, scope := range LndDefaultKeyScopes {
		_, err := w.GetAccount(ctx, scope, lnwallet.DefaultAccountName)
		if err == nil {
			continue
		}
		if !keychain.IsAccountNotFoundErr(err) {
			return err
		}

		schema := waddrmgr.ScopeAddrMap[scope]
		_, err = w.NewAccount(ctx, base.NewAccountParams{
			Scope:         scope,
			AddrSchema:    &schema,
			Name:          lnwallet.DefaultAccountName,
			AccountNumber: &acctZero,
		})
		if err != nil && !errors.Is(err, base.ErrAccountAlreadyExists) {
			return err
		}
	}

	return nil
}

// ensureLightningAccounts creates any missing purpose-1017 accounts 0..255 on a
// spendable wallet so ListAccounts exports all Lightning key-family XPubs.
func ensureLightningAccounts(ctx context.Context, w base.AccountManager,
	chainKeyScope waddrmgr.KeyScope) error {

	existing, err := w.ListAccountsByScope(ctx, chainKeyScope)
	if err != nil {
		return err
	}

	haveAcct := make(map[uint32]bool, len(existing))
	for i := range existing {
		if existing[i].AccountNumber != nil {
			haveAcct[uint32(*existing[i].AccountNumber)] = true
		}
	}

	for acct := uint32(0); acct <= maxLightningKeyFamilyAccount; acct++ {
		if haveAcct[acct] {
			continue
		}

		err := keychain.EnsureLightningAccount(
			ctx, w, chainKeyScope, acct,
		)
		if err != nil {
			return err
		}
	}

	return nil
}

// ensureChainAccount creates a missing purpose-1017 account on demand under
// accountMtx when a spendable wallet encounters an uninitialized custom family.
func (b *BtcWallet) ensureChainAccount(ctx context.Context,
	account uint32) error {

	b.accountMtx.Lock()
	defer b.accountMtx.Unlock()

	return keychain.EnsureLightningAccount(
		ctx, b.wallet, b.chainKeyScope, account,
	)
}

// ensureAllLightningAccounts lazily initializes any missing purpose-1017
// accounts 0..255 once on spendable wallets when listing accounts across the
// Lightning key scope.
func (b *BtcWallet) ensureAllLightningAccounts(ctx context.Context) error {
	if b.wallet.IsWatchOnly() || b.lightningAcctsInit.Load() {
		return nil
	}

	b.accountMtx.Lock()
	defer b.accountMtx.Unlock()

	if b.lightningAcctsInit.Load() {
		return nil
	}

	err := ensureLightningAccounts(ctx, b.wallet, b.chainKeyScope)
	if err != nil {
		return err
	}

	b.lightningAcctsInit.Store(true)

	return nil
}

// Start unlocks spendable wallets and ensures default on-chain key scopes are
// initialized while deferring full purpose-1017 key-family creation to
// on-demand lookups or account listings.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) Start() error {
	ctx := context.Background()

	if !b.wallet.IsWatchOnly() {
		err := b.wallet.Unlock(ctx, base.UnlockRequest{
			Passphrase: b.cfg.PrivatePass,
			Timeout:    -1,
		})
		if err != nil && !errors.Is(err, base.ErrVaultUnlocked) {
			return err
		}

		if b.cfg.WatchOnly && !b.cfg.MigrateWatchOnly {
			log.Warnf("Wallet is expected to be in watch-only " +
				"mode but hasn't been migrated to watch-only " +
				"yet, it still contains private keys; " +
				"consider turning on the watch-only wallet " +
				"migration in remote signing mode")
		}

		if err := ensureDefaultScopes(ctx, b.wallet); err != nil {
			return err
		}
	}

	return nil
}

// Stop signals the wallet manager for shutdown and stops any chain source owned
// directly by BtcWallet.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) Stop() error {
	if b.manager != nil {
		err := b.manager.Stop()
		if err != nil && !errors.Is(err, base.ErrManagerStopped) {
			return err
		}
	}

	if b.cfg.Wallet == nil {
		b.chain.Stop()
		b.chain.WaitForShutdown()
	}

	return nil
}

// ReadySignal currently signals that the wallet is ready instantly.
func (b *BtcWallet) ReadySignal(_ context.Context) chan error {
	readyChan := make(chan error, 1)
	readyChan <- nil

	return readyChan
}

// ConfirmedBalance returns the sum of all the wallet's unspent outputs that
// have at least confs confirmations. If confs is set to zero, then all unspent
// outputs, including those currently in the mempool will be included in the
// final sum. The account parameter serves as a filter to retrieve the balance
// for a specific account. When empty, the confirmed balance of all wallet
// accounts is returned.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ConfirmedBalance(confs int32,
	accountFilter string) (btcutil.Amount, error) {

	var balance btcutil.Amount

	witnessOutputs, err := b.ListUnspentWitness(
		confs, math.MaxInt32, accountFilter,
	)
	if err != nil {
		return 0, err
	}

	for _, witnessOutput := range witnessOutputs {
		balance += witnessOutput.Value
	}

	return balance, nil
}

// keyScopeForAccountAddr selects the wallet account and key scope for
// the requested account name and address type.
func (b *BtcWallet) keyScopeForAccountAddr(ctx context.Context,
	accountName string, addrType lnwallet.AddressType) (
	base.AccountSelector, error) {

	// The reserved import bucket has no derivation root.
	if accountName == waddrmgr.ImportedAddrAccountName {
		return base.AccountSelector{}, base.ErrImportedAccountNoAddrGen
	}

	var addrKeyScope waddrmgr.KeyScope
	switch addrType {
	case lnwallet.WitnessPubKey:
		addrKeyScope = waddrmgr.KeyScopeBIP0084
	case lnwallet.NestedWitnessPubKey:
		addrKeyScope = waddrmgr.KeyScopeBIP0049Plus
	case lnwallet.TaprootPubkey:
		addrKeyScope = waddrmgr.KeyScopeBIP0086
	default:
		return base.AccountSelector{},
			fmt.Errorf("unknown address type")
	}

	if accountName == lnwallet.DefaultAccountName {
		return base.NewAccountSelectorByName(
			addrKeyScope, lnwallet.DefaultAccountName,
		), nil
	}

	_, err := b.wallet.GetAccount(ctx, addrKeyScope, accountName)
	if err != nil {
		if keychain.IsAccountNotFoundErr(err) {
			account, lookupErr := b.lookupCustomAccountInfo(
				ctx, accountName,
			)
			if lookupErr == nil {
				return base.AccountSelector{}, fmt.Errorf(
					"account %v exists under key "+
						"scope %v, not %v; "+
						"request the address "+
						"type belonging to "+
						"that scope instead",
					accountName, account.KeyScope,
					addrKeyScope,
				)
			}
		}

		return base.AccountSelector{}, err
	}

	return base.NewAccountSelectorByName(
		addrKeyScope, accountName,
	), nil
}

// isKVDBBackend reports whether the managed wallet uses the legacy KVDB
// backend, whose behavior differs from native SQL on address allocation and
// imported account metadata.
func (b *BtcWallet) isKVDBBackend() bool {
	return b.backend == base.DBBackendKVDB
}

// NewAddress returns the next external or internal address for the wallet
// dictated by the value of the `change` parameter. If change is true, then an
// internal address will be returned, otherwise an external address should be
// returned. The account parameter must be non-empty as it determines which
// account the address should be generated from.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) NewAddress(t lnwallet.AddressType, change bool,
	accountName string) (address.Address, error) {

	ctx := context.Background()
	selector, err := b.keyScopeForAccountAddr(ctx, accountName, t)
	if err != nil {
		return nil, err
	}

	addrs, err := b.wallet.NewBulkAddresses(ctx, selector, change, 1)
	if err != nil {
		return nil, err
	}

	return addrs[0].Addr, nil
}

// LastUnusedAddress returns the oldest unused external address known by the
// wallet, allocating a fresh one when every external address has already been
// credited.
func (b *BtcWallet) LastUnusedAddress(addrType lnwallet.AddressType,
	accountName string) (address.Address, error) {

	ctx := context.Background()
	selector, err := b.keyScopeForAccountAddr(
		ctx, accountName, addrType,
	)
	if err != nil {
		return nil, err
	}

	info, err := b.wallet.NewAddress(ctx, selector, false)
	if err != nil {
		return nil, err
	}

	return info.Addr, nil
}

// isKVDBInternalScope excludes protocol key scopes from lnd's
// legacy wallet ownership and spend eligibility.
func (b *BtcWallet) isKVDBInternalScope(info *base.AddressInfo) bool {
	// A full root origin and a named XPub child both identify their scope.
	// Raw imported keys have neither and remain eligible here.
	if info.Derivation != nil {
		return !waddrmgr.IsDefaultScope(info.Derivation.KeyScope)
	}

	return info.ChildPath != nil &&
		!waddrmgr.IsDefaultScope(info.ChildPath.KeyScope)
}

// IsOurAddress checks if the passed address belongs to this wallet.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) IsOurAddress(a address.Address) bool {
	ctx := context.Background()
	info, err := b.wallet.GetAddressInfo(ctx, base.GetAddressInfoQuery{
		Addr:        a,
		SkipBalance: true,
	})
	if err != nil {
		return false
	}

	return !b.isKVDBBackend() || !b.isKVDBInternalScope(&info)
}

// AddressInfo returns the information about an address, if it's known to this
// wallet.
//
// NOTE: This is a part of the WalletController interface.
func (b *BtcWallet) AddressInfo(a address.Address) (*base.AddressInfo, error) {
	ctx := context.Background()
	info, err := b.wallet.GetAddressInfo(ctx, base.GetAddressInfoQuery{
		Addr:        a,
		SkipBalance: true,
	})
	if err != nil {
		return nil, err
	}
	if err := b.enrichAddressDerivation(ctx, &info, nil); err != nil {
		return nil, err
	}

	return &info, nil
}

// enrichAddressDerivation completes the origin of a named XPub child when
// the account's extended public key and root fingerprint identify it. Address
// listings already have the account, while single lookups fetch the owner.
func (b *BtcWallet) enrichAddressDerivation(ctx context.Context,
	info *base.AddressInfo, acct *base.AccountInfo) error {

	child := info.ChildPath
	if child == nil {
		return nil
	}

	if acct == nil {
		var err error
		acct, err = b.wallet.GetAccount(
			ctx, child.KeyScope, child.AccountName,
		)
		if err != nil {
			return err
		}
	}

	if acct.MasterKeyFingerprint == nil {
		return nil
	}

	index, ok, err := ResolveAccountIndex(acct)
	if err != nil || !ok {
		return err
	}

	info.Derivation = &base.AddressDerivation{
		KeyScope:             child.KeyScope,
		Account:              index,
		Branch:               child.Branch,
		Index:                child.Index,
		MasterKeyFingerprint: uint32(*acct.MasterKeyFingerprint),
	}

	return nil
}

// importedAddrTypesForScope maps a default BIP key scope to the raw imported
// address types belonging to that scope across KVDB and SQL stores.
func importedAddrTypesForScope(
	scope waddrmgr.KeyScope) []waddrmgr.AddressType {

	schema, ok := waddrmgr.ScopeAddrMap[scope]
	if !ok {
		return nil
	}

	if scope == waddrmgr.KeyScopeBIP0086 {
		return []waddrmgr.AddressType{
			schema.ExternalAddrType, waddrmgr.TaprootScript,
		}
	}

	return []waddrmgr.AddressType{schema.ExternalAddrType}
}

// syntheticSQLImportedAccounts synthesizes AccountInfo entries for the reserved
// "imported" alias on SQL backends, where raw imported keys and tapscripts are
// stored as standalone address rows rather than account rows.
func (b *BtcWallet) syntheticSQLImportedAccounts(ctx context.Context,
	scopeFilter *waddrmgr.KeyScope) ([]*base.AccountInfo, error) {

	var scopes []waddrmgr.KeyScope
	if scopeFilter != nil {
		scopes = []waddrmgr.KeyScope{*scopeFilter}
	} else {
		scopes = LndDefaultKeyScopes
	}

	importedName := waddrmgr.ImportedAddrAccountName

	var out []*base.AccountInfo
	for _, scope := range scopes {
		addrTypes := importedAddrTypesForScope(scope)
		if len(addrTypes) == 0 {
			continue
		}

		var importedCount uint32
		for _, addrType := range addrTypes {
			at := addrType
			listed, err := b.wallet.ListAddresses(
				ctx, base.AddressQuery{
					AccountName: importedName,
					AddrType:    &at,
				},
			)
			if err != nil {
				return nil, err
			}
			importedCount += uint32(len(listed))
		}
		if importedCount == 0 {
			continue
		}

		out = append(out, &base.AccountInfo{
			AccountName:      importedName,
			IsImported:       true,
			IsWatchOnly:      true,
			ImportedKeyCount: importedCount,
			KeyScope:         scope,
			AddrSchema:       waddrmgr.ScopeAddrMap[scope],
		})
	}

	return out, nil
}

// kvdbImportedAccounts queries each default key scope's "imported" account
// deterministically on KVDB wallets so per-scope ImportedKeyCount values are
// never dropped by map-ordered ListAccountsByName short-circuiting.
func (b *BtcWallet) kvdbImportedAccounts(
	ctx context.Context) ([]*base.AccountInfo, error) {

	var out []*base.AccountInfo
	for _, scope := range LndDefaultKeyScopes {
		acct, err := b.wallet.GetAccount(
			ctx, scope, waddrmgr.ImportedAddrAccountName,
		)
		if keychain.IsAccountNotFoundErr(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, acct)
	}

	return out, nil
}

// allImportedAccounts returns imported accounts across default key scopes for
// either legacy KVDB stores or native SQL synthetic "imported" aliases.
func (b *BtcWallet) allImportedAccounts(
	ctx context.Context) ([]*base.AccountInfo, error) {

	if b.isKVDBBackend() {
		return b.kvdbImportedAccounts(ctx)
	}

	return b.syntheticSQLImportedAccounts(ctx, nil)
}

// listAccountByNameAndScope fetches a single named account in keyScope.
func (b *BtcWallet) listAccountByNameAndScope(ctx context.Context, name string,
	keyScope waddrmgr.KeyScope) ([]*base.AccountInfo, error) {

	if name == waddrmgr.ImportedAddrAccountName && !b.isKVDBBackend() {
		return b.syntheticSQLImportedAccounts(ctx, &keyScope)
	}

	account, err := b.wallet.GetAccount(ctx, keyScope, name)
	if err != nil {
		return nil, err
	}

	return []*base.AccountInfo{account}, nil
}

// listAccountsByScope returns all accounts in keyScope.
func (b *BtcWallet) listAccountsByScope(ctx context.Context,
	keyScope waddrmgr.KeyScope) ([]*base.AccountInfo, error) {

	accounts, err := b.wallet.ListAccountsByScope(ctx, keyScope)
	if err != nil {
		return nil, err
	}

	res := make([]*base.AccountInfo, 0, len(accounts)+1)
	for i := range accounts {
		acctCopy := accounts[i]
		res = append(res, &acctCopy)
	}

	if b.isKVDBBackend() {
		importedAcct, err := b.wallet.GetAccount(
			ctx, keyScope, waddrmgr.ImportedAddrAccountName,
		)
		if err != nil && !keychain.IsAccountNotFoundErr(err) {
			return nil, err
		}
		if importedAcct != nil {
			res = append(res, importedAcct)
		}

		return res, nil
	}

	synthImported, err := b.syntheticSQLImportedAccounts(ctx, &keyScope)
	if err != nil {
		return nil, err
	}

	return append(res, synthImported...), nil
}

// ListAccounts retrieves all accounts belonging to the wallet by default. A
// name and key scope filter can be provided to filter through all of the wallet
// accounts and return only those matching.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ListAccounts(name string,
	keyScope *waddrmgr.KeyScope) ([]*base.AccountInfo, error) {

	ctx := context.Background()

	// Listing the Lightning scope must expose every key family.
	listAll := name == "" && keyScope == nil
	if listAll || (keyScope != nil && *keyScope == b.chainKeyScope) {
		if err := b.ensureAllLightningAccounts(ctx); err != nil {
			return nil, err
		}
	}

	switch {
	case name != "" && keyScope != nil:
		return b.listAccountByNameAndScope(ctx, name, *keyScope)

	case name != "" && keyScope == nil:
		return b.listAccountsByName(ctx, name)

	case name == "" && keyScope != nil:
		return b.listAccountsByScope(ctx, *keyScope)

	default:
		return b.listAllAccounts(ctx)
	}
}

// listAccountsByName retrieves accounts matching name across all applicable key
// scopes when no explicit keyScope filter is supplied.
func (b *BtcWallet) listAccountsByName(ctx context.Context,
	name string) ([]*base.AccountInfo, error) {

	if name == waddrmgr.ImportedAddrAccountName {
		return b.allImportedAccounts(ctx)
	}

	accounts, err := b.wallet.ListAccountsByName(ctx, name)
	if err != nil {
		return nil, err
	}

	allowedScopes := waddrmgr.DefaultKeyScopes
	if name == lnwallet.DefaultAccountName {
		allowedScopes = LndDefaultKeyScopes
	}

	res := make([]*base.AccountInfo, 0, len(allowedScopes))
	for _, scope := range allowedScopes {
		for i := range accounts {
			if accounts[i].KeyScope == scope {
				acctCopy := accounts[i]
				res = append(res, &acctCopy)
			}
		}
	}
	if len(res) == 0 {
		return nil, newAccountNotFoundError(name)
	}

	return res, nil
}

// listAllAccounts returns the default, imported, and
// purpose-1017 accounts across the wallet.
func (b *BtcWallet) listAllAccounts(
	ctx context.Context) ([]*base.AccountInfo, error) {

	allAccounts, err := b.wallet.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}

	var res []*base.AccountInfo
	for i := range allAccounts {
		if slices.Contains(LndDefaultKeyScopes, allAccounts[i].KeyScope) {
			res = append(res, &allAccounts[i])
		}
	}

	importedAccts, err := b.allImportedAccounts(ctx)
	if err != nil {
		return nil, err
	}
	res = append(res, importedAccts...)

	for i := range allAccounts {
		if allAccounts[i].KeyScope == b.chainKeyScope {
			res = append(res, &allAccounts[i])
		}
	}

	return res, nil
}

// ResolveAccountIndex resolves the non-hardened BIP-0032 account index for an
// account, falling back to the hardened depth-3 child index of its extended
// public key when no explicit AccountNumber is stored.
func ResolveAccountIndex(acct *base.AccountInfo) (uint32, bool, error) {
	if acct == nil {
		return 0, false, nil
	}
	if acct.AccountNumber != nil {
		return uint32(*acct.AccountNumber), true, nil
	}
	if len(acct.PublicKey) == 0 {
		return 0, false, nil
	}

	xpub, err := hdkeychain.NewKeyFromString(string(acct.PublicKey))
	if err != nil {
		return 0, false, fmt.Errorf("unable to parse account "+
			"public key: %w", err)
	}
	if xpub.Depth() != 3 ||
		xpub.ChildIndex() < hdkeychain.HardenedKeyStart {

		return 0, false, nil
	}

	return xpub.ChildIndex() - hdkeychain.HardenedKeyStart, true, nil
}

// newAccountNotFoundError returns an error matching both
// base.ErrAccountNotFound and legacy waddrmgr.ErrAccountNotFound.
func newAccountNotFoundError(name string) error {
	str := fmt.Sprintf("account name '%s' not found", name)

	return fmt.Errorf("%w: %w", base.ErrAccountNotFound,
		waddrmgr.ManagerError{
			ErrorCode:   waddrmgr.ErrAccountNotFound,
			Description: str,
		})
}

// RequiredReserve returns the minimum amount of satoshis that should be
// kept in the wallet in order to fee bump anchor channels if necessary.
func (b *BtcWallet) RequiredReserve(
	numAnchorChans uint32) btcutil.Amount {

	anchorChanReservedValue := lnwallet.AnchorChanReservedValue
	reserved := btcutil.Amount(numAnchorChans) * anchorChanReservedValue
	if reserved > lnwallet.MaxAnchorChanReservedValue {
		reserved = lnwallet.MaxAnchorChanReservedValue
	}

	return reserved
}

// toWalletAddressProperties converts btcwallet AddressInfo entries into
// lnwallet AddressProperty entries, formatting custom purpose-1017 keys as
// hex-encoded compressed public keys with zero on-chain balance.
func toWalletAddressProperties(listed []base.AddressInfo,
	isLndCustom bool) []lnwallet.AddressProperty {

	props := make([]lnwallet.AddressProperty, len(listed))
	for idx := range listed {
		info := listed[idx]
		addressString := info.Addr.String()
		balance := info.Balance
		if isLndCustom && info.PubKey != nil {
			addressString = hex.EncodeToString(
				info.PubKey.SerializeCompressed(),
			)
			balance = 0
		}

		_, _, derivationPath, _ := Bip32DerivationFromAddress(&info)
		props[idx] = lnwallet.AddressProperty{
			Address:        addressString,
			Internal:       info.Internal,
			Balance:        balance,
			PublicKey:      info.PubKey,
			DerivationPath: derivationPath,
		}
	}

	return props
}

// ListAddresses retrieves all the addresses along with their balance. An
// account name filter can be provided to filter through all of the
// wallet accounts and return the addresses of only those matching.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ListAddresses(name string,
	showCustomAccounts bool) (lnwallet.AccountAddressMap, error) {

	ctx := context.Background()

	accounts, err := b.ListAccounts(name, nil)
	if err != nil {
		return nil, err
	}

	addresses := make(lnwallet.AccountAddressMap)
	for _, accntDetails := range accounts {
		accntScope := accntDetails.KeyScope
		isLndCustom := accntScope.Purpose == keychain.BIP0043Purpose
		if isLndCustom && !showCustomAccounts {
			continue
		}

		// Imported raw keys on SQL can span multiple address types
		// under the synthetic "imported" account name.
		isImported := accntDetails.AccountName ==
			waddrmgr.ImportedAddrAccountName
		if isImported {
			props, err := b.listImportedAccountAddresses(
				ctx, accntScope, accntDetails.AccountName,
			)
			if err != nil {
				return nil, err
			}
			if len(props) > 0 {
				addresses[accntDetails] = props
			}

			continue
		}

		listedAddrs, err := b.wallet.ListAddresses(
			ctx, base.AddressQuery{
				IncludeDetails: true,
				Scope:          &accntScope,
				AccountName:    accntDetails.AccountName,
			},
		)
		if err != nil {
			return nil, err
		}
		if len(listedAddrs) == 0 {
			continue
		}

		// Only numberless children need an origin. The listed account
		// identifies their XPub without another wallet query.
		for i := range listedAddrs {
			err := b.enrichAddressDerivation(
				ctx, &listedAddrs[i], accntDetails,
			)
			if err != nil {
				return nil, err
			}
		}

		if isLndCustom {
			sortCustomListedAddrs(listedAddrs)
		}

		addresses[accntDetails] = toWalletAddressProperties(
			listedAddrs, isLndCustom,
		)
	}

	return addresses, nil
}

// sortCustomListedAddrs orders listed purpose-1017 entries with external
// addresses before internal addresses and ascending derivation index per
// branch so RPC callers retain deterministic key-family ordering.
func sortCustomListedAddrs(listed []base.AddressInfo) {
	slices.SortStableFunc(listed, func(a, b base.AddressInfo) int {
		if a.Internal != b.Internal {
			if !a.Internal {
				return -1
			}

			return 1
		}

		if a.Derivation != nil && b.Derivation != nil {
			return cmp.Compare(
				a.Derivation.Index, b.Derivation.Index,
			)
		}

		return 0
	})
}

// listImportedAccountAddresses lists addresses under the "imported" account for
// accntScope across all supported raw imported address types (including both
// TaprootPubKey and TaprootScript under BIP-0086).
func (b *BtcWallet) listImportedAccountAddresses(ctx context.Context,
	accntScope waddrmgr.KeyScope,
	accountName string) ([]lnwallet.AddressProperty, error) {

	var allProps []base.AddressInfo
	for _, addrType := range importedAddrTypesForScope(accntScope) {
		at := addrType
		listed, err := b.wallet.ListAddresses(ctx, base.AddressQuery{
			IncludeDetails: true,
			AccountName:    accountName,
			AddrType:       &at,
		})
		if err != nil {
			return nil, err
		}
		allProps = append(allProps, listed...)
	}
	if len(allProps) == 0 {
		return nil, nil
	}

	return toWalletAddressProperties(allProps, false), nil
}

// CreateAccount creates a new account within the given key scope, deriving the
// account's keys from the wallet's master key.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) CreateAccount(keyScope waddrmgr.KeyScope,
	name string) (*base.AccountInfo, error) {

	if name == "" {
		return nil, errors.New("account name is required")
	}

	if name == lnwallet.DefaultAccountName ||
		name == waddrmgr.ImportedAddrAccountName {

		return nil, fmt.Errorf("account name %v is reserved by the "+
			"wallet", name)
	}

	b.accountMtx.Lock()
	defer b.accountMtx.Unlock()

	_, err := b.ListAccounts(name, nil)
	switch {
	case err == nil:
		return nil, fmt.Errorf("account %v already exists", name)

	case keychain.IsAccountNotFoundErr(err):

	default:
		return nil, err
	}

	acctInfo, err := b.wallet.NewAccount(
		context.Background(), base.NewAccountParams{
			Scope: keyScope,
			Name:  name,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("unable to create account %v: %w",
			name, err)
	}

	return acctInfo, nil
}

// deriveDryRunBranchAddrs derives the first count addresses along branch for an
// account extended public key using addrType and netParams without mutating
// wallet state.
func deriveDryRunBranchAddrs(accountPubKey *hdkeychain.ExtendedKey,
	branch uint32, count uint32, addrType waddrmgr.AddressType,
	netParams *chaincfg.Params) ([]address.Address, error) {

	switch addrType {
	case waddrmgr.WitnessPubKey, waddrmgr.NestedWitnessPubKey,
		waddrmgr.TaprootPubKey:

	default:
		return nil, fmt.Errorf("unsupported dry-run address type %v",
			addrType)
	}

	branchKey, err := accountPubKey.Derive(branch)
	if err != nil {
		return nil, err
	}

	addrs := make([]address.Address, 0, count)
	for i := range count {
		childKey, err := branchKey.Derive(i)
		if err != nil {
			if errors.Is(err, hdkeychain.ErrInvalidChild) {
				continue
			}

			return nil, err
		}
		pubKey, err := childKey.ECPubKey()
		if err != nil {
			return nil, err
		}

		addr, err := addrType.AddrFromPubKeyBytes(
			pubKey.SerializeCompressed(), netParams,
		)
		if err != nil {
			return nil, err
		}

		addrs = append(addrs, addr)
	}

	return addrs, nil
}

// ImportAccount imports an account backed by an account extended public key.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ImportAccount(name string,
	accountPubKey *hdkeychain.ExtendedKey, masterKeyFingerprint uint32,
	addrType *waddrmgr.AddressType, dryRun bool) (*base.AccountInfo,
	[]address.Address, []address.Address, error) {

	if addrType == nil {
		return nil, nil, nil, errors.New(
			"address type must be specified",
		)
	}

	b.accountMtx.Lock()
	defer b.accountMtx.Unlock()

	if name != lnwallet.DefaultAccountName &&
		name != waddrmgr.ImportedAddrAccountName {

		_, err := b.ListAccounts(name, nil)
		if err == nil {
			return nil, nil, nil,
				fmt.Errorf("account '%s' already exists", name)
		}
		if !keychain.IsAccountNotFoundErr(err) {
			return nil, nil, nil, err
		}
	}

	ctx := context.Background()
	fp := base.MasterFingerprint(masterKeyFingerprint)
	importParams := base.ImportAccountParams{
		XPub:                 accountPubKey,
		MasterKeyFingerprint: &fp,
		Name:                 name,
		AddrType:             *addrType,
	}

	// Preview the import through Wallet.ImportAccount so btcwallet's
	// canonical key validation, key-version mapping, and address-type
	// mapping run once, then attempt a scoped import first so free BIP-0032
	// account slots persist their account number and derivation origin.
	// Because preview already validated the account name and xpub
	// identity, ErrAccountAlreadyExists on the scoped attempt indicates an
	// occupied numeric slot (including legacy KVDB numberless imports), in
	// which case we fall back to an unscoped import.
	preview, err := b.wallet.ImportAccount(ctx, importParams, true)
	if err != nil {
		return nil, nil, nil, err
	}

	scopedParams := importParams
	scope := preview.KeyScope
	schema := preview.AddrSchema
	scopedParams.Scope = &scope
	scopedParams.AddrSchema = &schema

	accountInfo, err := b.wallet.ImportAccount(ctx, scopedParams, dryRun)
	if errors.Is(err, base.ErrAccountAlreadyExists) {
		if dryRun {
			accountInfo = preview
			err = nil
		} else {
			accountInfo, err = b.wallet.ImportAccount(
				ctx, importParams, false,
			)
		}
	}
	if err != nil {
		return nil, nil, nil, err
	}

	if !dryRun {
		return accountInfo, nil, nil, nil
	}

	externalAddrs, err := deriveDryRunBranchAddrs(
		accountPubKey, 0, dryRunImportAccountNumAddrs,
		accountInfo.AddrSchema.ExternalAddrType, b.netParams,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	internalAddrs, err := deriveDryRunBranchAddrs(
		accountPubKey, 1, dryRunImportAccountNumAddrs,
		accountInfo.AddrSchema.InternalAddrType, b.netParams,
	)
	if err != nil {
		return nil, nil, nil, err
	}

	return accountInfo, externalAddrs, internalAddrs, nil
}

// ImportPublicKey imports a single derived public key into the wallet.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ImportPublicKey(pubKey *btcec.PublicKey,
	addrType waddrmgr.AddressType) error {

	return b.wallet.ImportPublicKey(context.Background(), pubKey, addrType)
}

// ImportTaprootScript imports a user-provided taproot script into the address
// manager. The imported script will act as a pay-to-taproot address.
func (b *BtcWallet) ImportTaprootScript(_ waddrmgr.KeyScope,
	tapscript *waddrmgr.Tapscript) (*base.AddressInfo, error) {

	if tapscript == nil {
		return nil, errors.New("tapscript cannot be nil")
	}

	info, err := b.wallet.ImportTaprootScript(
		context.Background(), *tapscript,
	)
	if err != nil {
		return nil, err
	}

	return &info, nil
}

// insufficientFundsError implements txauthor.InputSourceError when a wallet
// account has no eligible UTXOs available for coin selection.
type insufficientFundsError struct{}

// Compile-time check that insufficientFundsError implements
// txauthor.InputSourceError.
var _ txauthor.InputSourceError = insufficientFundsError{}

// InputSourceError marks insufficientFundsError as a txauthor.InputSourceError.
func (insufficientFundsError) InputSourceError() {}

// Error returns the canonical insufficient-funds message.
func (insufficientFundsError) Error() string {
	return "insufficient funds available to construct transaction"
}

// isImmatureCoinbase reports whether utxo was created by a coinbase tx that has
// not yet reached CoinbaseMaturity confirmations.
func (b *BtcWallet) isImmatureCoinbase(utxo *base.Utxo) bool {
	return utxo.IsCoinbase &&
		utxo.Confirmations < int32(b.netParams.CoinbaseMaturity)
}

// isInternalScopeKVDBAddr reports whether addr belongs to a non-default
// internal key scope (such as purpose 1017) on a legacy KVDB backend. Native
// SQL backends exclude NoChainSync accounts at the store layer, whereas
// waddrmgr-backed KVDB stores index derived internal-scope keys as P2WPKH
// addresses and can record credits when a relevant tx also touches a default
// wallet scope.
func (b *BtcWallet) isInternalScopeKVDBAddr(ctx context.Context,
	addr address.Address) bool {

	if !b.isKVDBBackend() {
		return false
	}
	if _, ok := addr.(*address.AddressWitnessPubKeyHash); !ok {
		return false
	}

	info, err := b.wallet.GetAddressInfo(ctx, base.GetAddressInfoQuery{
		Addr:        addr,
		SkipBalance: true,
	})
	if err != nil {
		return false
	}

	return b.isKVDBInternalScope(&info)
}

// isInternalScopeKVDBUTXO reports whether utxo is a legacy KVDB credit
// recorded for a non-default internal key scope.
func (b *BtcWallet) isInternalScopeKVDBUTXO(ctx context.Context,
	utxo *base.Utxo) bool {

	if utxo.AddressType != waddrmgr.WitnessPubKey {
		return false
	}

	return b.isInternalScopeKVDBAddr(ctx, utxo.Address)
}

// isEligibleAutoCoin reports whether utxo satisfies the wallet-wide eligibility
// rules shared by automatic coin selection in SendOutputs, CreateSimpleTx,
// FundPsbt, and ListUnspentWitness.
func (b *BtcWallet) isEligibleAutoCoin(ctx context.Context,
	utxo *base.Utxo) bool {

	return !utxo.Locked && !utxo.HasConflictingTx &&
		!b.isImmatureCoinbase(utxo) &&
		!b.isInternalScopeKVDBUTXO(ctx, utxo) &&
		witnessAddressType(utxo.PkScript) != lnwallet.UnknownAddressType
}

// validateManualSimpleTxUtxo verifies that an explicitly selected outpoint
// belongs to the default wallet account, is unlocked, has no conflicting
// spend, satisfies minConfs, and is not an immature coinbase output.
func (b *BtcWallet) validateManualSimpleTxUtxo(ctx context.Context,
	op wire.OutPoint, minConfs int32) error {

	utxo, err := b.wallet.GetUtxo(ctx, op)
	if err != nil {
		return err
	}
	if utxo.Locked {
		return base.ErrUtxoLocked
	}
	if utxo.Account != lnwallet.DefaultAccountName ||
		utxo.Confirmations < minConfs || utxo.HasConflictingTx ||
		b.isImmatureCoinbase(utxo) ||
		b.isInternalScopeKVDBUTXO(ctx, utxo) {

		return base.ErrUtxoNotEligible
	}

	return nil
}

// buildTxIntent constructs a wallet.TxIntent for SendOutputs and
// CreateSimpleTx calls.
func (b *BtcWallet) buildTxIntent(ctx context.Context,
	inputs fn.Set[wire.OutPoint], outputs []*wire.TxOut,
	feeRate chainfee.SatPerKWeight, minConfs int32, label string,
	strategy base.CoinSelectionStrategy,
	dryRun bool) (*base.TxIntent, error) {

	valOutputs := make([]wire.TxOut, len(outputs))
	for i, out := range outputs {
		valOutputs[i] = *out
	}

	feeSatPerKB := btcunit.NewSatPerKVByte(
		btcutil.Amount(feeRate.FeePerKVByte()),
	)
	changeSource := &base.ScopedAccount{
		KeyScope:    waddrmgr.KeyScopeBIP0086,
		AccountName: lnwallet.DefaultAccountName,
	}

	if len(inputs) > 0 {
		selected := inputs.ToSlice()
		for _, op := range selected {
			err := b.validateManualSimpleTxUtxo(
				ctx, op, minConfs,
			)
			if err != nil {
				return nil, err
			}
		}

		return &base.TxIntent{
			Outputs:      valOutputs,
			Inputs:       &base.InputsManual{UTXOs: selected},
			ChangeSource: changeSource,
			FeeRate:      feeSatPerKB,
			Label:        label,
			DryRun:       dryRun,
		}, nil
	}

	utxos, err := b.wallet.ListUnspent(ctx, base.UtxoQuery{
		Account:  lnwallet.DefaultAccountName,
		MinConfs: minConfs,
		MaxConfs: math.MaxInt32,
	})
	if err != nil {
		return nil, err
	}

	eligible := make([]wire.OutPoint, 0, len(utxos))
	for _, u := range utxos {
		if !b.isEligibleAutoCoin(ctx, u) {
			continue
		}
		eligible = append(eligible, u.OutPoint)
	}
	if len(eligible) == 0 {
		return nil, insufficientFundsError{}
	}

	return &base.TxIntent{
		Outputs: valOutputs,
		Inputs: &base.InputsPolicy{
			Strategy: strategy,
			MinConfs: uint32(minConfs),
			Source:   &base.CoinSourceUTXOs{UTXOs: eligible},
		},
		ChangeSource: changeSource,
		FeeRate:      feeSatPerKB,
		Label:        label,
		DryRun:       dryRun,
	}, nil
}

// signAuthoredTx populates witness and signature scripts on every input of an
// authored wallet tx using the wallet's spendable key vault.
func (b *BtcWallet) signAuthoredTx(ctx context.Context,
	authoredTx *txauthor.AuthoredTx) error {

	tx := authoredTx.Tx

	// Build a shared prevout map from authored prevout metadata before
	// signing any input because BIP-0341 Taproot sighash calculation
	// commits to the amounts and pkScripts of all tx inputs.
	prevOutputs := make(map[wire.OutPoint]*wire.TxOut, len(tx.TxIn))
	for i, txIn := range tx.TxIn {
		prevOutputs[txIn.PreviousOutPoint] = &wire.TxOut{
			Value:    int64(authoredTx.PrevInputValues[i]),
			PkScript: authoredTx.PrevScripts[i],
		}
	}

	sigHashes := txscript.NewTxSigHashes(
		tx, txscript.NewMultiPrevOutFetcher(prevOutputs),
	)
	for i, txIn := range tx.TxIn {
		unlockScript, err := b.wallet.ComputeUnlockingScript(
			ctx, &base.UnlockingScriptParams{
				Tx:         tx,
				InputIndex: i,
				Output:     prevOutputs[txIn.PreviousOutPoint],
				SigHashes:  sigHashes,
				HashType:   txscript.SigHashAll,
			},
		)
		if err != nil {
			return err
		}
		txIn.Witness = unlockScript.Witness
		txIn.SignatureScript = unlockScript.SigScript
	}

	return nil
}

// createTransaction builds and authors an unsigned wallet tx from the caller's
// outputs, fee rate, confirmation policy, and coin selection strategy.
func (b *BtcWallet) createTransaction(ctx context.Context,
	inputs fn.Set[wire.OutPoint], outputs []*wire.TxOut,
	feeRate chainfee.SatPerKWeight, minConfs int32, label string,
	strategy base.CoinSelectionStrategy,
	dryRun bool) (*txauthor.AuthoredTx, error) {

	// Validate the shared authoring inputs before wallet coin selection
	// so both transaction paths preserve the same public errors.
	if len(outputs) == 0 {
		return nil, lnwallet.ErrNoOutputs
	}
	if minConfs < 0 {
		return nil, lnwallet.ErrInvalidMinconf
	}
	for _, output := range outputs {
		err := txrules.CheckOutput(output, txrules.DefaultRelayFeePerKb)
		if err != nil {
			return nil, err
		}
	}

	intent, err := b.buildTxIntent(
		ctx, inputs, outputs, feeRate, minConfs, label, strategy,
		dryRun,
	)
	if err != nil {
		return nil, err
	}

	return b.wallet.CreateTransaction(ctx, intent)
}

// SendOutputs funds, signs, and broadcasts a Bitcoin transaction paying out to
// the specified outputs.
//
// NOTE: This method requires the global coin selection lock to be held.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) SendOutputs(inputs fn.Set[wire.OutPoint],
	outputs []*wire.TxOut, feeRate chainfee.SatPerKWeight,
	minConfs int32, label string,
	strategy base.CoinSelectionStrategy) (*wire.MsgTx, error) {

	ctx := context.Background()
	authoredTx, err := b.createTransaction(
		ctx, inputs, outputs, feeRate, minConfs, label, strategy, false,
	)
	if err != nil {
		return nil, err
	}

	// Watch-only wallets hold no private keys for local signing; return the
	// funded unsigned tx with ErrTxUnsigned so RPCKeyRing can sign each
	// input via the remote signer before broadcasting.
	if b.wallet.IsWatchOnly() {
		return authoredTx.Tx, base.ErrTxUnsigned
	}

	if err := b.signAuthoredTx(ctx, authoredTx); err != nil {
		return nil, err
	}

	// Compute txHash after signing because P2SH-NP2WPKH SignatureScript
	// updates mutate the legacy txid.
	txHash := authoredTx.Tx.TxHash()
	err = b.wallet.Broadcast(ctx, authoredTx.Tx, label)
	if err != nil {
		if errors.Is(err, base.ErrTxRetained) &&
			isDefinitiveBroadcastRejection(err) {

			b.deleteUnconfirmedTxBestEffort(ctx, txHash)
		}

		return nil, mapRpcclientError(err)
	}

	return authoredTx.Tx, nil
}

// CreateSimpleTx creates a Bitcoin transaction paying to the specified
// outputs. The transaction is not broadcasted to the network, but a new change
// address might be created in the wallet database unless dryRun is true.
//
// NOTE: This method requires the global coin selection lock to be held.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) CreateSimpleTx(inputs fn.Set[wire.OutPoint],
	outputs []*wire.TxOut, feeRate chainfee.SatPerKWeight, minConfs int32,
	strategy base.CoinSelectionStrategy, dryRun bool) (
	*txauthor.AuthoredTx, error) {

	ctx := context.Background()
	authoredTx, err := b.createTransaction(
		ctx, inputs, outputs, feeRate, minConfs, "", strategy, dryRun,
	)
	if err != nil {
		return nil, err
	}

	if dryRun || b.wallet.IsWatchOnly() {
		return authoredTx, nil
	}

	if err := b.signAuthoredTx(ctx, authoredTx); err != nil {
		return nil, err
	}

	return authoredTx, nil
}

// mapLeaseError translates public wallet lease sentinel errors onto the legacy
// wtxmgr sentinels expected by lnwallet and walletrpc callers.
func mapLeaseError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, base.ErrUnknownOutput):
		return fmt.Errorf("%w: %w", wtxmgr.ErrUnknownOutput, err)
	case errors.Is(err, base.ErrOutputAlreadyLocked):
		return fmt.Errorf("%w: %w", wtxmgr.ErrOutputAlreadyLocked, err)
	case errors.Is(err, base.ErrOutputUnlockNotAllowed):
		return fmt.Errorf(
			"%w: %w", wtxmgr.ErrOutputUnlockNotAllowed, err,
		)
	default:
		return err
	}
}

// LeaseOutput locks an output to the given ID, preventing it from being
// available for any future coin selection attempts.
//
// NOTE: This method requires the global coin selection lock to be held.
func (b *BtcWallet) LeaseOutput(id wtxmgr.LockID, op wire.OutPoint,
	duration time.Duration) (time.Time, error) {

	expiration, err := b.wallet.LeaseOutput(
		context.Background(), id, op, duration,
	)

	return expiration, mapLeaseError(err)
}

// LeaseOutputWithOptions locks an output and applies optional persisted lease
// behavior supported by btcwallet.
//
// NOTE: This method requires the global coin selection lock to be held.
func (b *BtcWallet) LeaseOutputWithOptions(id wtxmgr.LockID,
	op wire.OutPoint, duration time.Duration,
	opts lnwallet.LeaseOutputOptions) (time.Time, error) {

	if opts.ReleaseAfterSpendConfs > 0 {
		if opts.ReleaseAfterSpendConfs != NoExpiryLeaseConfs {
			return time.Time{}, fmt.Errorf(
				"%w: got %d, want %d",
				ErrUnsupportedLeaseSpendConfs,
				opts.ReleaseAfterSpendConfs, NoExpiryLeaseConfs,
			)
		}

		expiration, err := b.wallet.LeaseOutput(
			context.Background(), id, op, 0, base.WithNoExpiry(),
		)

		return expiration, mapLeaseError(err)
	}

	return b.LeaseOutput(id, op, duration)
}

// ListLeasedOutputs returns a list of all currently locked outputs.
func (b *BtcWallet) ListLeasedOutputs() ([]*base.ListLeasedOutputResult,
	error) {

	ctx := context.Background()
	leases, err := b.wallet.ListLeasedOutputs(ctx)
	if err != nil {
		return nil, err
	}

	results := make([]*base.ListLeasedOutputResult, 0, len(leases))
	for _, lease := range leases {
		// Enrich persisted leases from parent tx history rather than
		// current unspent credits so no-expiry reservations remain
		// visible while an unconfirmed spending tx is in the mempool.
		utxo, err := b.FetchOutpointInfo(&lease.OutPoint)
		if errors.Is(err, base.ErrNotMine) ||
			errors.Is(err, lnwallet.ErrNotMine) {

			continue
		}
		if err != nil {
			return nil, err
		}

		var releaseConfs uint32
		if lease.NoExpiry {
			releaseConfs = NoExpiryLeaseConfs
		}

		lockedOut := &wtxmgr.LockedOutput{
			LockID:                 lease.LockID,
			Outpoint:               lease.OutPoint,
			Expiration:             lease.Expiration,
			ReleaseAfterSpendConfs: releaseConfs,
		}
		results = append(results, &base.ListLeasedOutputResult{
			LockedOutput: lockedOut,
			PkScript:     utxo.PkScript,
			Value:        int64(utxo.Value),
		})
	}

	return results, nil
}

// ReleaseOutput unlocks an output, allowing it to be available for coin
// selection if it remains unspent.
//
// NOTE: This method requires the global coin selection lock to be held.
func (b *BtcWallet) ReleaseOutput(id wtxmgr.LockID, op wire.OutPoint) error {
	err := b.wallet.ReleaseOutput(context.Background(), id, op)
	return mapLeaseError(err)
}

// witnessAddressType maps a standard witness output script to its
// lnwallet.AddressType or UnknownAddressType.
func witnessAddressType(pkScript []byte) lnwallet.AddressType {
	switch {
	case txscript.IsPayToWitnessPubKeyHash(pkScript):
		return lnwallet.WitnessPubKey
	case txscript.IsPayToScriptHash(pkScript):
		return lnwallet.NestedWitnessPubKey
	case txscript.IsPayToTaproot(pkScript):
		return lnwallet.TaprootPubkey
	default:
		return lnwallet.UnknownAddressType
	}
}

// ListUnspentWitness returns all unspent witness outputs matching the
// confirmation bounds and optional account filter.
//
// NOTE: This method requires the global coin selection lock to be held.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ListUnspentWitness(minConfs, maxConfs int32,
	accountFilter string) ([]*lnwallet.Utxo, error) {

	ctx := context.Background()
	unspentOutputs, err := b.wallet.ListUnspent(ctx, base.UtxoQuery{
		Account:  accountFilter,
		MinConfs: minConfs,
		MaxConfs: maxConfs,
	})
	if err != nil {
		return nil, err
	}

	witnessOutputs := make([]*lnwallet.Utxo, 0, len(unspentOutputs))
	for _, output := range unspentOutputs {
		if !b.isEligibleAutoCoin(ctx, output) {
			continue
		}

		pkScript := output.PkScript
		witnessOutputs = append(witnessOutputs, &lnwallet.Utxo{
			AddressType:   witnessAddressType(pkScript),
			Value:         output.Amount,
			PkScript:      pkScript,
			OutPoint:      output.OutPoint,
			Confirmations: int64(output.Confirmations),
		})
	}

	return witnessOutputs, nil
}

// mapRpcclientError maps an error from the `btcwallet/chain` package to
// defined error in this package.
func mapRpcclientError(err error) error {
	switch {
	case errors.Is(err, chain.ErrMempoolConflict),
		errors.Is(err, chain.ErrMissingInputs),
		errors.Is(err, chain.ErrTxAlreadyKnown),
		errors.Is(err, chain.ErrTxAlreadyConfirmed):

		return lnwallet.ErrDoubleSpend

	case errors.Is(err, chain.ErrMempoolMinFeeNotMet),
		errors.Is(err, chain.ErrMinRelayFeeNotMet):

		return fmt.Errorf("%w: %v", lnwallet.ErrMempoolFee, err.Error())
	}

	return err
}

// isDefinitiveBroadcastRejection reports whether err represents a definitive
// mempool or relay rejection rather than a transient transport, disabled
// mempool, already-accepted, or readback failure where retained wallet tx
// history should be preserved.
func isDefinitiveBroadcastRejection(err error) bool {
	var rpcErr chain.RPCErr
	if !errors.As(err, &rpcErr) {
		return false
	}

	switch rpcErr {
	case chain.ErrNoMemPool,
		chain.ErrTxAlreadyInMempool,
		chain.ErrTxAlreadyKnown,
		chain.ErrTxAlreadyConfirmed:

		return false
	default:
		return true
	}
}

// deleteUnconfirmedTxBestEffort deletes an unconfirmed wallet tx and ignores
// not-found or already-confirmed states during rollback or conflict cleanup.
func (b *BtcWallet) deleteUnconfirmedTxBestEffort(ctx context.Context,
	txHash chainhash.Hash) {

	err := b.wallet.DeleteUnconfirmedTx(ctx, txHash)
	if err != nil && !errors.Is(err, base.ErrTxNotFound) &&
		!errors.Is(err, base.ErrTxNotUnconfirmed) {

		log.Errorf("Unable to delete unconfirmed tx %v: %v", txHash,
			err)
	}
}

// PublishTransaction performs cursory validation (dust checks, etc), then
// finally broadcasts the passed transaction to the Bitcoin network.
func (b *BtcWallet) PublishTransaction(tx *wire.MsgTx, label string) error {
	ctx := context.Background()
	txHash := tx.TxHash()

	existing, getErr := b.wallet.GetTx(ctx, txHash)
	wasPublishedUnmined := getErr == nil && existing.Block == nil &&
		existing.Status == base.TxStatusPublished

	err := b.wallet.Broadcast(ctx, tx, label)
	if err != nil {
		// Clean up newly retained records only on definitive relay
		// rejections so transient broadcast or readback errors retain
		// the newly recorded tx without deleting prior state.
		if !wasPublishedUnmined && errors.Is(err, base.ErrTxRetained) &&
			isDefinitiveBroadcastRejection(err) {

			b.deleteUnconfirmedTxBestEffort(ctx, txHash)
		}

		return mapRpcclientError(err)
	}

	return nil
}

// neutrinoBroadcastMsg is the PackageMsg returned by the neutrino best-effort
// path.
const neutrinoBroadcastMsg = "broadcast-unverified"

// SubmitPackage submits a package of related transactions (topologically
// sorted, parents first and child last) for atomic validation and acceptance.
func (b *BtcWallet) SubmitPackage(txns []*wire.MsgTx,
	maxFeeRate *chainfee.SatPerVByte) (*btcjson.SubmitPackageResult,
	error) {

	if b.chain.BackEnd() == "neutrino" {
		if maxFeeRate != nil {
			return nil, fmt.Errorf("max fee rate is not " +
				"supported for neutrino package broadcast")
		}

		for i, tx := range txns {
			if err := b.PublishTransaction(tx, ""); err != nil {
				return nil, fmt.Errorf("unable to "+
					"broadcast package tx %d (%v): %w",
					i, tx.TxHash(), err)
			}
		}

		results := make(
			map[string]btcjson.SubmitPackageTxResult, len(txns),
		)
		for _, tx := range txns {
			results[tx.WitnessHash().String()] =
				btcjson.SubmitPackageTxResult{TxID: tx.TxHash()}
		}

		return &btcjson.SubmitPackageResult{
			PackageMsg: neutrinoBroadcastMsg,
			TxResults:  results,
		}, nil
	}

	var maxFeeRateBTCPerKvB *float64
	if maxFeeRate != nil {
		btcPerKvB := satPerVByteToBTCPerKvB(*maxFeeRate)
		maxFeeRateBTCPerKvB = &btcPerKvB
	}

	return b.chain.SubmitPackage(txns, maxFeeRateBTCPerKvB)
}

// vBytesPerKvB is the number of virtual bytes in a kilo-virtual-byte, used to
// convert a sat/vByte fee rate into the per-kvB unit bitcoind expects.
const vBytesPerKvB = 1000

// satPerVByteToBTCPerKvB converts a sat/vByte fee rate into the BTC/kvB unit
// expected by bitcoind's submitpackage maxfeerate argument.
func satPerVByteToBTCPerKvB(rate chainfee.SatPerVByte) float64 {
	return float64(rate) * vBytesPerKvB / btcutil.SatoshiPerBitcoin
}

// LabelTransaction adds a label to a transaction. If the tx already
// has a label, this call will fail unless the overwrite parameter
// is set. Labels must not be empty, and they are limited to 500 chars.
//
// Note: it is part of the WalletController interface.
func (b *BtcWallet) LabelTransaction(hash chainhash.Hash, label string,
	overwrite bool) error {

	if len(label) == 0 {
		return wtxmgr.ErrEmptyLabel
	}

	ctx := context.Background()
	if !overwrite {
		detail, err := b.wallet.GetTx(ctx, hash)
		if err != nil {
			if errors.Is(err, base.ErrTxNotFound) {
				return base.ErrUnknownTransaction
			}

			return err
		}
		if detail.Label != "" {
			return base.ErrTxLabelExists
		}
	}

	err := b.wallet.LabelTx(ctx, hash, label)
	if errors.Is(err, base.ErrTxNotFound) {
		return base.ErrUnknownTransaction
	}

	return err
}

// walletTxDetailToLnwallet converts a managed wallet.TxDetail into an
// lnwallet.TransactionDetail.
func walletTxDetailToLnwallet(
	detail *base.TxDetail) *lnwallet.TransactionDetail {

	outputs := make([]lnwallet.OutputDetail, len(detail.Outputs))
	for i, o := range detail.Outputs {
		outputs[i] = lnwallet.OutputDetail{
			OutputType:   o.Type,
			Addresses:    o.Addresses,
			PkScript:     o.PkScript,
			OutputIndex:  o.Index,
			Value:        o.Amount,
			IsOurAddress: o.IsOurs,
		}
	}

	prevOuts := make([]lnwallet.PreviousOutPoint, len(detail.PrevOuts))
	for i, p := range detail.PrevOuts {
		prevOuts[i] = lnwallet.PreviousOutPoint{
			OutPoint:    p.OutPoint.String(),
			IsOurOutput: p.IsOurs,
		}
	}

	res := &lnwallet.TransactionDetail{
		Hash:              detail.Hash,
		Value:             detail.Value,
		NumConfirmations:  detail.Confirmations,
		TotalFees:         int64(detail.Fee),
		Timestamp:         detail.ReceivedTime.Unix(),
		OutputDetails:     outputs,
		RawTx:             detail.RawTx,
		Label:             detail.Label,
		PreviousOutpoints: prevOuts,
	}
	if detail.Block != nil {
		hashCopy := detail.Block.Hash
		res.BlockHash = &hashCopy
		res.BlockHeight = detail.Block.Height
		res.Timestamp = detail.Block.Timestamp
	}

	return res
}

// GetTransactionDetails returns details of a transaction given its
// transaction hash.
func (b *BtcWallet) GetTransactionDetails(
	txHash *chainhash.Hash) (*lnwallet.TransactionDetail, error) {

	detail, err := b.wallet.GetTx(context.Background(), *txHash)
	if err != nil {
		if errors.Is(err, base.ErrTxNotFound) {
			return nil, fmt.Errorf("%w: txid %v", base.ErrNoTx,
				txHash)
		}

		return nil, err
	}

	return walletTxDetailToLnwallet(detail), nil
}

// transactionDetailsPage applies the requested offset and limit to a set of
// transaction details. A zero limit means that all remaining transactions are
// returned.
func transactionDetailsPage(txDetails []*lnwallet.TransactionDetail,
	indexOffset, maxTransactions uint32) ([]*lnwallet.TransactionDetail,
	uint64, uint64) {

	total := uint64(len(txDetails))
	first := uint64(indexOffset)
	if first >= total {
		return []*lnwallet.TransactionDetail{}, 0, 0
	}

	end := total
	if maxTransactions != 0 {
		limit := uint64(maxTransactions)
		remaining := total - first
		if limit < remaining {
			end = first + limit
		}
	}

	page := txDetails[int(first):int(end)]

	return page, first, end - 1
}

// ListTransactionDetails returns a list of all transactions which are relevant
// to the wallet over [startHeight;endHeight].
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ListTransactionDetails(startHeight, endHeight int32,
	accountFilter string, indexOffset uint32,
	maxTransactions uint32) ([]*lnwallet.TransactionDetail, uint64, uint64,
	error) {

	ctx := context.Background()
	txns, err := b.wallet.ListTxns(ctx, base.TxQuery{
		StartHeight: startHeight,
		EndHeight:   endHeight,
		Account:     accountFilter,
	})
	if err != nil {
		return nil, 0, 0, err
	}

	txDetails := make([]*lnwallet.TransactionDetail, 0, len(txns))
	for _, tx := range txns {
		if tx.Status != base.TxStatusPublished {
			continue
		}
		txDetails = append(txDetails, walletTxDetailToLnwallet(tx))
	}

	page, firstIndex, lastIndex := transactionDetailsPage(
		txDetails, indexOffset, maxTransactions,
	)

	return page, firstIndex, lastIndex, nil
}

// txSubscriptionClient adapts Wallet.SubscribeTxns events to the two-channel
// lnwallet.TransactionSubscription interface.
type txSubscriptionClient struct {
	events       <-chan *base.TxEvent
	cancelStream func()

	confirmed   chan *lnwallet.TransactionDetail
	unconfirmed chan *lnwallet.TransactionDetail

	wg   sync.WaitGroup
	quit chan struct{}
	once sync.Once
}

// ConfirmedTransactions returns a channel which will be sent on as new
// relevant transactions are confirmed.
func (t *txSubscriptionClient) ConfirmedTransactions() chan *lnwallet.
	TransactionDetail {

	return t.confirmed
}

// UnconfirmedTransactions returns a channel which will be sent on as
// new relevant transactions are seen within the network.
func (t *txSubscriptionClient) UnconfirmedTransactions() chan *lnwallet.
	TransactionDetail {

	return t.unconfirmed
}

// Cancel finalizes the subscription, cleaning up any resources allocated.
func (t *txSubscriptionClient) Cancel() {
	t.once.Do(func() {
		close(t.quit)
		t.cancelStream()
		t.wg.Wait()
	})
}

// forwardTxDetail deduplicates repeated Wallet.SubscribeTxns observations for
// the same unconfirmed or block-confirmed state and forwards state transitions
// onto the subscription channels. It returns false when t.quit closes.
func (t *txSubscriptionClient) forwardTxDetail(
	detail *lnwallet.TransactionDetail,
	seenUnconfirmed map[chainhash.Hash]struct{},
	seenConfirmed map[chainhash.Hash]chainhash.Hash) bool {

	if detail.BlockHash != nil {
		// Defer confirmed delivery if a block-attached observation was
		// recorded above the wallet's current synced checkpoint; it has
		// zero confirmations until the checkpoint catches up.
		if detail.NumConfirmations <= 0 {
			return true
		}

		prevBlock, seen := seenConfirmed[detail.Hash]
		if seen && prevBlock == *detail.BlockHash {
			return true
		}

		delete(seenUnconfirmed, detail.Hash)
		seenConfirmed[detail.Hash] = *detail.BlockHash

		select {
		case t.confirmed <- detail:
			return true
		case <-t.quit:
			return false
		}
	}

	if _, seen := seenUnconfirmed[detail.Hash]; seen {
		return true
	}

	delete(seenConfirmed, detail.Hash)
	seenUnconfirmed[detail.Hash] = struct{}{}

	select {
	case t.unconfirmed <- detail:
		return true
	case <-t.quit:
		return false
	}
}

// notificationProxier forwards Wallet.SubscribeTxns events onto the confirmed
// and unconfirmed notification channels while deduplicating repeated
// observations of the same tx state.
func (t *txSubscriptionClient) notificationProxier() {
	defer t.wg.Done()

	seenUnconfirmed := make(map[chainhash.Hash]struct{})
	seenConfirmed := make(map[chainhash.Hash]chainhash.Hash)

	for {
		select {
		case txEvent, ok := <-t.events:
			if !ok {
				return
			}

			detail := walletTxDetailToLnwallet(txEvent.Detail)
			if !t.forwardTxDetail(
				detail, seenUnconfirmed, seenConfirmed,
			) {

				return
			}

		case <-t.quit:
			return
		}
	}
}

// SubscribeTransactions returns a TransactionSubscription client which
// is capable of receiving async notifications as new transactions
// related to the wallet are seen within the network, or found in
// blocks.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) SubscribeTransactions() (lnwallet.TransactionSubscription,
	error) {

	events, cancel, err := b.wallet.SubscribeTxns(context.Background())
	if err != nil {
		return nil, err
	}

	txClient := &txSubscriptionClient{
		events:       events,
		cancelStream: cancel,
		confirmed:    make(chan *lnwallet.TransactionDetail, 64),
		unconfirmed:  make(chan *lnwallet.TransactionDetail, 64),
		quit:         make(chan struct{}),
	}
	txClient.wg.Add(1)
	go txClient.notificationProxier()

	return txClient, nil
}

// checkWalletSynced evaluates whether a wallet sync snapshot reports live tip
// sync within the 2-hour freshness window, fetching the best chain header
// timestamp while the wallet is still catching up.
func checkWalletSynced(info *base.SyncInfo,
	chainSrc chain.Interface) (bool, int64, error) {

	syncState := info.SyncedTo
	if !info.Synced {
		bestHash, _, err := chainSrc.GetBestBlock()
		if err != nil {
			return false, 0, err
		}
		bestHeader, err := chainSrc.GetBlockHeader(bestHash)
		if err != nil {
			return false, 0, err
		}

		return false, bestHeader.Timestamp.Unix(), nil
	}

	bestTimestamp := syncState.Timestamp.Unix()
	blockHeader, err := chainSrc.GetBlockHeader(&syncState.Hash)
	if err != nil {
		return false, 0, err
	}

	if blockHeader.Timestamp.Before(time.Now().Add(-walletSyncTipMaxAge)) {
		return false, bestTimestamp, nil
	}

	return true, bestTimestamp, nil
}

// IsSynced returns a boolean indicating if from the PoV of the wallet, it has
// fully synced to the current best block in the main chain.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) IsSynced() (bool, int64, error) {
	// SyncInfo compares the committed wallet tip with the live chain.
	info, err := b.wallet.SyncInfo(context.Background())
	if err != nil {
		return false, 0, err
	}

	return checkWalletSynced(info, b.chain)
}

// WaitForSync waits for the managed wallet's live readiness. Neutrino also
// needs lnd's stricter freshness gate before daemon startup can continue.
// Live-ready wallets apply newly arriving blocks asynchronously.
func (b *BtcWallet) WaitForSync(ctx context.Context) error {
	client, ok := b.chain.(*chain.NeutrinoClient)
	if !ok {
		return b.wallet.WaitForSync(ctx)
	}

	// NewNeutrinoClient installs the active service. A custom client may
	// supply an interface implementation without this block feed.
	service, ok := client.CS.(*neutrino.ChainService)
	if !ok {
		return errors.New("Neutrino tip feed unavailable")
	}

	source := &neutrino.RescanChainSource{ChainService: service}

	// A wallet can stop while Neutrino continues serving a stale tip.
	// Use the transaction stream's closure to observe wallet shutdown.
	txs, cancel, err := b.wallet.SubscribeTxns(ctx)
	if err != nil {
		return err
	}
	defer cancel()

	return waitForNeutrinoSync(ctx, source, b.wallet.WaitForSync, txs)
}

// waitForNeutrinoSync waits for a fresh filter-ready tip and live wallet
// readiness. The chain notifier starts later, so use Neutrino's own feed.
func waitForNeutrinoSync(ctx context.Context, source neutrino.ChainSource,
	waitForWallet func(context.Context) error,
	txs <-chan *base.TxEvent) error {

	// Subscribe before taking the snapshot so a fresh tip arriving while
	// we read it will also be delivered by the subscription.
	sub, err := source.Subscribe(0)
	if err != nil {
		return fmt.Errorf("subscribe to Neutrino tip: %w", err)
	}
	defer sub.Cancel()

	tip, err := source.BestBlock()
	if err != nil {
		return fmt.Errorf("read Neutrino tip: %w", err)
	}

	for {
		if time.Since(tip.Timestamp) <= walletSyncTipMaxAge {
			// Ask for wallet readiness after the freshness wait.
			if err = waitForWallet(ctx); err != nil {
				return err
			}

			// A disconnect during readiness can restore a stale
			// parent before startup can resume.
			tip, err = source.BestBlock()
			if err != nil {
				return fmt.Errorf("read Neutrino tip: %w", err)
			}
			if time.Since(tip.Timestamp) <= walletSyncTipMaxAge {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()

		case _, ok := <-txs:
			if !ok {
				// Context cancellation also closes the stream.
				if err := ctx.Err(); err != nil {
					return err
				}

				return base.ErrWalletStopped
			}

		case event, ok := <-sub.Notifications:
			if !ok {
				return errors.New("Neutrino tip stream closed")
			}

			// A buffered connect can outlive its block, so read
			// the current tip when a notification appears fresh.
			tipAge := time.Since(event.ChainTip().Timestamp)
			if tipAge > walletSyncTipMaxAge {
				continue
			}
			tip, err = source.BestBlock()
			if err != nil {
				return fmt.Errorf("read Neutrino tip: %w", err)
			}
		}
	}
}

// GetRecoveryInfo returns a boolean indicating whether the wallet is started
// in recovery mode and a progress ratio in [0, 1].
//
// This is a part of the WalletController interface.
func (b *BtcWallet) GetRecoveryInfo() (bool, float64, error) {
	isRecoveryMode := true
	progress := float64(0)

	if b.cfg.RecoveryWindow == 0 {
		return false, progress, nil
	}

	info, err := b.wallet.Info(context.Background())
	if err != nil {
		return isRecoveryMode, progress, err
	}

	birthdayBlock := info.BirthdayBlock
	syncState := info.SyncedTo

	_, bestHeight, err := b.chain.GetBestBlock()
	if err != nil {
		return isRecoveryMode, progress, err
	}

	if syncState.Height < birthdayBlock.Height ||
		bestHeight < birthdayBlock.Height {

		return isRecoveryMode, progress, nil
	}

	progress = float64(syncState.Height-birthdayBlock.Height+1) /
		float64(bestHeight-birthdayBlock.Height+1)

	return isRecoveryMode, progress, nil
}

// FetchTx attempts to fetch a transaction in the wallet's database identified
// by the passed transaction hash. If the transaction can't be found, then a
// nil pointer is returned.
func (b *BtcWallet) FetchTx(txHash chainhash.Hash) (*wire.MsgTx, error) {
	detail, err := b.wallet.GetTx(context.Background(), txHash)
	if err != nil {
		// Honor the WalletController.FetchTx contract by mapping a
		// missing wallet tx record to (nil, nil) instead of surfacing
		// btcwallet's ErrTxNotFound sentinel.
		if errors.Is(err, base.ErrTxNotFound) {
			return nil, nil
		}

		return nil, err
	}

	msgTx := wire.NewMsgTx(2)
	if err := msgTx.Deserialize(bytes.NewReader(detail.RawTx)); err != nil {
		return nil, err
	}

	return msgTx, nil
}

// RemoveDescendants attempts to remove any transaction from the wallet's tx
// store (that may be unconfirmed) that spends outputs created by the passed
// transaction.
func (b *BtcWallet) RemoveDescendants(tx *wire.MsgTx) error {
	err := b.wallet.DeleteUnconfirmedTx(context.Background(), tx.TxHash())
	if errors.Is(err, base.ErrTxNotFound) ||
		errors.Is(err, base.ErrTxNotUnconfirmed) {

		return nil
	}

	return err
}

// CheckMempoolAcceptance checks the mempool acceptance of a tx via the managed
// wallet's chain backend.
func (b *BtcWallet) CheckMempoolAcceptance(tx *wire.MsgTx) error {
	return b.wallet.CheckMempoolAcceptance(context.Background(), tx)
}
