package chainreg

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil/v2/gcs"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightningnetwork/lnd/chainntnfs"
	graphdb "github.com/lightningnetwork/lnd/graph/db"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/routing/chainview"
)

var (
	// defaultFee is the fee that is returned by NoChainBackend.
	defaultFee = chainfee.FeePerKwFloor

	// noChainBackendName is the backend name returned by NoChainBackend.
	noChainBackendName = "nochainbackend"

	// errNotImplemented is the error that is returned by NoChainBackend for
	// any operation that is not supported by it. Such paths should in
	// practice never been hit, so seeing this error either means a remote
	// signing instance was used for an unsupported purpose or a previously
	// forgotten edge case path was hit.
	errNotImplemented = errors.New("not implemented in nochainbackend " +
		"mode")

	// noChainBackendBestHash is the chain hash of the chain tip that is
	// returned by NoChainBackend.
	noChainBackendBestHash = &chainhash.Hash{0x01}

	// noChainBackendBestHeight is the best height that is returned by
	// NoChainBackend.
	noChainBackendBestHeight int32 = 1
)

// NoChainBackend is a mock implementation of the following interfaces:
//   - chainview.FilteredChainView
//   - chainntnfs.ChainNotifier
//   - chainfee.Estimator
type NoChainBackend struct {
}

func (n *NoChainBackend) EstimateFeePerKW(uint32) (chainfee.SatPerKWeight,
	error) {

	return defaultFee, nil
}

func (n *NoChainBackend) RelayFeePerKW() chainfee.SatPerKWeight {
	return defaultFee
}

func (n *NoChainBackend) RegisterConfirmationsNtfn(*chainhash.Hash, []byte,
	uint32, uint32,
	...chainntnfs.NotifierOption) (*chainntnfs.ConfirmationEvent, error) {

	return nil, errNotImplemented
}

func (n *NoChainBackend) RegisterSpendNtfn(*wire.OutPoint, []byte,
	uint32) (*chainntnfs.SpendEvent, error) {

	return nil, errNotImplemented
}

func (n *NoChainBackend) RegisterBlockEpochNtfn(
	*chainntnfs.BlockEpoch) (*chainntnfs.BlockEpochEvent, error) {

	epochChan := make(chan *chainntnfs.BlockEpoch)
	return &chainntnfs.BlockEpochEvent{
		Epochs: epochChan,
		Cancel: func() {
			close(epochChan)
		},
	}, nil
}

func (n *NoChainBackend) Started() bool {
	return true
}

func (n *NoChainBackend) FilteredBlocks() <-chan *chainview.FilteredBlock {
	return make(chan *chainview.FilteredBlock)
}

func (n *NoChainBackend) DisconnectedBlocks() <-chan *chainview.FilteredBlock {
	return make(chan *chainview.FilteredBlock)
}

func (n *NoChainBackend) UpdateFilter([]graphdb.EdgePoint, uint32) error {
	return nil
}

func (n *NoChainBackend) FilterBlock(*chainhash.Hash) (*chainview.FilteredBlock,
	error) {

	return nil, errNotImplemented
}

func (n *NoChainBackend) Start() error {
	return nil
}

func (n *NoChainBackend) Stop() error {
	return nil
}

var _ chainview.FilteredChainView = (*NoChainBackend)(nil)
var _ chainntnfs.ChainNotifier = (*NoChainBackend)(nil)
var _ chainfee.Estimator = (*NoChainBackend)(nil)

// NoChainSource is a mock implementation of chain.Interface.
// The mock is designed to return static values where necessary to make any
// caller believe the chain is fully synced to virtual block height 1 (hash
// 0x0000..0001). That should avoid calls to other methods completely since they
// are only used for advancing the chain forward.
type NoChainSource struct {
	mu        sync.Mutex
	notifChan chan interface{}

	// The map owns each reader's cancellation callback. Track Stop
	// separately so a fresh static source can enroll its first reader.
	eventSubs    map[*noChainEventSub]func() bool
	eventStopped bool

	BestBlockTime time.Time

	// GenesisHash is the genesis block hash of the active network. When
	// set, height 0 resolves to GenesisHash and height 1 sets PrevBlock to
	// GenesisHash so wallet.Manager's initial chain scan links cleanly.
	GenesisHash *chainhash.Hash
}

// blockHeaderForHash constructs a synthetic block header linking height 1 to
// GenesisHash when configured.
func (n *NoChainSource) blockHeaderForHash(
	hash *chainhash.Hash) wire.BlockHeader {

	var prevBlock chainhash.Hash
	if n.GenesisHash != nil && hash != nil &&
		*hash == *noChainBackendBestHash {

		prevBlock = *n.GenesisHash
	}

	return wire.BlockHeader{
		PrevBlock: prevBlock,
		Timestamp: n.BestBlockTime,
	}
}

