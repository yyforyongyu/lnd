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
	"github.com/btcsuite/btcwallet/walletdb"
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

	// walletMetaBucket is used to store wallet metadata.
	walletMetaBucket = "lnwallet"

	// walletReadyKey is used to indicate that the wallet has been
	// initialized.
	walletReadyKey = "ready"
)

var (
	// lightningAddrSchema is the scope addr schema for all keys that we
	// derive. We'll treat them all as p2wkh addresses, as atm we must
	// specify a particular type.
	lightningAddrSchema = waddrmgr.ScopeAddrSchema{
		ExternalAddrType: waddrmgr.WitnessPubKey,
		InternalAddrType: waddrmgr.WitnessPubKey,
	}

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

	chain chain.Interface

	db walletdb.DB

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

// New returns a new fully initialized instance of BtcWallet given a valid
// configuration struct.
func New(cfg Config, blockCache *blockcache.BlockCache) (*BtcWallet, error) {
	// Create the key scope for the coin type being managed by this wallet.
	chainKeyScope := waddrmgr.KeyScope{
		Purpose: keychain.BIP0043Purpose,
		Coin:    cfg.CoinType,
	}

	// Maybe the wallet has already been opened and unlocked by the
	// WalletUnlocker. So if we get a non-nil value from the config,
	// we assume everything is in order.
	var wallet = cfg.Wallet
	if wallet == nil {
		// No ready wallet was passed, so try to open an existing one.
		var pubPass []byte
		if cfg.PublicPass == nil {
			pubPass = defaultPubPassphrase
		} else {
			pubPass = cfg.PublicPass
		}

		loader, err := NewWalletLoader(
			cfg.NetParams, cfg.RecoveryWindow, cfg.LoaderOptions...,
		)
		if err != nil {
			return nil, err
		}
		walletExists, err := loader.WalletExists()
		if err != nil {
			return nil, err
		}

		if !walletExists {
			// Wallet has never been created, perform initial
			// set up.
			wallet, err = loader.CreateNewWallet(
				pubPass, cfg.PrivatePass, cfg.HdSeed,
				cfg.Birthday,
			)
			if err != nil {
				return nil, err
			}
		} else {
			// Wallet has been created and been initialized at
			// this point, open it along with all the required DB
			// namespaces, and the DB itself.
			wallet, err = loader.OpenExistingWallet(pubPass, false)
			if err != nil {
				return nil, err
			}
		}
	}

	finalWallet := &BtcWallet{
		cfg:           &cfg,
		wallet:        wallet,
		db:            wallet.Database(),
		chain:         cfg.ChainSource,
		netParams:     cfg.NetParams,
		chainKeyScope: chainKeyScope,
		blockCache:    blockCache,
	}

	finalWallet.MusigSessionManager = input.NewMusigSessionManager(
		finalWallet.fetchPrivKey,
	)

	return finalWallet, nil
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

// Start initializes the underlying rpc connection, the wallet itself, and
// begins syncing to the current available blockchain state.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) Start() error {
	// Is the wallet (according to its database) currently watch-only
	// already? If it is, we won't need to convert it later.
	walletIsWatchOnly := b.wallet.AddrManager().WatchOnly()

	// If the wallet is watch-only, but we don't expect it to be, then we
	// are in an unexpected state and cannot continue.
	if walletIsWatchOnly && !b.cfg.WatchOnly {
		return fmt.Errorf("wallet is watch-only but we expect it " +
			"not to be; check if remote signing was disabled by " +
			"accident")
	}

	// We'll start by unlocking the wallet and ensuring that the KeyScope:
	// (1017, 1) exists within the internal waddrmgr. We'll need this in
	// order to properly generate the keys required for signing various
	// contracts. If this is a watch-only wallet, we don't have any private
	// keys and therefore unlocking is not necessary.
	// Start the legacy wallet locker before UnlockDeprecated
	// so freshly created wallets can service the unlock request.
	b.wallet.StartDeprecated()

	if !walletIsWatchOnly {
		if err := b.wallet.UnlockDeprecated(b.cfg.PrivatePass, nil); err != nil {
			return err
		}

		// If the wallet isn't about to be converted, we need to inform
		// the user that this wallet still contains all private key
		// material and that they need to migrate the existing wallet.
		if b.cfg.WatchOnly && !b.cfg.MigrateWatchOnly {
			log.Warnf("Wallet is expected to be in watch-only " +
				"mode but hasn't been migrated to watch-only " +
				"yet, it still contains private keys; " +
				"consider turning on the watch-only wallet " +
				"migration in remote signing mode")
		}
	}

	// Because we might add new "default" key scopes over time, they are
	// created correctly for new wallets. Existing wallets don't
	// automatically add them, we need to do that manually now.
	for _, scope := range LndDefaultKeyScopes {
		_, err := b.wallet.AddrManager().FetchScopedKeyManager(scope)
		if waddrmgr.IsError(err, waddrmgr.ErrScopeNotFound) {
			// The default scope wasn't found, that probably means
			// it was added recently and older wallets don't know it
			// yet. Let's add it now.
			addrSchema := waddrmgr.ScopeAddrMap[scope]
			_, err := b.wallet.AddScopeManager(scope, addrSchema)
			if err != nil {
				return err
			}
		}
	}

	scope, err := b.wallet.AddrManager().FetchScopedKeyManager(
		b.chainKeyScope,
	)
	if err != nil {
		// If the scope hasn't yet been created (it wouldn't been
		// loaded by default if it was), then we'll manually create the
		// scope for the first time ourselves.
		manager, err := b.wallet.AddScopeManager(
			b.chainKeyScope, lightningAddrSchema,
		)
		if err != nil {
			return err
		}

		scope = manager
	}

	scopedMgr, ok := scope.(*waddrmgr.ScopedKeyManager)
	if !ok {
		return fmt.Errorf("unexpected scope manager type %T", scope)
	}

	// If the wallet is not watch-only atm, and the user wants to migrate it
	// to watch-only, we will set `convertToWatchOnly` to true so the wallet
	// accounts are created and converted.
	convertToWatchOnly := !walletIsWatchOnly && b.cfg.WatchOnly &&
		b.cfg.MigrateWatchOnly

	// Now that the wallet is unlocked, we'll go ahead and make sure we
	// create accounts for all the key families we're going to use. This
	// will make it possible to list all the account/family xpubs in the
	// wallet list RPC.
	err = b.wallet.InitAccounts(scopedMgr, convertToWatchOnly, 255)
	if err != nil {
		return err
	}

	// Establish an RPC connection in addition to starting the goroutines
	// in the underlying wallet.
	if err := b.chain.Start(context.Background()); err != nil {
		return err
	}

	// Pass the rpc client into the wallet so it can sync up to the
	// current main chain.
	b.wallet.SynchronizeRPC(b.chain)

	return nil
}

// Stop signals the wallet for shutdown. Shutdown may entail closing
// any active sockets, database handles, stopping goroutines, etc.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) Stop() error {
	b.wallet.StopDeprecated()

	b.wallet.WaitForShutdown()

	b.chain.Stop()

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

// keyScopeForAccountAddr determines the appropriate key scope of an account
// based on its name/address type.
func (b *BtcWallet) keyScopeForAccountAddr(accountName string,
	addrType lnwallet.AddressType) (waddrmgr.KeyScope, uint32, error) {

	// Map the requested address type to its key scope.
	var addrKeyScope waddrmgr.KeyScope
	switch addrType {
	case lnwallet.WitnessPubKey:
		addrKeyScope = waddrmgr.KeyScopeBIP0084
	case lnwallet.NestedWitnessPubKey:
		addrKeyScope = waddrmgr.KeyScopeBIP0049Plus
	case lnwallet.TaprootPubkey:
		addrKeyScope = waddrmgr.KeyScopeBIP0086
	default:
		return waddrmgr.KeyScope{}, 0,
			fmt.Errorf("unknown address type")
	}

	// The default account spans across multiple key scopes, so the
	// requested address type should already be valid for this account.
	if accountName == lnwallet.DefaultAccountName {
		return addrKeyScope, defaultAccount, nil
	}

	// Otherwise, look up the custom account and if it supports the given
	// key scope.
	accountNumber, err := b.wallet.AccountNumber(addrKeyScope, accountName)
	if err != nil {
		// A custom account lives in exactly one key scope — one of
		// BIP-0049Plus, BIP-0084 or BIP-0086, fixed when it was
		// created — so asking for an address type that maps elsewhere
		// reports the account as missing even though it exists. That
		// bare "not found" says nothing about which scope to ask for,
		// so check whether the name resolves anywhere before passing
		// it on.
		if waddrmgr.IsError(err, waddrmgr.ErrAccountNotFound) {
			scope, _, lookupErr := b.lookupFirstCustomAccount(
				accountName,
			)
			if lookupErr == nil {
				return waddrmgr.KeyScope{}, 0, fmt.Errorf(
					"account %v exists under key scope "+
						"%v, not %v; request the "+
						"address type belonging to "+
						"that scope instead",
					accountName, scope, addrKeyScope)
			}
		}

		return waddrmgr.KeyScope{}, 0, err
	}

	return addrKeyScope, accountNumber, nil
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

	// Addresses cannot be derived from the catch-all imported accounts.
	if accountName == waddrmgr.ImportedAddrAccountName {
		return nil, errNoImportedAddrGen
	}

	keyScope, account, err := b.keyScopeForAccountAddr(accountName, t)
	if err != nil {
		return nil, err
	}

	if change {
		return b.wallet.NewChangeAddress(account, keyScope)
	}
	return b.wallet.NewAddressDeprecated(account, keyScope)
}

// LastUnusedAddress returns the last *unused* address known by the wallet. An
// address is unused if it hasn't received any payments. This can be useful in
// UIs in order to continually show the "freshest" address without having to
// worry about "address inflation" caused by continual refreshing. Similar to
// NewAddress it can derive a specified address type, and also optionally a
// change address. The account parameter must be non-empty as it determines
// which account the address should be generated from.
func (b *BtcWallet) LastUnusedAddress(addrType lnwallet.AddressType,
	accountName string) (address.Address, error) {

	// Addresses cannot be derived from the catch-all imported accounts.
	if accountName == waddrmgr.ImportedAddrAccountName {
		return nil, errNoImportedAddrGen
	}

	keyScope, account, err := b.keyScopeForAccountAddr(accountName, addrType)
	if err != nil {
		return nil, err
	}

	return b.wallet.CurrentAddress(account, keyScope)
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

	// The scoped KVDB listing leaves out the reserved imported account.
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

	accountInfo, err := b.wallet.ImportAccount(ctx, importParams, dryRun)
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

	if err := b.wallet.Broadcast(ctx, authoredTx.Tx, label); err != nil {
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

// LeaseOutput locks an output to the given ID, preventing it from being
// available for any future coin selection attempts. The absolute time of the
// lock's expiration is returned. The expiration of the lock can be extended by
// successive invocations of this call. Outputs can be unlocked before their
// expiration through `ReleaseOutput`.
//
// If the output is not known, wtxmgr.ErrUnknownOutput is returned. If the
// output has already been locked to a different ID, then
// wtxmgr.ErrOutputAlreadyLocked is returned.
//
// NOTE: This method requires the global coin selection lock to be held.
func (b *BtcWallet) LeaseOutput(id wtxmgr.LockID, op wire.OutPoint,
	duration time.Duration) (time.Time, error) {

	// Make sure we don't attempt to double lock an output that's been
	// locked by the in-memory implementation.
	if b.wallet.LockedOutpoint(op) {
		return time.Time{}, wtxmgr.ErrOutputAlreadyLocked
	}

	return b.wallet.LeaseOutputDeprecated(id, op, duration)
}

// LeaseOutputWithOptions locks an output and applies optional persisted lease
// behavior supported by btcwallet. It returns wtxmgr.ErrUnknownOutput if the
// output is unknown and wtxmgr.ErrOutputAlreadyLocked if another owner holds
// its lease.
//
// NOTE: This method requires the global coin selection lock to be held.
func (b *BtcWallet) LeaseOutputWithOptions(id wtxmgr.LockID,
	op wire.OutPoint, duration time.Duration,
	opts lnwallet.LeaseOutputOptions) (time.Time, error) {

	// Make sure we don't attempt to double lock an output that's been
	// locked by the in-memory implementation.
	if b.wallet.LockedOutpoint(op) {
		return time.Time{}, wtxmgr.ErrOutputAlreadyLocked
	}

	if opts.ReleaseAfterSpendConfs == 0 {
		return b.wallet.LeaseOutputDeprecated(id, op, duration)
	}

	if opts.ReleaseAfterSpendConfs != 1 {
		return time.Time{}, fmt.Errorf(
			"unsupported release-after-spend confirmation depth: %d",
			opts.ReleaseAfterSpendConfs,
		)
	}

	return b.wallet.LeaseOutput(
		context.Background(), id, op, duration, base.WithNoExpiry(),
	)
}

// ListLeasedOutputs returns a list of all currently locked outputs.
func (b *BtcWallet) ListLeasedOutputs() ([]*base.ListLeasedOutputResult,
	error) {

	return b.wallet.ListLeasedOutputsDeprecated()
}

// ReleaseOutput unlocks an output, allowing it to be available for coin
// selection if it remains unspent. The ID should match the one used to
// originally lock the output.
//
// NOTE: This method requires the global coin selection lock to be held.
func (b *BtcWallet) ReleaseOutput(id wtxmgr.LockID, op wire.OutPoint) error {
	return b.wallet.ReleaseOutputDeprecated(id, op)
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

// PublishTransaction performs cursory validation (dust checks, etc), then
// finally broadcasts the passed transaction to the Bitcoin network.
func (b *BtcWallet) PublishTransaction(tx *wire.MsgTx, label string) error {
	ctx := context.Background()
	return mapRpcclientError(b.wallet.Broadcast(ctx, tx, label))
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

// extractBalanceDelta extracts the net balance delta from the PoV of the
// wallet given a TransactionSummary.
func extractBalanceDelta(
	txSummary base.TransactionSummary,
	tx *wire.MsgTx,
) (btcutil.Amount, error) {
	// For each input we debit the wallet's outflow for this transaction,
	// and for each output we credit the wallet's inflow for this
	// transaction.
	var balanceDelta btcutil.Amount
	for _, input := range txSummary.MyInputs {
		balanceDelta -= input.PreviousAmount
	}
	for _, output := range txSummary.MyOutputs {
		balanceDelta += btcutil.Amount(tx.TxOut[output.Index].Value)
	}

	return balanceDelta, nil
}

// getPreviousOutpoints is a helper function which gets the previous
// outpoints of a transaction.
func getPreviousOutpoints(wireTx *wire.MsgTx,
	myInputs []base.TransactionSummaryInput) []lnwallet.PreviousOutPoint {

	// isOurOutput is a map containing the output indices
	// controlled by the wallet.
	// Note: We make use of the information in `myInputs` provided
	// by the `wallet.TransactionSummary` structure that holds
	// information only if the input/previous_output is controlled by the wallet.
	isOurOutput := make(map[uint32]bool, len(myInputs))
	for _, myInput := range myInputs {
		isOurOutput[myInput.Index] = true
	}

	previousOutpoints := make([]lnwallet.PreviousOutPoint, len(wireTx.TxIn))
	for idx, txIn := range wireTx.TxIn {
		previousOutpoints[idx] = lnwallet.PreviousOutPoint{
			OutPoint:    txIn.PreviousOutPoint.String(),
			IsOurOutput: isOurOutput[uint32(idx)],
		}
	}

	return previousOutpoints
}

// GetTransactionDetails returns details of a transaction given its
// transaction hash.
func (b *BtcWallet) GetTransactionDetails(
	txHash *chainhash.Hash) (*lnwallet.TransactionDetail, error) {

	// Grab the best block the wallet knows of, we'll use this to calculate
	// # of confirmations shortly below.
	bestBlock := b.wallet.SyncedTo()
	currentHeight := bestBlock.Height
	tx, err := b.wallet.GetTransaction(*txHash)
	if err != nil {
		return nil, err
	}

	// For both confirmed and unconfirmed transactions, create a
	// TransactionDetail which re-packages the data returned by the base
	// wallet.
	if tx.Confirmations > 0 {
		txDetails, err := minedTransactionsToDetails(
			currentHeight,
			base.Block{
				Transactions: []base.TransactionSummary{
					tx.Summary,
				},
				Hash:      tx.BlockHash,
				Height:    tx.Height,
				Timestamp: tx.Summary.Timestamp},
			b.netParams,
		)
		if err != nil {
			return nil, err
		}

		return txDetails[0], nil
	}

	return unminedTransactionsToDetail(tx.Summary, b.netParams)
}

// minedTransactionsToDetails is a helper function which converts a summary
// information about mined transactions to a TransactionDetail.
func minedTransactionsToDetails(
	currentHeight int32,
	block base.Block,
	chainParams *chaincfg.Params,
) ([]*lnwallet.TransactionDetail, error) {

	details := make([]*lnwallet.TransactionDetail, 0, len(block.Transactions))
	for _, tx := range block.Transactions {
		wireTx := &wire.MsgTx{}
		txReader := bytes.NewReader(tx.Transaction)

		if err := wireTx.Deserialize(txReader); err != nil {
			return nil, err
		}

		// isOurAddress is a map containing the output indices
		// controlled by the wallet.
		// Note: We make use of the information in `MyOutputs` provided
		// by the `wallet.TransactionSummary` structure that holds
		// information only if the output is controlled by the wallet.
		isOurAddress := make(map[int]bool, len(tx.MyOutputs))
		for _, o := range tx.MyOutputs {
			isOurAddress[int(o.Index)] = true
		}

		var outputDetails []lnwallet.OutputDetail
		for i, txOut := range wireTx.TxOut {
			var addresses []address.Address
			sc, outAddresses, _, err := txscript.ExtractPkScriptAddrs(
				txOut.PkScript, chainParams,
			)
			if err == nil {
				// Add supported addresses.
				addresses = outAddresses
			}

			outputDetails = append(outputDetails, lnwallet.OutputDetail{
				OutputType:   sc,
				Addresses:    addresses,
				PkScript:     txOut.PkScript,
				OutputIndex:  i,
				Value:        btcutil.Amount(txOut.Value),
				IsOurAddress: isOurAddress[i],
			})
		}

		previousOutpoints := getPreviousOutpoints(wireTx, tx.MyInputs)

		txDetail := &lnwallet.TransactionDetail{
			Hash:              *tx.Hash,
			NumConfirmations:  currentHeight - block.Height + 1,
			BlockHash:         block.Hash,
			BlockHeight:       block.Height,
			Timestamp:         block.Timestamp,
			TotalFees:         int64(tx.Fee),
			OutputDetails:     outputDetails,
			RawTx:             tx.Transaction,
			Label:             tx.Label,
			PreviousOutpoints: previousOutpoints,
		}

		balanceDelta, err := extractBalanceDelta(tx, wireTx)
		if err != nil {
			return nil, err
		}
		txDetail.Value = balanceDelta

		details = append(details, txDetail)
	}

	return details, nil
}

// unminedTransactionsToDetail is a helper function which converts a summary
// for an unconfirmed transaction to a transaction detail.
func unminedTransactionsToDetail(
	summary base.TransactionSummary,
	chainParams *chaincfg.Params,
) (*lnwallet.TransactionDetail, error) {

	wireTx := &wire.MsgTx{}
	txReader := bytes.NewReader(summary.Transaction)

	if err := wireTx.Deserialize(txReader); err != nil {
		return nil, err
	}

	// isOurAddress is a map containing the output indices controlled by
	// the wallet.
	// Note: We make use of the information in `MyOutputs` provided
	// by the `wallet.TransactionSummary` structure that holds information
	// only if the output is controlled by the wallet.
	isOurAddress := make(map[int]bool, len(summary.MyOutputs))
	for _, o := range summary.MyOutputs {
		isOurAddress[int(o.Index)] = true
	}

	var outputDetails []lnwallet.OutputDetail
	for i, txOut := range wireTx.TxOut {
		var addresses []address.Address
		sc, outAddresses, _, err := txscript.ExtractPkScriptAddrs(
			txOut.PkScript, chainParams,
		)
		if err == nil {
			// Add supported addresses.
			addresses = outAddresses
		}

		outputDetails = append(outputDetails, lnwallet.OutputDetail{
			OutputType:   sc,
			Addresses:    addresses,
			PkScript:     txOut.PkScript,
			OutputIndex:  i,
			Value:        btcutil.Amount(txOut.Value),
			IsOurAddress: isOurAddress[i],
		})
	}

	previousOutpoints := getPreviousOutpoints(wireTx, summary.MyInputs)

	txDetail := &lnwallet.TransactionDetail{
		Hash:              *summary.Hash,
		TotalFees:         int64(summary.Fee),
		Timestamp:         summary.Timestamp,
		OutputDetails:     outputDetails,
		RawTx:             summary.Transaction,
		Label:             summary.Label,
		PreviousOutpoints: previousOutpoints,
	}

	balanceDelta, err := extractBalanceDelta(summary, wireTx)
	if err != nil {
		return nil, err
	}
	txDetail.Value = balanceDelta

	return txDetail, nil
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
		// Compare the limit to the remaining count. This avoids adding
		// caller-controlled values before deciding whether to clamp the
		// requested end.
		limit := uint64(maxTransactions)
		remaining := total - first
		if limit < remaining {
			end = first + limit
		}
	}

	// Both bounds are no greater than len(txDetails), so these conversions
	// are safe on both 32-bit and 64-bit platforms.
	page := txDetails[int(first):int(end)]

	return page, first, end - 1
}

// ListTransactionDetails returns a list of all transactions which are relevant
// to the wallet over [startHeight;endHeight]. To include unconfirmed
// transactions, endHeight should be set to the special value -1. This will
// return transactions from the tip of the chain until the start height
// (inclusive) and unconfirmed transactions. The account parameter serves as
// a filter to retrieve the transactions relevant to a specific account. When
// empty, transactions of all wallet accounts are returned.
//
// The returned confirmed transactions are ordered from the oldest to the
// newest when startHeight is not greater than endHeight. If startHeight is
// greater than endHeight, the blocks are read in reverse and the confirmed
// transactions are ordered from the newest to the oldest instead. Unconfirmed
// transactions always come last. Pagination (indexOffset/maxTransactions) is
// applied over this ordering. Any presentation ordering is left to the caller.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ListTransactionDetails(startHeight, endHeight int32,
	accountFilter string, indexOffset uint32,
	maxTransactions uint32) ([]*lnwallet.TransactionDetail, uint64, uint64,
	error) {

	// Grab the best block the wallet knows of, we'll use this to calculate
	// # of confirmations shortly below.
	bestBlock := b.wallet.SyncedTo()
	currentHeight := bestBlock.Height

	// We'll attempt to find all transactions from start to end height.
	start := base.NewBlockIdentifierFromHeight(startHeight)
	stop := base.NewBlockIdentifierFromHeight(endHeight)
	txns, err := b.wallet.GetTransactions(start, stop, accountFilter, nil)
	if err != nil {
		return nil, 0, 0, err
	}

	txDetails := make([]*lnwallet.TransactionDetail, 0,
		len(txns.MinedTransactions)+len(txns.UnminedTransactions))

	// For both confirmed and unconfirmed transactions, create a
	// TransactionDetail which re-packages the data returned by the base
	// wallet.
	for _, blockPackage := range txns.MinedTransactions {
		details, err := minedTransactionsToDetails(
			currentHeight, blockPackage, b.netParams,
		)
		if err != nil {
			return nil, 0, 0, err
		}

		txDetails = append(txDetails, details...)
	}
	for _, tx := range txns.UnminedTransactions {
		detail, err := unminedTransactionsToDetail(tx, b.netParams)
		if err != nil {
			return nil, 0, 0, err
		}

		txDetails = append(txDetails, detail)
	}

	page, firstIndex, lastIndex := transactionDetailsPage(
		txDetails, indexOffset, maxTransactions,
	)

	return page, firstIndex, lastIndex, nil
}

// txSubscriptionClient encapsulates the transaction notification client from
// the base wallet. Notifications received from the client will be proxied over
// two distinct channels.
type txSubscriptionClient struct {
	txClient base.TransactionNotificationsClient

	confirmed   chan *lnwallet.TransactionDetail
	unconfirmed chan *lnwallet.TransactionDetail

	w ManagedWallet

	wg   sync.WaitGroup
	quit chan struct{}
}

// ConfirmedTransactions returns a channel which will be sent on as new
// relevant transactions are confirmed.
//
// This is part of the TransactionSubscription interface.
func (t *txSubscriptionClient) ConfirmedTransactions() chan *lnwallet.TransactionDetail {
	return t.confirmed
}

// UnconfirmedTransactions returns a channel which will be sent on as
// new relevant transactions are seen within the network.
//
// This is part of the TransactionSubscription interface.
func (t *txSubscriptionClient) UnconfirmedTransactions() chan *lnwallet.TransactionDetail {
	return t.unconfirmed
}

// Cancel finalizes the subscription, cleaning up any resources allocated.
//
// This is part of the TransactionSubscription interface.
func (t *txSubscriptionClient) Cancel() {
	close(t.quit)
	t.wg.Wait()

	t.txClient.Done()
}

// notificationProxier proxies the notifications received by the underlying
// wallet's notification client to a higher-level TransactionSubscription
// client.
func (t *txSubscriptionClient) notificationProxier() {
	defer t.wg.Done()

out:
	for {
		select {
		case txNtfn := <-t.txClient.C:
			// TODO(roasbeef): handle detached blocks
			currentHeight := t.w.SyncedTo().Height

			// Launch a goroutine to re-package and send
			// notifications for any newly confirmed transactions.
			//nolint:ll
			go func(txNtfn *base.TransactionNotifications) {
				for _, block := range txNtfn.AttachedBlocks {
					details, err := minedTransactionsToDetails(
						currentHeight, block,
						t.w.ChainParams(),
					)
					if err != nil {
						continue
					}

					for _, d := range details {
						select {
						case t.confirmed <- d:
						case <-t.quit:
							return
						}
					}
				}
			}(txNtfn)

			// Launch a goroutine to re-package and send
			// notifications for any newly unconfirmed transactions.
			go func(txNtfn *base.TransactionNotifications) {
				for _, tx := range txNtfn.UnminedTransactions {
					detail, err := unminedTransactionsToDetail(
						tx, t.w.ChainParams(),
					)
					if err != nil {
						continue
					}

					select {
					case t.unconfirmed <- detail:
					case <-t.quit:
						return
					}
				}
			}(txNtfn)
		case <-t.quit:
			break out
		}
	}
}

// SubscribeTransactions returns a TransactionSubscription client which
// is capable of receiving async notifications as new transactions
// related to the wallet are seen within the network, or found in
// blocks.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) SubscribeTransactions() (lnwallet.TransactionSubscription, error) {
	walletClient := b.wallet.NotificationServer().TransactionNotifications()

	txClient := &txSubscriptionClient{
		txClient:    walletClient,
		confirmed:   make(chan *lnwallet.TransactionDetail),
		unconfirmed: make(chan *lnwallet.TransactionDetail),
		w:           b.wallet,
		quit:        make(chan struct{}),
	}
	txClient.wg.Add(1)
	go txClient.notificationProxier()

	return txClient, nil
}

// IsSynced returns a boolean indicating if from the PoV of the wallet, it has
// fully synced to the current best block in the main chain.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) IsSynced() (bool, int64, error) {
	// Grab the best chain state the wallet is currently aware of.
	syncState := b.wallet.SyncedTo()

	// We'll also extract the current best wallet timestamp so the caller
	// can get an idea of where we are in the sync timeline.
	bestTimestamp := syncState.Timestamp.Unix()

	// Next, query the chain backend to grab the info about the tip of the
	// main chain.
	bestHash, bestHeight, err := b.cfg.ChainSource.GetBestBlock()
	if err != nil {
		return false, 0, err
	}

	// Make sure the backing chain has been considered synced first.
	if !b.wallet.ChainSynced() {
		bestHeader, err := b.cfg.ChainSource.GetBlockHeader(bestHash)
		if err != nil {
			return false, 0, err
		}
		bestTimestamp = bestHeader.Timestamp.Unix()
		return false, bestTimestamp, nil
	}

	// The wallet is only synced if its full block stamp matches the chain
	// source. Comparing the height alone can produce a false positive while
	// a reorg replaces a block at the same height, or while the wallet is
	// rolling back from a tip ahead of the chain source.
	if syncState.Height != bestHeight || syncState.Hash != *bestHash {
		return false, bestTimestamp, nil
	}

	// If the wallet is on par with the current best chain tip, then we
	// still may not yet be synced as the chain backend may still be
	// catching up to the main chain. So we'll grab the block header in
	// order to make a guess based on the current time stamp.
	blockHeader, err := b.cfg.ChainSource.GetBlockHeader(bestHash)
	if err != nil {
		return false, 0, err
	}

	// If the timestamp on the best header is more than 2 hours in the
	// past, then we're not yet synced.
	minus24Hours := time.Now().Add(-2 * time.Hour)
	if blockHeader.Timestamp.Before(minus24Hours) {
		return false, bestTimestamp, nil
	}

	return true, bestTimestamp, nil
}

// GetRecoveryInfo returns a boolean indicating whether the wallet is started
// in recovery mode. It also returns a float64, ranging from 0 to 1,
// representing the recovery progress made so far.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) GetRecoveryInfo() (bool, float64, error) {
	isRecoveryMode := true
	progress := float64(0)

	// A zero value in RecoveryWindow indicates there is no trigger of
	// recovery mode.
	if b.cfg.RecoveryWindow == 0 {
		isRecoveryMode = false
		return isRecoveryMode, progress, nil
	}

	// Query the wallet's birthday block from db.
	birthdayBlock, err := b.wallet.BirthdayBlock()
	if err != nil {
		// The wallet won't start until the backend is synced, thus the birthday
		// block won't be set and this particular error will be returned. We'll
		// catch this error and return a progress of 0 instead.
		if waddrmgr.IsError(err, waddrmgr.ErrBirthdayBlockNotSet) {
			return isRecoveryMode, progress, nil
		}

		return isRecoveryMode, progress, err
	}

	// Grab the best chain state the wallet is currently aware of.
	syncState := b.wallet.SyncedTo()

	// Next, query the chain backend to grab the info about the tip of the
	// main chain.
	//
	// NOTE: The actual recovery process is handled by the btcsuite/btcwallet.
	// The process purposefully doesn't update the best height. It might create
	// a small difference between the height queried here and the height used
	// in the recovery process, ie, the bestHeight used here might be greater,
	// showing the recovery being unfinished while it's actually done. However,
	// during a wallet rescan after the recovery, the wallet's synced height
	// will catch up and this won't be an issue.
	_, bestHeight, err := b.cfg.ChainSource.GetBestBlock()
	if err != nil {
		return isRecoveryMode, progress, err
	}

	// The birthday block height might be greater than the current synced height
	// in a newly restored wallet, and might be greater than the chain tip if a
	// rollback happens. In that case, we will return zero progress here.
	if syncState.Height < birthdayBlock.Height ||
		bestHeight < birthdayBlock.Height {

		return isRecoveryMode, progress, nil
	}

	// progress is the ratio of the [number of blocks processed] over the [total
	// number of blocks] needed in a recovery mode, ranging from 0 to 1, in
	// which,
	// - total number of blocks is the current chain's best height minus the
	//   wallet's birthday height plus 1.
	// - number of blocks processed is the wallet's synced height minus its
	//   birthday height plus 1.
	// - If the wallet is born very recently, the bestHeight can be equal to
	//   the birthdayBlock.Height, and it will recovery instantly.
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
