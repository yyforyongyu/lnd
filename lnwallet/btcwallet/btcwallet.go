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
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
)

const (
	defaultAccount  = uint32(waddrmgr.DefaultAccountNum)
	importedAccount = uint32(waddrmgr.ImportedAddrAccount)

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

	// walletMetaBucket is used to store wallet metadata.
	walletMetaBucket = "lnwallet"

	// walletReadyKey is used to indicate that the wallet has been
	// initialized.
	walletReadyKey = "ready"
)

var (
	// LndDefaultKeyScopes is the list of default key scopes that lnd adds
	// to its wallet.
	LndDefaultKeyScopes = []waddrmgr.KeyScope{
		waddrmgr.KeyScopeBIP0049Plus,
		waddrmgr.KeyScopeBIP0084,
		waddrmgr.KeyScopeBIP0086,
	}

	// errNoImportedAddrGen is an error returned when a new address is
	// requested for the default imported account within the wallet.
	errNoImportedAddrGen = errors.New("addresses cannot be generated for " +
		"the default imported account")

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
	// Keep the existing method set until the loader and each
	// remaining legacy wallet consumer have migrated.
	base.Interface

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
// backed by an active instance of btcwallet. At the time of the writing of
// this documentation, this implementation requires a full btcd node to
// operate.
type BtcWallet struct {
	// wallet provides the btcwallet operations used by this adapter.
	wallet ManagedWallet

	manager *base.Manager

	backend base.DBBackend

	chain chain.Interface

	cfg *Config

	netParams *chaincfg.Params

	chainKeyScope waddrmgr.KeyScope

	// accountMtx serialises the calls that add a named account, meaning
	// CreateAccount and ImportAccount. Both do the same check-then-act
	// against the same invariant — a name must exist in at most one key
	// scope — and both need two database transactions to do it, since
	// btcwallet exposes no way to check and create in one. Without a lock
	// covering both, two concurrent calls (in either combination) can pass
	// their duplicate checks and then each create the name under a
	// different scope, which is precisely the ambiguity the checks exist
	// to prevent.
	accountMtx sync.Mutex

	blockCache *blockcache.BlockCache

	*input.MusigSessionManager
}

// A compile time check to ensure that BtcWallet implements the
// WalletController and BlockChainIO interfaces.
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
	privPass := cfg.PrivatePass
	if len(privPass) == 0 {
		privPass = lnwallet.DefaultPrivatePassphrase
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
		if mgr != nil {
			_ = mgr.Stop()
		}
		chainSrc.Stop()
		chainSrc.WaitForShutdown()
	}

	if w == nil {
		var opened *base.Wallet
		mgr, opened, err = openOrCreateManagedWallet(
			ctx, &cfg, mgrCfg, chainSrc, pubPass, privPass,
		)
		if err != nil {
			return nil, err
		}
		w = opened
	}

	// Enforce watch-only custody consistency before returning BtcWallet.
	if w.IsWatchOnly() && !cfg.WatchOnly {
		cleanupOwned()
		return nil, fmt.Errorf("wallet is watch-only but we expect " +
			"it not to be; check if remote signing was disabled " +
			"by accident")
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

	if len(wallets) > 0 {
		return mgr, wallets[0], nil
	}

	recWin := cfg.RecoveryWindow
	createParams := base.CreateWalletParams{
		Name:              DefaultWalletName,
		Mode:              base.ModeGenSeed,
		RecoveryWindow:    &recWin,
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

// loaderCfg holds optional wallet loader configuration.
type loaderCfg struct {
	dbDirPath      string
	noFreelistSync bool
	dbTimeout      time.Duration
	useLocalDB     bool
	externalDB     kvdb.Backend
}

// LoaderOption is a functional option to update the optional loader config.
type LoaderOption func(*loaderCfg)

// LoaderWithLocalWalletDB configures the wallet loader to use the local db.
func LoaderWithLocalWalletDB(dbDirPath string, noFreelistSync bool,
	dbTimeout time.Duration) LoaderOption {

	return func(cfg *loaderCfg) {
		cfg.dbDirPath = dbDirPath
		cfg.noFreelistSync = noFreelistSync
		cfg.dbTimeout = dbTimeout
		cfg.useLocalDB = true
	}
}

// LoaderWithExternalWalletDB configures the wallet loadr to use an external db.
func LoaderWithExternalWalletDB(db kvdb.Backend) LoaderOption {
	return func(cfg *loaderCfg) {
		cfg.externalDB = db
	}
}

// NewWalletLoader constructs a wallet loader.
func NewWalletLoader(chainParams *chaincfg.Params, recoveryWindow uint32,
	opts ...LoaderOption) (*base.Loader, error) {

	cfg := &loaderCfg{}

	// Apply all functional options.
	for _, o := range opts {
		o(cfg)
	}

	if cfg.externalDB != nil && cfg.useLocalDB {
		return nil, fmt.Errorf("wallet can either be in the local or " +
			"an external db")
	}

	if cfg.externalDB != nil {
		loader, err := base.NewLoaderWithDB(
			chainParams, recoveryWindow, cfg.externalDB,
			func() (bool, error) {
				return externalWalletExists(cfg.externalDB)
			},
		)
		if err != nil {
			return nil, err
		}

		// Decorate wallet db with out own key such that we
		// can always check whether the wallet exists or not.
		loader.OnWalletCreated(onWalletCreated)
		return loader, nil
	}

	return base.NewLoader(
		chainParams, cfg.dbDirPath, cfg.noFreelistSync,
		cfg.dbTimeout, recoveryWindow,
	), nil
}

// externalWalletExists is a helper function that we use to template btcwallet's
// Loader in order to be able check if the wallet database has been initialized
// in an external DB.
func externalWalletExists(db kvdb.Backend) (bool, error) {
	exists := false
	err := kvdb.View(db, func(tx kvdb.RTx) error {
		metaBucket := tx.ReadBucket([]byte(walletMetaBucket))
		if metaBucket != nil {
			walletReady := metaBucket.Get([]byte(walletReadyKey))
			exists = string(walletReady) == walletReadyKey
		}

		return nil
	}, func() {})

	return exists, err
}

// onWalletCreated is executed when btcwallet creates the wallet the first time.
func onWalletCreated(tx kvdb.RwTx) error {
	metaBucket, err := tx.CreateTopLevelBucket([]byte(walletMetaBucket))
	if err != nil {
		return err
	}

	return metaBucket.Put([]byte(walletReadyKey), []byte(walletReadyKey))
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

// InternalWallet returns the managed wallet accepted by its callers.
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

// Start unlocks spendable wallets and ensures default on-chain key scopes are
// initialized while deferring full purpose-1017 key-family creation to
// on-demand lookups or account listings.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) Start() error {
	ctx := context.Background()

	if !b.wallet.IsWatchOnly() {
		privPass := b.cfg.PrivatePass
		if len(privPass) == 0 {
			privPass = lnwallet.DefaultPrivatePassphrase
		}
		err := b.wallet.Unlock(ctx, base.UnlockRequest{
			Passphrase: privPass,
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

// keyScopeForAccountAddr determines the appropriate key scope and selector of
// an account based on its name and requested address type.
func (b *BtcWallet) keyScopeForAccountAddr(ctx context.Context,
	accountName string, addrType lnwallet.AddressType) (waddrmgr.KeyScope,
	base.AccountSelector, error) {

	var addrKeyScope waddrmgr.KeyScope
	switch addrType {
	case lnwallet.WitnessPubKey:
		addrKeyScope = waddrmgr.KeyScopeBIP0084
	case lnwallet.NestedWitnessPubKey:
		addrKeyScope = waddrmgr.KeyScopeBIP0049Plus
	case lnwallet.TaprootPubkey:
		addrKeyScope = waddrmgr.KeyScopeBIP0086
	default:
		return waddrmgr.KeyScope{}, base.AccountSelector{},
			fmt.Errorf("unknown address type")
	}

	if accountName == lnwallet.DefaultAccountName {
		return addrKeyScope, base.NewAccountSelectorByName(
			addrKeyScope, lnwallet.DefaultAccountName,
		), nil
	}

	_, err := b.wallet.GetAccount(ctx, addrKeyScope, accountName)
	if err != nil {
		if keychain.IsAccountNotFoundErr(err) {
			scope, lookupErr := b.lookupFirstCustomAccountScope(
				ctx, accountName,
			)
			if lookupErr == nil {
				return waddrmgr.KeyScope{},
					base.AccountSelector{}, fmt.Errorf(
						"account %v exists under key "+
							"scope %v, not %v; "+
							"request the address "+
							"type belonging to "+
							"that scope instead",
						accountName, scope,
						addrKeyScope,
					)
			}
		}

		return waddrmgr.KeyScope{}, base.AccountSelector{}, err
	}

	return addrKeyScope, base.NewAccountSelectorByName(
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

	if accountName == waddrmgr.ImportedAddrAccountName {
		return nil, errNoImportedAddrGen
	}

	ctx := context.Background()
	_, selector, err := b.keyScopeForAccountAddr(ctx, accountName, t)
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

	if accountName == waddrmgr.ImportedAddrAccountName {
		return nil, errNoImportedAddrGen
	}

	ctx := context.Background()
	_, selector, err := b.keyScopeForAccountAddr(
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

// IsOurAddress checks if the passed address belongs to this wallet
//
// This is a part of the WalletController interface.
func (b *BtcWallet) IsOurAddress(a address.Address) bool {
	result, err := b.wallet.HaveAddress(a)
	return result && (err == nil)
}

// AddressInfo returns the information about an address, if it's known to this
// wallet.
//
// NOTE: This is a part of the WalletController interface.
func (b *BtcWallet) AddressInfo(a address.Address) (*base.AddressInfo, error) {
	info, err := b.wallet.GetAddressInfo(
		context.Background(), base.GetAddressInfoQuery{
			Addr:        a,
			SkipBalance: true,
		},
	)
	if err != nil {
		return nil, err
	}

	return &info, nil
}

// scopeListAddrType returns the canonical waddrmgr.AddressType used to query
// Wallet.ListAddresses for a non-custom account.
func scopeListAddrType(scope waddrmgr.KeyScope) (waddrmgr.AddressType, bool) {
	schema, ok := waddrmgr.ScopeAddrMap[scope]
	if !ok {
		return 0, false
	}

	return schema.ExternalAddrType, true
}

// importedAddrTypesForScope maps a default BIP key scope to the raw imported
// address types belonging to that scope across KVDB and SQL stores.
func importedAddrTypesForScope(
	scope waddrmgr.KeyScope) []waddrmgr.AddressType {

	addrType, ok := scopeListAddrType(scope)
	if !ok {
		return nil
	}

	if scope == waddrmgr.KeyScopeBIP0086 {
		return []waddrmgr.AddressType{
			addrType, waddrmgr.TaprootScript,
		}
	}

	return []waddrmgr.AddressType{addrType}
}

// kvdbImportedAccounts queries each default key scope's "imported" account
// deterministically on KVDB wallets so per-scope ImportedKeyCount values are
// never dropped by map-ordered ListAccountsByName short-circuiting.
func (b *BtcWallet) kvdbImportedAccounts(
	ctx context.Context) ([]*base.AccountInfo, error) {

	var out []*base.AccountInfo
	for _, scope := range waddrmgr.DefaultKeyScopes {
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

// listAccountByNameAndScope fetches a single named account within keyScope.
func (b *BtcWallet) listAccountByNameAndScope(ctx context.Context, name string,
	keyScope waddrmgr.KeyScope) ([]*base.AccountInfo, error) {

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
	if err != nil && !keychain.IsAccountNotFoundErr(err) {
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
	}

	return res, nil
}

// ListAccounts retrieves all accounts belonging to the wallet by default. A
// name and key scope filter can be provided to filter through all of the wallet
// accounts and return only those matching.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ListAccounts(name string,
	keyScope *waddrmgr.KeyScope) ([]*base.AccountInfo, error) {

	ctx := context.Background()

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
		return b.kvdbImportedAccounts(ctx)
	}

	accounts, err := b.wallet.ListAccountsByName(ctx, name)
	if err != nil && !keychain.IsAccountNotFoundErr(err) {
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

// isLndDefaultScope reports whether scope belongs to LndDefaultKeyScopes.
func isLndDefaultScope(scope waddrmgr.KeyScope) bool {
	for _, defaultScope := range LndDefaultKeyScopes {
		if scope == defaultScope {
			return true
		}
	}

	return false
}

// listAllAccounts returns the deduplicated union of default, imported, and
// purpose-1017 accounts across the wallet.
func (b *BtcWallet) listAllAccounts(
	ctx context.Context) ([]*base.AccountInfo, error) {

	allAccounts, err := b.wallet.ListAccounts(ctx)
	if err != nil && !keychain.IsAccountNotFoundErr(err) {
		return nil, err
	}

	type acctKey struct {
		scope waddrmgr.KeyScope
		name  string
	}

	var res []*base.AccountInfo
	seen := make(map[acctKey]bool)
	addAccount := func(a base.AccountInfo) {
		k := acctKey{scope: a.KeyScope, name: a.AccountName}
		if seen[k] {
			return
		}
		seen[k] = true
		res = append(res, &a)
	}

	for i := range allAccounts {
		if isLndDefaultScope(allAccounts[i].KeyScope) {
			addAccount(allAccounts[i])
		}
	}

	importedAccts, err := b.kvdbImportedAccounts(ctx)
	if err != nil {
		return nil, err
	}
	for _, acct := range importedAccts {
		addAccount(*acct)
	}

	for i := range allAccounts {
		if allAccounts[i].KeyScope == b.chainKeyScope {
			addAccount(allAccounts[i])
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
// The value scales with the number of public anchor channels but is
// capped at a maximum.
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
// In contrast to ImportAccount, which registers a watch-only account from an
// externally supplied extended public key, the account created here is fully
// owned by the wallet: it derives its own addresses and can sign for its own
// outputs. That makes it usable as an isolated pocket of funds inside a single
// wallet, because coin selection, change, balance and address derivation can
// all be scoped to it by name.
//
// NOTE: The wallet must be unlocked, as deriving the account key requires
// access to the master private key.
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

// ImportPublicKey imports a single derived public key into the wallet. The
// address type can usually be inferred from the key's version, but in the case
// of legacy versions (xpub, tpub), an address type must be specified as we
// intend to not support importing BIP-44 keys into the wallet using the legacy
// pay-to-pubkey-hash (P2PKH) scheme.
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

// isImmatureCoinbase reports whether an unspent output is an immature coinbase
// output that cannot yet be selected or listed for spending.
func (b *BtcWallet) isImmatureCoinbase(utxo *base.Utxo) bool {
	return utxo.IsCoinbase &&
		utxo.Confirmations < int32(b.netParams.CoinbaseMaturity)
}

// isEligibleAutoCoin reports whether utxo satisfies the wallet-wide eligibility
// rules shared by automatic coin selection in SendOutputs, CreateSimpleTx,
// FundPsbt, and ListUnspentWitness.
func (b *BtcWallet) isEligibleAutoCoin(ctx context.Context,
	utxo *base.Utxo) bool {

	return !utxo.Locked && !utxo.HasConflictingTx &&
		!b.isImmatureCoinbase(utxo) &&
		witnessAddressType(utxo.PkScript) != lnwallet.UnknownAddressType
}

// validateManualSimpleTxUtxo verifies that an explicitly selected outpoint
// belongs to the default wallet account, is unlocked, has no conflicting
// spend, satisfies minConfs, and is not an immature coinbase output.
func (b *BtcWallet) validateManualSimpleTxUtxo(ctx context.Context,
	op wire.OutPoint, minConfs int32) (*base.Utxo, error) {

	utxo, err := b.wallet.GetUtxo(ctx, op)
	if err != nil {
		return nil, err
	}
	if utxo.Locked {
		return nil, base.ErrUtxoLocked
	}
	if utxo.Account != lnwallet.DefaultAccountName ||
		utxo.Confirmations < minConfs || utxo.HasConflictingTx ||
		b.isImmatureCoinbase(utxo) {

		return nil, base.ErrUtxoNotEligible
	}

	return utxo, nil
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
			_, err := b.validateManualSimpleTxUtxo(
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

	if len(outputs) < 1 {
		return nil, lnwallet.ErrNoOutputs
	}
	if minConfs < 0 {
		return nil, lnwallet.ErrInvalidMinconf
	}

	// Validate each output against the default relay fee so dust outputs
	// match CreateSimpleTx's sentinel error instead of failing coin
	// selection or broadcast later.
	for _, output := range outputs {
		err := txrules.CheckOutput(output, txrules.DefaultRelayFeePerKb)
		if err != nil {
			return nil, err
		}
	}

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

	if len(outputs) < 1 {
		return nil, lnwallet.ErrNoOutputs
	}
	if minConfs < 0 {
		return nil, lnwallet.ErrInvalidMinconf
	}

	for _, output := range outputs {
		err := txrules.CheckOutput(
			output, txrules.DefaultRelayFeePerKb,
		)
		if err != nil {
			return nil, err
		}
	}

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

// mapLeaseError maps btcwallet lease error sentinels onto the legacy wtxmgr
// sentinels expected by WalletController callers.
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

	ctx := context.Background()
	if opts.ReleaseAfterSpendConfs > 0 {
		if opts.ReleaseAfterSpendConfs != NoExpiryLeaseConfs {
			return time.Time{}, fmt.Errorf(
				"%w: got %d, want %d",
				ErrUnsupportedLeaseSpendConfs,
				opts.ReleaseAfterSpendConfs, NoExpiryLeaseConfs,
			)
		}

		expiration, err := b.wallet.LeaseOutput(
			ctx, id, op, 0, base.WithNoExpiry(),
		)

		return expiration, mapLeaseError(err)
	}

	expiration, err := b.wallet.LeaseOutput(ctx, id, op, duration)

	return expiration, mapLeaseError(err)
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
//
// NOTE: we are mapping the errors returned from `sendrawtransaction` RPC or
// the reject reason from `testmempoolaccept` RPC.
func mapRpcclientError(err error) error {
	// If we failed to publish the transaction, check whether we got an
	// error of known type.
	switch {
	// If the wallet reports a double spend, convert it to our internal
	// ErrDoubleSpend and return.
	case errors.Is(err, chain.ErrMempoolConflict),
		errors.Is(err, chain.ErrMissingInputs),
		errors.Is(err, chain.ErrTxAlreadyKnown),
		errors.Is(err, chain.ErrTxAlreadyConfirmed):

		return lnwallet.ErrDoubleSpend

	// If the wallet reports that fee requirements for accepting the tx
	// into mempool are not met, convert it to our internal ErrMempoolFee
	// and return.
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
// path. It is deliberately not "success": a neutrino light client has no
// mempool, so it cannot confirm the package was accepted. It broadcasts the
// transactions and reports them as broadcast-but-unverified, which callers
// must treat as an unverified relay attempt, not a package-accept verdict.
const neutrinoBroadcastMsg = "broadcast-unverified"

// SubmitPackage submits a package of related transactions (topologically
// sorted, parents first and child last) for atomic validation and acceptance.
//
// Only the bitcoind backend performs real package submission, via the node's
// submitpackage RPC, which lets a zero-fee v3/TRUC parent be accepted via its
// fee-paying CPFP child (which sendrawtransaction rejects on its own). The
// btcd backend has no submitpackage handler and returns ErrUnimplemented.
//
// A neutrino light client has no mempool and cannot validate or atomically
// accept a package. As a best effort it broadcasts each transaction
// individually over the P2P network and relies on a peer's 1p1c package relay
// to assemble them. The returned PackageMsg is deliberately not "success": a
// light client cannot confirm acceptance, so callers must treat the result as
// an unverified broadcast rather than a package-accept verdict.
func (b *BtcWallet) SubmitPackage(txns []*wire.MsgTx,
	maxFeeRate *chainfee.SatPerVByte) (*btcjson.SubmitPackageResult,
	error) {

	if b.chain.BackEnd() == "neutrino" {
		// The best-effort neutrino broadcast goes through plain
		// SendRawTransaction, which cannot enforce a fee-rate ceiling,
		// so reject a caller-provided limit rather than silently
		// ignoring it and giving a false sense of protection.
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

	// bitcoind's submitpackage maxfeerate is expressed in BTC/kvB, so map
	// the optional sat/vByte ceiling onto it. A nil ceiling leaves the node
	// default unchanged; an explicit 0 disables the limit.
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
// expected by bitcoind's submitpackage maxfeerate argument: 1 sat/vByte is
// 1000 sat/kvB, and SatoshiPerBitcoin sats make a BTC, so
// BTC/kvB = sat/vByte * 1000 / SatoshiPerBitcoin.
//
// NOTE: the sat/vByte input is integer, so only whole-sat/vByte ceilings are
// expressible, and very large values lose precision once the float64 product
// exceeds 2^53.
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
			if txEvent == nil || txEvent.Detail == nil {
				continue
			}
			if txEvent.Detail.Status != base.TxStatusPublished {
				continue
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
func checkWalletSynced(info *base.Info,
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

	minus2Hours := time.Now().Add(-2 * time.Hour)
	if blockHeader.Timestamp.Before(minus2Hours) {
		return false, bestTimestamp, nil
	}

	return true, bestTimestamp, nil
}

// IsSynced returns a boolean indicating if from the PoV of the wallet, it has
// fully synced to the current best block in the main chain.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) IsSynced() (bool, int64, error) {
	info, err := b.wallet.Info(context.Background())
	if err != nil {
		return false, 0, err
	}

	return checkWalletSynced(info, b.chain)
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