// Start initializes the static notification channel with a buffered
// RescanFinished marker so legacy Notifications consumers observe completion
// without spawning a background goroutine.
func (n *NoChainSource) Start(_ context.Context) error {
	ch := make(chan interface{}, 1)
	ch <- &chain.RescanFinished{
		Hash:   noChainBackendBestHash,
		Height: noChainBackendBestHeight,
		Time:   n.BestBlockTime,
	}

	n.mu.Lock()
	n.notifChan = ch
	n.eventStopped = false
	n.mu.Unlock()

	return nil
}

// Stop retires the idle readers with the source-shutdown result.
func (n *NoChainSource) Stop() {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.eventStopped = true
	for sub := range n.eventSubs {
		n.retireEventSub(sub, nil)
	}
	n.eventSubs = nil
}

func (n *NoChainSource) WaitForShutdown() {
}

func (n *NoChainSource) GetBestBlock() (*chainhash.Hash, int32, error) {
	return noChainBackendBestHash, noChainBackendBestHeight, nil
}

// GetBlock returns an empty synthetic block for hash.
func (n *NoChainSource) GetBlock(hash *chainhash.Hash) (*wire.MsgBlock, error) {
	return &wire.MsgBlock{
		Header:       n.blockHeaderForHash(hash),
		Transactions: []*wire.MsgTx{},
	}, nil
}

// GetBlockHash returns GenesisHash at height 0 when configured and the static
// best hash otherwise.
func (n *NoChainSource) GetBlockHash(height int64) (*chainhash.Hash, error) {
	if height == 0 && n.GenesisHash != nil {
		genesis := *n.GenesisHash
		return &genesis, nil
	}

	return noChainBackendBestHash, nil
}

// GetBlockHeader returns a synthetic block header for hash.
func (n *NoChainSource) GetBlockHeader(
	hash *chainhash.Hash) (*wire.BlockHeader, error) {

	hdr := n.blockHeaderForHash(hash)
	return &hdr, nil
}

func (n *NoChainSource) IsCurrent() bool {
	return true
}

// GetCFilter returns errNotImplemented so wallet syncers fall back to full
// block fetching on nochainbackend nodes.
func (n *NoChainSource) GetCFilter(*chainhash.Hash,
	wire.FilterType) (*gcs.Filter, error) {

	return nil, errNotImplemented
}

func (n *NoChainSource) FilterBlocks(
	*chain.FilterBlocksRequest) (*chain.FilterBlocksResponse, error) {

	return nil, errNotImplemented
}

func (n *NoChainSource) BlockStamp() (*waddrmgr.BlockStamp, error) {
	return nil, errNotImplemented
}

func (n *NoChainSource) SendRawTransaction(*wire.MsgTx, bool) (*chainhash.Hash,
	error) {

	return nil, errNotImplemented
}

func (n *NoChainSource) Rescan(*chainhash.Hash, []address.Address,
	map[wire.OutPoint]address.Address) error {

	return nil
}

func (n *NoChainSource) NotifyReceived([]address.Address) error {
	return nil
}

// NotifySpent is a no-op outpoint watch registration for nochainbackend nodes.
func (n *NoChainSource) NotifySpent([]*wire.OutPoint) error {
	return nil
}

// WatchAddrsFromTip is a no-op live address watch registration for
// nochainbackend nodes.
func (n *NoChainSource) WatchAddrsFromTip(context.Context,
	[]address.Address) error {

	return nil
}

func (n *NoChainSource) NotifyBlocks() error {
	return nil
}

func (n *NoChainSource) Notifications() <-chan interface{} {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.notifChan
}

// noChainEventSub keeps the delivery channels and terminal result for one
// idle reader. Its source serializes retirement.
type noChainEventSub struct {
	source      *NoChainSource
	blockEvents chan chain.Event
	mempoolTxns chan *wtxmgr.TxRecord
	done        chan struct{}
	err         error
}

// Compile-time check that noChainEventSub satisfies chain.EventSubscription.
var _ chain.EventSubscription = (*noChainEventSub)(nil)

// BlockEvents returns the idle block-event channel.
func (s *noChainEventSub) BlockEvents() <-chan chain.Event {
	return s.blockEvents
}

// MempoolTxns returns the idle mempool-tx channel.
func (s *noChainEventSub) MempoolTxns() <-chan *wtxmgr.TxRecord {
	return s.mempoolTxns
}

// Done closes after retirement publishes the result and closes delivery.
func (s *noChainEventSub) Done() <-chan struct{} {
	return s.done
}

// Err reads the terminal result once Done publishes it to the reader.
func (s *noChainEventSub) Err() error {
	select {
	case <-s.done:
		return s.err
	default:
		return nil
	}
}

// Cancel retires the reader with the caller-cancellation result.
func (s *noChainEventSub) Cancel() {
	s.source.mu.Lock()
	defer s.source.mu.Unlock()

	s.source.retireEventSub(s, context.Canceled)
}

// retireEventSub closes delivery before publishing Done so readers can
// observe the first terminal result. The caller holds n.mu.
func (n *NoChainSource) retireEventSub(sub *noChainEventSub, err error) {
	select {
	case <-sub.done:
		return
	default:
	}

	if stop := n.eventSubs[sub]; stop != nil {
		stop()
	}
	delete(n.eventSubs, sub)

	sub.err = err
	close(sub.blockEvents)
	close(sub.mempoolTxns)
	close(sub.done)
}

// canRegisterWatch checks admission for a no-op watch on the static chain.
func (s *noChainEventSub) canRegisterWatch(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// Retirement publishes err before closing Done. The static source
	// stores no watches, so observing Done is enough to admit a call.
	select {
	case <-s.done:
		if s.err != nil {
			return s.err
		}

		return context.Canceled
	default:
		return nil
	}
}

// WatchAddrs accepts live address watch registrations as a no-op.
func (s *noChainEventSub) WatchAddrs(ctx context.Context,
	_ []address.Address) error {

	return s.canRegisterWatch(ctx)
}

// WatchOutputs accepts live outpoint watch registrations as a no-op.
func (s *noChainEventSub) WatchOutputs(ctx context.Context,
	_ []*wire.OutPoint) error {

	return s.canRegisterWatch(ctx)
}

// SubscribeChainEvents enrolls an idle reader until cancellation or source
// shutdown. The static tip supplies no live events.
func (n *NoChainSource) SubscribeChainEvents(
	ctx context.Context) chain.EventSubscription {

	sub := &noChainEventSub{
		source:      n,
		blockEvents: make(chan chain.Event),
		mempoolTxns: make(chan *wtxmgr.TxRecord),
		done:        make(chan struct{}),
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	// Reject retired contexts and stopped sources before enrolling a
	// callback that would otherwise have no live reader to own it.
	err := ctx.Err()
	if err != nil || n.eventStopped {
		n.retireEventSub(sub, err)

		return sub
	}

	if n.eventSubs == nil {
		n.eventSubs = make(map[*noChainEventSub]func() bool)
	}
	n.eventSubs[sub] = context.AfterFunc(ctx, func() {
		n.mu.Lock()
		defer n.mu.Unlock()

		n.retireEventSub(sub, ctx.Err())
	})

	return sub
}

func (n *NoChainSource) BackEnd() string {
	return noChainBackendName
}

func (n *NoChainSource) TestMempoolAccept([]*wire.MsgTx,
	float64) ([]*btcjson.TestMempoolAcceptResult, error) {

	return nil, nil
}

// SubmitPackage is a stub implementation of the chain.Interface method for
// NoChainSource; there is no chain backend, so it always returns
// errNotImplemented.
func (n *NoChainSource) SubmitPackage([]*wire.MsgTx,
	*float64) (*btcjson.SubmitPackageResult, error) {

	return nil, errNotImplemented
}

func (n *NoChainSource) MapRPCErr(err error) error {
	return err
}

// GetBlockHashes returns static hashes for each height in the inclusive range.
func (n *NoChainSource) GetBlockHashes(startHeight,
	endHeight int64) ([]chainhash.Hash, error) {

	if endHeight < startHeight {
		return nil, nil
	}

	hashes := make([]chainhash.Hash, 0, endHeight-startHeight+1)
	for h := startHeight; h <= endHeight; h++ {
		hash, err := n.GetBlockHash(h)
		if err != nil {
			return nil, err
		}
		hashes = append(hashes, *hash)
	}

	return hashes, nil
}

// GetCFilters returns errNotImplemented so wallet syncers fall back to full
// block fetching on nochainbackend nodes.
func (n *NoChainSource) GetCFilters([]chainhash.Hash,
	wire.FilterType) ([]*gcs.Filter, error) {

	return nil, errNotImplemented
}

// GetBlocks returns empty synthetic blocks for each requested hash.
func (n *NoChainSource) GetBlocks(
	hashes []chainhash.Hash) ([]*wire.MsgBlock, error) {

	blocks := make([]*wire.MsgBlock, len(hashes))
	for i := range hashes {
		blk, err := n.GetBlock(&hashes[i])
		if err != nil {
			return nil, err
		}
		blocks[i] = blk
	}

	return blocks, nil
}

// GetBlockHeaders returns synthetic headers for each requested hash.
func (n *NoChainSource) GetBlockHeaders(
	hashes []chainhash.Hash) ([]*wire.BlockHeader, error) {

	headers := make([]*wire.BlockHeader, len(hashes))
	for i := range hashes {
		hdr, err := n.GetBlockHeader(&hashes[i])
		if err != nil {
			return nil, err
		}
		headers[i] = hdr
	}

	return headers, nil
}

var _ chain.Interface = (*NoChainSource)(nil)
