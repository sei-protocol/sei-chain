package evmonlyapp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"maps"
	"math"
	"math/big"
	"runtime"
	"slices"
	"sync/atomic"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/common"
	ethcore "github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/sei-protocol/seilog"
	"go.opentelemetry.io/otel"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/upgrade"
	gigametrics "github.com/sei-protocol/sei-chain/giga/metrics"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	seidbmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var logger = seilog.NewLogger("tendermint", "internal", "evmonlyapp")

var evmOnlyBaseBalance = new(big.Int).Lsh(big.NewInt(1), 200)

// evmOnlyBalanceLimit is 2^256, the exclusive upper bound on total genesis
// balance.
var evmOnlyBalanceLimit = new(big.Int).Lsh(big.NewInt(1), 256)

type evmOnlyApplication struct {
	chainID     abevm.ChainID
	chainConfig *params.ChainConfig
	execution   gigaconfig.ExecutionConfig
	// minGasPrice is this node's floor on the effective gas price it admits a transaction at.
	minGasPrice *big.Int
	storage     *bootstrap.GigaStorageManager
	// epochRegistry is the epoch registry each executed block advances.
	epochRegistry *EpochRegistry
	// customPrecompiles are the native contracts every executor runs.
	customPrecompiles utils.Option[precompiles.Registry]
	// alloc, when set, funds the chain at its initial height, and every
	// other account starts empty. Without it, every account the store holds
	// nothing for has evmOnlyBaseBalance.
	alloc utils.Option[GenesisAlloc]
	// upgradeInfoPath is where a halt on a due upgrade plan writes
	// UpgradeInfoFileName.
	upgradeInfoPath utils.Option[string]
	executor        utils.Mutex[*utils.Option[*evmonly.Executor]]
	// Lock order: executor before cursor. FinalizeBlock holds executor while
	// the block's cursor encoder takes cursor, and waits on cursor for its turn
	// before taking executor.
	cursor utils.Watch[*evmOnlyCursorState]
	// settler publishes the executor to code that must not wait for
	// FinalizeBlock to release executor: readers of committed state, which
	// settle its in-flight block commit before opening a store view, and
	// FinalizeBlock preparing a block before its turn.
	settler utils.AtomicSend[utils.Option[*evmonly.Executor]]
	// settleFailureLogged is set once a committed-state reader has logged a
	// failed commit; the failure is latched, so it is logged once.
	settleFailureLogged atomic.Bool
	// finalizePhases times FinalizeBlock's stages around the executor. It is a
	// field so each application instance has its own last-phase clock.
	// FinalizeBlock is serialized by executor, so one timer is enough per app.
	finalizePhases *seidbmetrics.PhaseTimer
}

const (
	// finalizeMeterName is the OTel meter FinalizeBlock's phase timer records to,
	// as evmonly_finalize_phase_duration_seconds_total.
	finalizeMeterName = "evmonly_app"
	finalizeTimerName = "evmonly_finalize"

	finalizePhaseExecute = "execute"
)

// evmOnlyCursorState holds the latest finalized cursor and the cursor being finalized.
type evmOnlyCursorState struct {
	committed evmOnlyCursor
	pending   utils.Option[evmOnlyCursor]
	// started holds the hash of each block above committed whose FinalizeBlock
	// has started, so a block prepared before its turn knows its parent's hash.
	started map[atypes.RoadHeight]common.Hash
}

// newEVMOnlyCursorState returns the cursor state of an app that neither InitChain nor a stored
// cursor has set yet: its committed cursor schedules the genesis base fees.
func newEVMOnlyCursorState() *evmOnlyCursorState {
	return &evmOnlyCursorState{
		committed: evmOnlyCursor{baseFees: genesisBaseFees()},
		started:   map[atypes.RoadHeight]common.Hash{},
	}
}

var _ abapp.Application = (*evmOnlyApplication)(nil)

// NewEVMOnlyApplication returns the raw-Ethereum application Autobahn runs.
// Storage owns state, receipts and blocks; execution sizes the executor and
// prices admission; customPrecompiles are the native contracts the chain runs;
// alloc, when set, is the chain's genesis accounts. epochRegistry is the registry each block
// advances; it is opened from storage with OpenEpochRegistry.
// A block that halts on a due upgrade plan writes UpgradeInfoFileName under
// homeDir's data directory, when homeDir is set, and prints the halt line to
// stderr. A storage that already holds committed blocks resumes from its
// durable cursor, so Info reports the stored height and InitChain is refused.
func NewEVMOnlyApplication(
	chainID abevm.ChainID,
	storage *bootstrap.GigaStorageManager,
	epochRegistry *EpochRegistry,
	execution gigaconfig.ExecutionConfig,
	customPrecompiles utils.Option[precompiles.Registry],
	alloc utils.Option[GenesisAlloc],
	homeDir utils.Option[string],
) (abapp.Application, error) {
	if epochRegistry == nil {
		return nil, errors.New("EVM-only application requires an epoch registry")
	}
	if alloc, ok := alloc.Get(); ok {
		if alloc.InitialHeight == 0 || alloc.InitialHeight > math.MaxInt64 {
			return nil, fmt.Errorf("EVM-only genesis alloc initial height must be positive and fit in int64: %d", alloc.InitialHeight)
		}
		if !alloc.setsBalance() {
			return nil, errors.New("EVM-only genesis alloc funds no account")
		}
		if addr, ok := alloc.protocolAccount(); ok {
			return nil, fmt.Errorf("EVM-only genesis alloc sets protocol account %s", addr)
		}
		if err := alloc.checkBalanceSum(); err != nil {
			return nil, err
		}
	}
	chainConfig := *evmonly.DefaultChainConfig()
	chainConfig.ChainID = chainID.ToBig()
	a := &evmOnlyApplication{
		chainID:           chainID,
		chainConfig:       &chainConfig,
		execution:         execution,
		minGasPrice:       new(big.Int).SetUint64(execution.MinGasPrice),
		storage:           storage,
		epochRegistry:     epochRegistry,
		customPrecompiles: customPrecompiles,
		alloc:             alloc,
		upgradeInfoPath:   homeDir.Map(upgradeInfoPath),
		executor:          utils.NewMutex(new(utils.Option[*evmonly.Executor])),
		cursor:            utils.NewWatch(newEVMOnlyCursorState()),
		settler:           utils.NewAtomicSend(utils.None[*evmonly.Executor]()),
		finalizePhases:    seidbmetrics.NewPhaseTimer(otel.Meter(finalizeMeterName), finalizeTimerName),
	}
	cursor, err := loadEVMOnlyCursor(storage.StateDB().LiveStateDB())
	if err != nil {
		return nil, err
	}
	if cursor, ok := cursor.Get(); ok {
		if err := a.checkStartedWithAlloc(storage.StateDB().LiveStateDB()); err != nil {
			return nil, err
		}
		if err := a.checkStartedWithChainID(storage.StateDB().LiveStateDB()); err != nil {
			return nil, err
		}
		for executor := range a.executor.Lock() {
			// A chain without an alloc resumes past its initial height, so it has nothing to set up.
			a.installExecutor(executor, a.allocInitialHeight())
		}
		for state := range a.cursor.Lock() {
			state.committed = cursor
		}
	}
	return a, nil
}

// installExecutor creates the executor, setting up the chain at initialHeight when given, and
// publishes it to both the block serializer and the settler. Called with the executor lock held.
func (a *evmOnlyApplication) installExecutor(slot *utils.Option[*evmonly.Executor], initialHeight utils.Option[atypes.RoadHeight]) {
	executor := a.newExecutor(initialHeight)
	*slot = utils.Some(executor)
	a.settler.Store(utils.Some(executor))
}

// newExecutor returns an executor for the chain that sets up the genesis alloc and the protocol
// accounts at initialHeight, when given.
func (a *evmOnlyApplication) newExecutor(initialHeight utils.Option[atypes.RoadHeight]) *evmonly.Executor {
	opts := []evmonly.Option{
		evmonly.WithStorageManager(a.storage),
		evmonly.WithStoreIndependentBlockChangeSetEncoder(a.encodeCursorChangeSet),
	}
	if !a.alloc.IsPresent() {
		opts = append(opts, evmonly.WithMissingAccountState(evmOnlyFundedState{}))
	}
	if height, ok := initialHeight.Get(); ok {
		accounts := a.alloc.Map(func(g GenesisAlloc) map[common.Address]evmonly.GenesisAccount { return g.Accounts })
		// NewEVMOnlyApplication and InitChain refuse a height that is not positive.
		opts = append(opts, evmonly.WithGenesisAlloc(abevm.EvmHeight(height), accounts.Or(nil)))
	}
	return evmonly.NewExecutor(evmonly.Config{
		DisableGasPriceCheck:    true,
		ChainConfig:             a.chainConfig,
		OCCWorkers:              workersOrGOMAXPROCS(a.execution.OCCWorkers),
		ParseWorkers:            workersOrGOMAXPROCS(a.execution.ParseWorkers),
		EarlySpeculationWorkers: a.execution.EarlySpeculationWorkers,
		BlockResultPoolSize:     a.execution.BlockResultPoolSize,
		CustomPrecompiles:       a.customPrecompiles.Or(nil),
	}, opts...)
}

// encodeCursorChangeSet chains the block into the app hash and stages the
// resulting cursor as pending, returning it as the write committed with
// the block's state. The epoch registry row is written with it when the block
// is the initial road or closes an epoch. The block's base fee update follows
// the params in execState, the state the block executed against.
func (a *evmOnlyApplication) encodeCursorChangeSet(
	block evmonly.BlockContext,
	execState evmonly.StateReader,
	result *evmonly.BlockResult,
	after func() precompiles.State,
) ([]gigatypes.MiscChange, error) {
	baseFeeRules := evmOnlyBaseFeeRules(execState)
	for state := range a.cursor.Lock() {
		height := state.committed.roadHeight + 1
		roadHash, ok := state.started[height]
		if !ok {
			return nil, fmt.Errorf("EVM-only RoadBlock %d has not started", height)
		}
		if block.RoadHeight != height || block.Number <= state.committed.evmHeight {
			return nil, fmt.Errorf("invalid EVM-only cursor advance to road %d, EVM block %d", block.RoadHeight, block.Number)
		}
		baseFee := state.committed.baseFees[1]
		if block.BaseFee.Cmp(baseFee.ToBig()) != 0 {
			return nil, fmt.Errorf("EVM-only block %d executed at base fee %v, not its scheduled %s", height, block.BaseFee, &baseFee)
		}
		epochChanges, err := a.epochRegistry.Changes(height, func() (map[atypes.PublicKey]uint64, error) {
			return stakingWeights(after())
		})
		if err != nil {
			return nil, err
		}
		appHash, err := hashEVMOnlyResult(state.committed.appHash, height, roadHash, &baseFee, result)
		if err != nil {
			return nil, err
		}
		// Adjust fees once per road using the mean gas used per chunk.
		gasPerChunk := result.GasUsed / uint64(block.Number-state.committed.evmHeight)
		next := evmOnlyCursor{
			roadHeight: height,
			evmHeight:  block.Number,
			appHash:    appHash,
			evmHash:    block.BlockHash,
			unixNano:   block.UnixNano,
			prevRandao: block.PrevRandao,
			gasLimit:   block.GasLimit,
			baseFees:   state.committed.nextBaseFees(baseFeeRules, gasPerChunk, block.GasLimit),
		}
		state.pending = utils.Some(next)
		changes := append([]gigatypes.MiscChange{next.miscChange(), a.chainIDMiscChange()}, epochChanges...)
		if alloc, ok := a.alloc.Get(); ok && height == alloc.InitialHeight {
			changes = append(changes, alloc.miscChange())
		}
		return changes, nil
	}
	panic("unreachable")
}

func (a *evmOnlyApplication) InitChain(req abapp.InitConfig) error {
	initialHeight, ok := utils.SafeCast[int64](req.InitialHeight)
	if !ok || initialHeight <= 0 {
		return fmt.Errorf("EVM-only initial height must be positive and fit in int64: %d", req.InitialHeight)
	}
	gasLimit := req.GasLimit
	if gasLimit == 0 || gasLimit > math.MaxInt64 {
		return fmt.Errorf("EVM-only gas limit must be positive and fit in int64: %d", gasLimit)
	}
	if alloc, ok := a.alloc.Get(); ok && alloc.InitialHeight != req.InitialHeight {
		return fmt.Errorf("EVM-only genesis alloc is for initial height %d, not %d", alloc.InitialHeight, req.InitialHeight)
	}
	for executor := range a.executor.Lock() {
		if executor.IsPresent() {
			return fmt.Errorf("EVM-only application already initialized")
		}
		if err := a.seedInitialStateVersion(initialHeight); err != nil {
			return err
		}
		a.installExecutor(executor, utils.Some(req.InitialHeight))
		for state := range a.cursor.Lock() {
			state.committed = evmOnlyCursor{
				roadHeight: req.InitialHeight - 1,
				evmHeight:  abevm.EvmHeight(initialHeight - 1), //nolint:gosec // G115: initialHeight is positive.
				gasLimit:   gasLimit,
				baseFees:   genesisBaseFees(),
			}
		}
		return nil
	}
	panic("unreachable")
}

// seedInitialStateVersion moves an empty state store to the version preceding
// initialHeight. A store already seeded there is accepted, since a crash
// between InitChain and the first block leaves it that way; a store holding
// any block is refused.
func (a *evmOnlyApplication) seedInitialStateVersion(initialHeight int64) error {
	stateStore := a.storage.StateDB().LiveStateDB()
	latest := stateStore.Version()
	switch {
	case latest == initialHeight-1:
		return nil
	case latest != 0:
		return fmt.Errorf("EVM-only state is already at height %d before InitChain", latest)
	}
	if err := stateStore.SetInitialVersion(initialHeight); err != nil {
		return fmt.Errorf("seed EVM-only initial state version %d: %w", initialHeight, err)
	}
	return nil
}

func (a *evmOnlyApplication) Info() *abapp.ResponseInfo {
	for state := range a.cursor.Lock() {
		return &abapp.ResponseInfo{
			LastBlockHeight:  state.committed.roadHeight,
			LastBlockAppHash: append([]byte(nil), state.committed.appHash[:]...),
		}
	}
	panic("unreachable")
}

func (a *evmOnlyApplication) LastBlockHeight() atypes.RoadHeight {
	for state := range a.cursor.Lock() {
		return state.committed.roadHeight
	}
	panic("unreachable")
}

// EvmBlockNumber returns the receipt-indexed EVM block head and its updates.
func (a *evmOnlyApplication) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	if store := a.storage.ReceiptDB(); store != nil {
		return store.Head()
	}
	head := utils.NewAtomicSend[abevm.EvmHeight](0)
	return head.Subscribe()
}

// EvmGasLimit returns the gas limit of the most recently committed block.
// This application never changes it after InitChain, so it is also the gas
// limit of every earlier committed block.
func (a *evmOnlyApplication) EvmGasLimit() uint64 {
	for state := range a.cursor.Lock() {
		return state.committed.gasLimit
	}
	panic("unreachable")
}

func (a *evmOnlyApplication) CheckTx(tx abevm.EvmTx) (abapp.CheckTxResp, error) {
	// TODO(evmonly-production): close the gap between admission and block validity
	// before accepting arbitrary traffic; this test app assumes executable load-test transactions.
	if err := a.checkAdmissionPolicy(tx); err != nil {
		return abapp.CheckTxResp{}, err
	}
	if err := a.checkTxLimits(tx.Transaction()); err != nil {
		return abapp.CheckTxResp{}, err
	}
	if tx.Gas() > math.MaxInt64 {
		return abapp.CheckTxResp{}, errors.New("transaction gas limit exceeds int64")
	}
	view := a.storage.StateDB().OpenView()
	defer view.Close()
	if err := a.checkStatelessRules(view, tx); err != nil {
		return abapp.CheckTxResp{}, err
	}
	if err := a.checkGasCoversIntrinsic(tx.Transaction(), tx.Sender()); err != nil {
		return abapp.CheckTxResp{}, err
	}
	if err := a.checkSenderCanPay(view, tx.Transaction(), tx.Sender()); err != nil {
		return abapp.CheckTxResp{}, err
	}
	return abapp.CheckTxResp{
		GasEstimated:   tx.Gas(),
		CommittedNonce: view.GetNonce(evmOnlyStoreAddress(tx.Sender())),
	}, nil
}

// checkTxLimits refuses tx when its gas limit exceeds the EIP-7825 cap or its initcode exceeds the
// committed block's size limit.
func (a *evmOnlyApplication) checkTxLimits(tx *ethtypes.Transaction) error {
	// Gated on Osaka being scheduled rather than active: a tx admitted before
	// the fork can land in a block after it, where the executor refuses it.
	if a.chainConfig.OsakaTime != nil && tx.Gas() > params.MaxTxGas {
		return fmt.Errorf("%w (cap: %d, tx: %d)", ethcore.ErrGasLimitTooHigh, params.MaxTxGas, tx.Gas())
	}
	if tx.To() == nil {
		// The committed block's rules, not the next block's: a limit a fork raises
		// stays at its old value until a block past the fork commits, so an admitted
		// transaction is valid in the next block on either side of it.
		rules := a.committedRules()
		if err := vm.CheckMaxInitCodeSize(&rules, uint64(len(tx.Data()))); err != nil {
			return err
		}
	}
	return nil
}

// checkStatelessRules refuses tx when execution in the next block would reject it before charging
// gas or advancing the nonce, judged against the committed state.
func (a *evmOnlyApplication) checkStatelessRules(view gigatypes.StateView, tx abevm.EvmTx) error {
	// Admitting such a tx lets the same bytes be included repeatedly without payment.
	return evmonly.CheckStatelessRules(view, a.chainConfig, a.nextBlockContext(), tx)
}

// checkGasCoversIntrinsic refuses tx when its gas limit is below the intrinsic gas, or the EIP-7623
// calldata floor, that the next block charges it before execution.
func (a *evmOnlyApplication) checkGasCoversIntrinsic(tx *ethtypes.Transaction, sender common.Address) error {
	value, overflow := uint256.FromBig(tx.Value())
	if overflow {
		return errors.New("ethereum transaction value exceeds 256 bits")
	}
	rules := a.nextBlockRules()
	intrinsic, err := ethcore.IntrinsicGas(tx.Data(), tx.AccessList(), tx.SetCodeAuthorizations(), sender, tx.To(), value, rules)
	if err != nil {
		return err
	}
	if tx.Gas() < intrinsic {
		return fmt.Errorf("%w: have %d, want %d", ethcore.ErrIntrinsicGas, tx.Gas(), intrinsic)
	}
	if !rules.IsPrague {
		return nil
	}
	floor, err := ethcore.FloorDataGas(rules, sender, tx.To(), value, tx.Data(), tx.AccessList())
	if err != nil {
		return err
	}
	if tx.Gas() < floor {
		return fmt.Errorf("%w: have %d, want %d", ethcore.ErrFloorDataGas, tx.Gas(), floor)
	}
	return nil
}

// nextBlockRules returns the fork rules of the block after the committed one, at the committed
// block's time.
func (a *evmOnlyApplication) nextBlockRules() params.Rules {
	next := a.nextBlockContext()
	// Every block's context sets PrevRandao, so the executor always runs post-merge rules.
	return a.chainConfig.Rules(new(big.Int).SetUint64(uint64(next.Number)), true, next.Unix())
}

// nextBlockContext returns the context of the block after the committed one, at the committed
// block's time and gas limit and the base fee CheckTx prices against.
func (a *evmOnlyApplication) nextBlockContext() evmonly.BlockContext {
	for state := range a.cursor.Lock() {
		number := state.committed.evmHeight + 1
		header := abevm.EvmBlockHeader{
			Height:     number,
			Timestamp:  state.committed.unixNano,
			GasLimit:   state.committed.gasLimit,
			BaseFee:    state.committed.highestScheduledBaseFee(),
			ParentHash: state.committed.evmHash,
		}
		block := a.blockContext(header, common.Hash{})
		block.PrevRandao = state.committed.prevRandao
		return block
	}
	panic("unreachable")
}

// checkSenderCanPay refuses tx when sender's committed balance does not cover its gas limit at its fee
// cap plus its value. Before the alloc's block commits, a sender holds its alloc.
func (a *evmOnlyApplication) checkSenderCanPay(view gigatypes.StateView, tx *ethtypes.Transaction, sender common.Address) error {
	cost, overflow := uint256.FromBig(tx.Cost())
	if overflow {
		return errors.New("ethereum transaction cost exceeds 256 bits")
	}
	balance := a.admissionBalance(view, sender)
	if balance.Lt(cost) {
		return fmt.Errorf("insufficient funds for gas * price + value: address %s have %s want %s", sender, balance.Dec(), cost.Dec())
	}
	return nil
}

// admissionBalance returns sender's balance in view, or its alloc before the alloc's block commits.
func (a *evmOnlyApplication) admissionBalance(view gigatypes.StateView, sender common.Address) uint256.Int {
	if alloc, ok := a.alloc.Get(); ok && view.RoadHeight() < alloc.InitialHeight {
		if account, ok := alloc.Accounts[sender]; ok && account.Balance != nil {
			return *account.Balance
		}
		return uint256.Int{}
	}
	return a.balance(view, sender)
}

func (a *evmOnlyApplication) checkAdmissionPolicy(tx abevm.EvmTx) error {
	// The effective price at baseFee, not tx.GasPrice(), which is a dynamic-fee tx's fee cap. It
	// is below baseFee exactly when the fee cap is, so a transaction no block at the scheduled
	// heights could execute is refused too.
	baseFee := a.admissionBaseFee()
	minGasPrice := a.admissionMinGasPrice(baseFee)
	if evmonly.EffectiveGasPrice(tx.Transaction(), baseFee).Cmp(minGasPrice) < 0 {
		return fmt.Errorf("insufficient fee: effective gas price is below %s", minGasPrice)
	}
	return nil
}

// committedRules returns the fork rules of the most recently committed block.
func (a *evmOnlyApplication) committedRules() params.Rules {
	for state := range a.cursor.Lock() {
		return a.chainConfig.Rules(new(big.Int).SetUint64(uint64(state.committed.evmHeight)), true, state.committed.unixNano.Unix())
	}
	panic("unreachable")
}

func evmOnlyStoreAddress(address common.Address) gigatypes.Address {
	var storeAddress gigatypes.Address
	copy(storeAddress[:], address[:])
	return storeAddress
}

// AwaitCommits blocks until every block this application has finalized is in
// its store, and reports the first commit that failed.
func (a *evmOnlyApplication) AwaitCommits() error {
	executor, ok := a.settler.Load().Get()
	if !ok {
		return nil
	}
	return executor.AwaitCommits()
}

// openSettledView opens a store view that holds every block finalized so far.
// A failed commit is logged once rather than returned: the view is still a
// consistent version, and the failure halts the node through the next
// FinalizeBlock.
func (a *evmOnlyApplication) openSettledView() gigatypes.StateView {
	if err := a.AwaitCommits(); err != nil && !a.settleFailureLogged.Swap(true) {
		logger.Error("EVM-only block commit failed; serving the last committed state", "err", err)
	}
	return a.storage.StateDB().OpenView()
}

func (a *evmOnlyApplication) EvmNonce(address common.Address) uint64 {
	snapshot := a.openSettledView()
	defer snapshot.Close()
	return snapshot.GetNonce(evmOnlyStoreAddress(address))
}

// EvmCommittedNonce returns address's nonce in the last committed state, without waiting for the
// commit in flight, so it can trail EvmNonce by the most recently finalized block.
func (a *evmOnlyApplication) EvmCommittedNonce(address common.Address) uint64 {
	snapshot := a.storage.StateDB().OpenView()
	defer snapshot.Close()
	return snapshot.GetNonce(evmOnlyStoreAddress(address))
}

func (a *evmOnlyApplication) EvmBalance(address common.Address) uint256.Int {
	snapshot := a.openSettledView()
	defer snapshot.Close()
	return a.balance(snapshot, address)
}

// balance reads address's balance from view. Without a genesis alloc, an account view holds no state
// for has evmOnlyBaseBalance.
func (a *evmOnlyApplication) balance(view gigatypes.StateView, address common.Address) uint256.Int {
	if !a.alloc.IsPresent() && !view.AccountExists(evmOnlyStoreAddress(address)) {
		return *uint256.MustFromBig(evmOnlyBaseBalance)
	}
	balance := view.GetBalance(evmOnlyStoreAddress(address))
	return *new(uint256.Int).SetBytes(balance[:])
}

// evmStateAt opens the committed EVM state after height: the settled view when it stands at height,
// and the state store's history otherwise. It fails with abevm.ErrPruned when neither holds that height.
func (a *evmOnlyApplication) evmStateAt(height abevm.EvmHeight) (gigatypes.StateView, error) {
	road, err := a.stateVersionAt(height)
	if err != nil {
		return nil, err
	}
	if road > math.MaxInt64 {
		return nil, abevm.ErrPruned
	}
	// The newest block is read from the settled view, since the state store applies blocks behind it.
	view := a.openSettledView()
	if view.RoadHeight() == road {
		return view, nil
	}
	view.Close()
	view, ok := a.storage.StateDB().OpenViewAt(road)
	if !ok {
		return nil, fmt.Errorf("the EVM state after block %d is not held by this node: %w", height, abevm.ErrPruned)
	}
	return view, nil
}

// stateVersionAt resolves the state version of an EVM block at a RoadBlock boundary.
func (a *evmOnlyApplication) stateVersionAt(height abevm.EvmHeight) (atypes.RoadHeight, error) {
	var committed evmOnlyCursor
	for state := range a.cursor.Lock() {
		committed = state.committed
	}
	if height == committed.evmHeight {
		return committed.roadHeight, nil
	}
	if store := a.storage.ReceiptDB(); store != nil {
		found, err := store.GetBlockMetadata(context.Background(), height)
		if err != nil {
			return 0, err
		}
		if block, ok := found.Get(); ok {
			if block.MoreInRoadBlock || block.RoadHeight > committed.roadHeight {
				return 0, fmt.Errorf("EVM block %d has no committed RoadBlock state version: %w", height, abevm.ErrPruned)
			}
			return block.RoadHeight, nil
		}
	}
	if committed.evmHeight == abevm.EvmHeight(committed.roadHeight) {
		return atypes.RoadHeight(height), nil
	}
	return 0, fmt.Errorf("no RoadBlock metadata for EVM block %d: %w", height, abevm.ErrPruned)
}

// EvmNonceAt returns address's nonce in the committed EVM state after height, from the archive when this
// node no longer holds height.
func (a *evmOnlyApplication) EvmNonceAt(address common.Address, height abevm.EvmHeight) (uint64, error) {
	nonce, err := a.localNonceAt(address, height)
	if !a.archiveServes(err) {
		return nonce, err
	}
	account, newest, err := a.storage.ArchiveReader().AccountAt(context.Background(), evmOnlyStoreAddress(address), height)
	if errors.Is(err, archive.ErrUnchanged) {
		// The account holds after height what it holds after the archive's newest block.
		nonce, err := a.localNonceAt(address, newest)
		return nonce, unchangedError(height, err)
	}
	if err != nil {
		return 0, archiveError(height, err)
	}
	return account.Nonce, nil
}

// localNonceAt returns address's nonce in the committed EVM state after height that this node holds.
func (a *evmOnlyApplication) localNonceAt(address common.Address, height abevm.EvmHeight) (uint64, error) {
	view, err := a.evmStateAt(height)
	if err != nil {
		return 0, err
	}
	defer view.Close()
	return view.GetNonce(evmOnlyStoreAddress(address)), nil
}

// EvmBalanceAt returns address's balance in the committed EVM state after height, from the archive when
// this node no longer holds height.
func (a *evmOnlyApplication) EvmBalanceAt(address common.Address, height abevm.EvmHeight) (uint256.Int, error) {
	balance, err := a.localBalanceAt(address, height)
	if !a.archiveServes(err) {
		return balance, err
	}
	account, newest, err := a.storage.ArchiveReader().AccountAt(context.Background(), evmOnlyStoreAddress(address), height)
	if errors.Is(err, archive.ErrUnchanged) {
		// The account holds after height what it holds after the archive's newest block.
		balance, err := a.localBalanceAt(address, newest)
		return balance, unchangedError(height, err)
	}
	if err != nil {
		return uint256.Int{}, archiveError(height, err)
	}
	return *new(uint256.Int).SetBytes(account.Balance[:]), nil
}

// localBalanceAt returns address's balance in the committed EVM state after height that this node holds.
func (a *evmOnlyApplication) localBalanceAt(address common.Address, height abevm.EvmHeight) (uint256.Int, error) {
	view, err := a.evmStateAt(height)
	if err != nil {
		return uint256.Int{}, err
	}
	defer view.Close()
	return a.balance(view, address), nil
}

// EvmCodeAt returns the contract code at address in the committed EVM state after height, or nil when
// the account held none, from the archive when this node no longer holds height.
func (a *evmOnlyApplication) EvmCodeAt(address common.Address, height abevm.EvmHeight) ([]byte, error) {
	code, err := a.localCodeAt(address, height)
	if !a.archiveServes(err) {
		return code, err
	}
	account, newest, err := a.storage.ArchiveReader().AccountAt(context.Background(), evmOnlyStoreAddress(address), height)
	if errors.Is(err, archive.ErrUnchanged) {
		// The account holds after height what it holds after the archive's newest block.
		code, err := a.localCodeAt(address, newest)
		return code, unchangedError(height, err)
	}
	if err != nil {
		return nil, archiveError(height, err)
	}
	if account.CodeHash == gigatypes.EmptyCodeHash {
		return nil, nil
	}
	code, err = a.storage.ArchiveReader().Code(context.Background(), account.CodeHash)
	if err != nil {
		return nil, fmt.Errorf("read the code of %s after block %d from the archive: %w", address, height, err)
	}
	return code, nil
}

// localCodeAt returns the contract code at address in the committed EVM state after height that this node
// holds, or nil when the account held none.
func (a *evmOnlyApplication) localCodeAt(address common.Address, height abevm.EvmHeight) ([]byte, error) {
	view, err := a.evmStateAt(height)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	return slices.Clone(view.GetCode(evmOnlyStoreAddress(address))), nil
}

// EvmStorageAt returns the value at key in address's storage in the committed EVM state after height,
// or the zero hash when the slot was unset, from the archive when this node no longer holds height.
func (a *evmOnlyApplication) EvmStorageAt(address common.Address, key common.Hash, height abevm.EvmHeight) (common.Hash, error) {
	value, err := a.localStorageAt(address, key, height)
	if !a.archiveServes(err) {
		return value, err
	}
	value, newest, err := a.storage.ArchiveReader().StorageAt(context.Background(), evmOnlyStoreAddress(address), key, height)
	if errors.Is(err, archive.ErrUnchanged) {
		// The slot holds after height what it holds after the archive's newest block.
		value, err := a.localStorageAt(address, key, newest)
		return value, unchangedError(height, err)
	}
	if err != nil {
		return common.Hash{}, archiveError(height, err)
	}
	return value, nil
}

// localStorageAt returns the value at key in address's storage in the committed EVM state after height that
// this node holds, or the zero hash when the slot was unset.
func (a *evmOnlyApplication) localStorageAt(address common.Address, key common.Hash, height abevm.EvmHeight) (common.Hash, error) {
	view, err := a.evmStateAt(height)
	if err != nil {
		return common.Hash{}, err
	}
	defer view.Close()
	return view.GetStorage(evmOnlyStoreAddress(address), key), nil
}

// archiveServes reports whether the archive serves a state read that failed on this node with err: an
// archive is configured, the chain has a genesis alloc, and this node no longer holds the height read.
func (a *evmOnlyApplication) archiveServes(err error) bool {
	// Without a genesis alloc, an account the store holds nothing for has a balance the archive does not
	// record, so the archive's accounts can differ from this node's.
	return a.storage.ArchiveReader() != nil && a.alloc.IsPresent() && errors.Is(err, abevm.ErrPruned)
}

// archiveError returns err, from reading the state after height from the archive, as callers see it.
func archiveError(height abevm.EvmHeight, err error) error {
	if errors.Is(err, archive.ErrNotFound) {
		return heldNeither(height, abevm.ErrPruned)
	}
	return fmt.Errorf("read the EVM state after block %d from the archive: %w", height, err)
}

// unchangedError returns err, from reading this node's state after the archive's newest block for the state
// after height, as callers see it.
func unchangedError(height abevm.EvmHeight, err error) error {
	if err == nil {
		return nil
	}
	return heldNeither(height, err)
}

// heldNeither returns the error for the state after height, which neither this node nor the archive holds,
// with cause.
func heldNeither(height abevm.EvmHeight, cause error) error {
	return fmt.Errorf("the EVM state after block %d is held neither by this node nor by the archive: %w", height, cause)
}

// EvmMinGasPrice returns the minimum effective gas price this application admits a transaction
// at. Admission and eth_gasPrice's suggestion both price against it, so they cannot diverge.
func (a *evmOnlyApplication) EvmMinGasPrice() *big.Int {
	return a.admissionMinGasPrice(a.admissionBaseFee())
}

// admissionBaseFee returns the highest base fee set for the blocks after the committed one.
// CheckTx prices against it, so a transaction it admits is eligible at each of those heights.
func (a *evmOnlyApplication) admissionBaseFee() *big.Int {
	for state := range a.cursor.Lock() {
		fee := state.committed.highestScheduledBaseFee()
		return fee.ToBig()
	}
	panic("unreachable")
}

// admissionMinGasPrice returns the minimum effective gas price CheckTx admits a transaction at
// when it prices against baseFee: this node's floor, or baseFee when that is higher.
func (a *evmOnlyApplication) admissionMinGasPrice(baseFee *big.Int) *big.Int {
	if baseFee.Cmp(a.minGasPrice) > 0 {
		return new(big.Int).Set(baseFee)
	}
	return new(big.Int).Set(a.minGasPrice)
}

// workersOrGOMAXPROCS returns n, or GOMAXPROCS when n is 0.
func workersOrGOMAXPROCS(n int) int {
	if n == 0 {
		return runtime.GOMAXPROCS(0)
	}
	return n
}

// EvmCode returns the contract code at address in the most recently committed
// EVM state, or nil when the account holds none.
func (a *evmOnlyApplication) EvmCode(address common.Address) []byte {
	snapshot := a.openSettledView()
	defer snapshot.Close()
	return slices.Clone(snapshot.GetCode(evmOnlyStoreAddress(address)))
}

// EvmStorage returns the value at key in address's storage in the most
// recently committed EVM state, or the zero hash when the slot is unset.
func (a *evmOnlyApplication) EvmStorage(address common.Address, key common.Hash) common.Hash {
	snapshot := a.openSettledView()
	defer snapshot.Close()
	return snapshot.GetStorage(evmOnlyStoreAddress(address), key)
}

func (a *evmOnlyApplication) EvmChainID() abevm.ChainID {
	return a.chainID
}

// EvmChainConfig returns the EVM chain configuration this node executes against.
func (a *evmOnlyApplication) EvmChainConfig() *params.ChainConfig {
	return a.chainConfig
}

// EvmBaseFee returns the base fee the most recently committed block ran at.
func (a *evmOnlyApplication) EvmBaseFee() *big.Int {
	for state := range a.cursor.Lock() {
		fee := state.committed.baseFee()
		return fee.ToBig()
	}
	panic("unreachable")
}

// EvmNextBaseFee returns the base fee the block after the most recently committed one runs at.
func (a *evmOnlyApplication) EvmNextBaseFee() *big.Int {
	for state := range a.cursor.Lock() {
		fee := state.committed.nextBaseFee()
		return fee.ToBig()
	}
	panic("unreachable")
}

// scheduledBaseFee returns the base fee the latest finalized block's cursor sets for the block at
// height, or the nearest one it sets when it sets none for height.
func (a *evmOnlyApplication) scheduledBaseFee(height atypes.RoadHeight) uint256.Int {
	for state := range a.cursor.Lock() {
		return state.committed.scheduledBaseFee(height)
	}
	panic("unreachable")
}

// blockContext returns the context this application executes a block at. Its coinbase is
// evmonly.FeeCollectorAddress and its blob base fee is zero.
func (a *evmOnlyApplication) blockContext(header abevm.EvmBlockHeader, blockHash common.Hash) evmonly.BlockContext {
	return evmonly.BlockContext{
		Number:      header.Height,
		UnixNano:    header.Timestamp,
		GasLimit:    header.GasLimit,
		ChainID:     utils.Some(a.chainID),
		Coinbase:    evmonly.FeeCollectorAddress,
		BaseFee:     header.BaseFee.ToBig(),
		BlobBaseFee: new(big.Int),
		ParentHash:  header.ParentHash,
		BlockHash:   blockHash,
		PrevRandao:  header.PrevRandao(),
	}
}

// currentExecutionContext returns the executor and block context for a
// read-only EVM execution against the most recently committed state. action
// names the caller for its error messages, e.g. "call" or "gas estimate".
func (a *evmOnlyApplication) currentExecutionContext(action string) (*evmonly.Executor, evmonly.BlockContext, error) {
	for exec := range a.executor.Lock() {
		executor, ok := exec.Get()
		if !ok {
			return nil, evmonly.BlockContext{}, fmt.Errorf("EVM-only %s attempted before InitChain", action)
		}
		blockCtx, err := a.committedBlockContext(action)
		if err != nil {
			return nil, evmonly.BlockContext{}, err
		}
		// The committed block's state may still be landing. Holding executor keeps
		// the next block from starting, so once settled the store is at blockCtx.Number.
		if err := executor.AwaitCommits(); err != nil {
			return nil, evmonly.BlockContext{}, err
		}
		// Executor opens its own state snapshot later, outside this lock, so a
		// commit landing in between can pair this BlockContext with a newer one.
		return executor, blockCtx, nil
	}
	panic("unreachable")
}

// committedBlockContext returns the block context of the latest finalized block, and
// refuses while finalization is incomplete. action names the caller for
// its error messages.
func (a *evmOnlyApplication) committedBlockContext(action string) (evmonly.BlockContext, error) {
	for state := range a.cursor.Lock() {
		if state.pending.IsPresent() {
			// A staged cursor has not been published with its block context yet.
			return evmonly.BlockContext{}, fmt.Errorf("EVM-only %s attempted while block finalization is incomplete", action)
		}
		number := state.committed.evmHeight
		// ParentHash is left zero.
		header := abevm.EvmBlockHeader{
			Height:    number,
			Timestamp: state.committed.unixNano,
			GasLimit:  state.committed.gasLimit,
			BaseFee:   state.committed.baseFee(),
		}
		block := a.blockContext(header, state.committed.evmHash)
		block.PrevRandao = state.committed.prevRandao
		return block, nil
	}
	panic("unreachable")
}

// EvmCall executes msg as a read-only call against the most recently
// committed EVM state, with overrides applied, and returns the execution result.
func (a *evmOnlyApplication) EvmCall(ctx context.Context, msg *ethcore.Message, overrides abevm.CallOverrides) (*ethcore.ExecutionResult, error) {
	executor, blockCtx, err := a.currentExecutionContext("call")
	if err != nil {
		return nil, err
	}
	view, err := executor.OpenCurrentView(ctx, blockCtx)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	return executor.CallAt(ctx, view, blockCtx, msg, overrides)
}

// EvmEstimateGas returns the lowest gas limit that lets msg execute
// successfully against the most recently committed EVM state, with overrides
// applied. Like EvmCall it creates no transaction and persists no state change.
func (a *evmOnlyApplication) EvmEstimateGas(ctx context.Context, msg *ethcore.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	executor, blockCtx, err := a.currentExecutionContext("gas estimate")
	if err != nil {
		return 0, nil, err
	}
	view, err := executor.OpenCurrentView(ctx, blockCtx)
	if err != nil {
		return 0, nil, err
	}
	defer view.Close()
	return executor.EstimateGasAt(ctx, view, blockCtx, msg, gasCap, overrides)
}

// EvmCallAt executes msg against the committed state after block, with overrides applied.
func (a *evmOnlyApplication) EvmCallAt(ctx context.Context, msg *ethcore.Message, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (_ *ethcore.ExecutionResult, err error) {
	executor, view, blockCtx, err := a.pastExecutionContext("call", block)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	defer recoverPastExecution(view, "call", &err)
	return executor.CallAt(ctx, view, blockCtx, msg, overrides)
}

// EvmEstimateGasAt returns the lowest gas limit that lets msg execute successfully against the
// committed EVM state after block, in the context that block executed at, with overrides
// applied.
func (a *evmOnlyApplication) EvmEstimateGasAt(ctx context.Context, msg *ethcore.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (_ uint64, _ []byte, err error) {
	executor, view, blockCtx, err := a.pastExecutionContext("gas estimate", block)
	if err != nil {
		return 0, nil, err
	}
	defer view.Close()
	defer recoverPastExecution(view, "gas estimate", &err)
	return executor.EstimateGasAt(ctx, view, blockCtx, msg, gasCap, overrides)
}

// pastExecutionContext returns the executor, the committed EVM state after block, which the
// caller must close, and the context that block executed at, for a read-only execution. action names
// the caller for its error messages.
func (a *evmOnlyApplication) pastExecutionContext(action string, block abevm.EvmBlockHeader) (*evmonly.Executor, gigatypes.StateView, evmonly.BlockContext, error) {
	executor, err := a.loadedExecutor(action)
	if err != nil {
		return nil, nil, evmonly.BlockContext{}, err
	}
	number, err := blockNumber(block)
	if err != nil {
		return nil, nil, evmonly.BlockContext{}, err
	}
	blockCtx := a.traceBlockContext(number, block)
	view, err := a.evmStateAt(number)
	if err != nil {
		return nil, nil, evmonly.BlockContext{}, err
	}
	return executor, view, blockCtx, nil
}

// recoverPastExecution turns a panic of a read-only execution against view, such as a read of a height
// pruned during it, into *err. It must be deferred.
func recoverPastExecution(view gigatypes.StateView, action string, err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("EVM-only %s against the state after block %d: %v", action, view.GetBlockHeight(), r)
	}
}

// EvmEstimateGasAfterCalls returns what EvmEstimateGas returns for msg against the most recently
// committed EVM state with overrides and then calls applied to it first, in order.
func (a *evmOnlyApplication) EvmEstimateGasAfterCalls(ctx context.Context, calls []*ethcore.Message, msg *ethcore.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	executor, blockCtx, err := a.currentExecutionContext("gas estimate")
	if err != nil {
		return 0, nil, err
	}
	view, err := executor.OpenCurrentView(ctx, blockCtx)
	if err != nil {
		return 0, nil, err
	}
	defer view.Close()
	return executor.EstimateGasAfterCallsAt(ctx, view, blockCtx, calls, msg, gasCap, overrides)
}

// EvmEstimateGasAfterCallsAt estimates msg after applying overrides and calls to the state after block.
func (a *evmOnlyApplication) EvmEstimateGasAfterCallsAt(ctx context.Context, calls []*ethcore.Message, msg *ethcore.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (_ uint64, _ []byte, err error) {
	executor, view, blockCtx, err := a.pastExecutionContext("gas estimate", block)
	if err != nil {
		return 0, nil, err
	}
	defer view.Close()
	defer recoverPastExecution(view, "gas estimate", &err)
	return executor.EstimateGasAfterCallsAt(ctx, view, blockCtx, calls, msg, gasCap, overrides)
}

// EvmCreateAccessList returns the access list msg touches when executed against the most recently
// committed EVM state, and the result of executing msg with that list.
func (a *evmOnlyApplication) EvmCreateAccessList(ctx context.Context, msg *ethcore.Message) (ethtypes.AccessList, *ethcore.ExecutionResult, error) {
	executor, blockCtx, err := a.currentExecutionContext("access list")
	if err != nil {
		return nil, nil, err
	}
	return executor.CreateAccessList(ctx, blockCtx, msg)
}

// EvmCreateAccessListAt returns the access list msg touches when executed against the committed EVM
// state after block, in the context that block executed at, and the result of executing
// msg with that list.
func (a *evmOnlyApplication) EvmCreateAccessListAt(ctx context.Context, msg *ethcore.Message, block abevm.EvmBlockHeader) (_ ethtypes.AccessList, _ *ethcore.ExecutionResult, err error) {
	executor, view, blockCtx, err := a.pastExecutionContext("access list", block)
	if err != nil {
		return nil, nil, err
	}
	defer view.Close()
	defer recoverPastExecution(view, "access list", &err)
	return executor.CreateAccessListAt(ctx, view, blockCtx, msg)
}

func (a *evmOnlyApplication) FinalizeBlock(ctx context.Context, req abapp.FinalizeBlockReq) (abapp.FinalizeBlockResp, error) {
	response, err := a.finalizeBlock(ctx, req)
	var needed *upgrade.NeededError
	if errors.As(err, &needed) {
		return abapp.FinalizeBlockResp{}, a.haltForUpgrade(needed, err)
	}
	return response, err
}

func (a *evmOnlyApplication) finalizeBlock(ctx context.Context, req abapp.FinalizeBlockReq) (abapp.FinalizeBlockResp, error) {
	height := req.Height
	if height == 0 || height > math.MaxInt64 {
		return abapp.FinalizeBlockResp{}, fmt.Errorf("EVM-only block height must be positive and fit in int64: %d", req.Height)
	}
	unixNano := req.Time
	// The executor derives temporary EVM hashes for roads with multiple chunks.
	blockHash := req.Hash
	executor, ok := a.settler.Load().Get()
	if !ok {
		return abapp.FinalizeBlockResp{}, fmt.Errorf("EVM-only block finalized before InitChain")
	}
	// Prepared before this block's turn, so it overlaps the previous block's execution.
	firstEvmHeight, parentHash, parentKnown := a.startBlock(height, blockHash)
	executor.WarmAccounts(ctx, req.Txs)
	header := abevm.EvmBlockHeader{
		Height:     firstEvmHeight,
		Timestamp:  req.Time,
		ParentHash: parentHash,
		GasLimit:   a.EvmGasLimit(),
		BaseFee:    a.scheduledBaseFee(height),
	}
	block := a.blockContext(header, blockHash)
	block.RoadHeight = req.Height
	prepared, err := executor.PrepareDecodedBlock(ctx, block, req.Txs)
	if err != nil {
		return abapp.FinalizeBlockResp{}, err
	}
	prepared.TxsOrdered = req.TxsOrdered
	if parentKnown {
		executor.SpeculateEarly(ctx, prepared)
	}
	if err := a.waitTurn(ctx, height); err != nil {
		return abapp.FinalizeBlockResp{}, err
	}
	// A cancel must not abort a block after some stores have taken its writes.
	ctx = context.WithoutCancel(ctx)
	for executor := range a.executor.Lock() {
		executor, ok := executor.Get()
		if !ok {
			return abapp.FinalizeBlockResp{}, fmt.Errorf("EVM-only block finalized before InitChain")
		}
		parent, err := a.beginBlock(height, unixNano)
		if err != nil {
			return abapp.FinalizeBlockResp{}, err
		}
		a.finalizePhases.SetPhase(finalizePhaseExecute)
		header.Height = parent.evmHeight + 1
		header.ParentHash = parent.evmHash
		header.GasLimit = parent.gasLimit
		header.BaseFee = parent.baseFees[1]
		block := a.blockContext(header, blockHash)
		block.RoadHeight = req.Height
		if epoch, ok := a.epochRegistry.EpochOf(req.Height).Get(); ok {
			block.Epoch = utils.Some(epoch)
		}
		if epoch, ok := a.epochRegistry.ClosingEpoch(req.Height).Get(); ok {
			block.ClosingEpoch = utils.Some(epoch)
		}
		prepared.Context = block
		gasUsed, err := executor.ExecutePreparedRoadBlock(ctx, prepared)
		// Closed while executor is held: a deferred Reset would run after the next block's turn starts.
		a.finalizePhases.Reset()
		if err != nil {
			return abapp.FinalizeBlockResp{}, errors.Join(err, a.abandonPending(executor, height))
		}
		if err := a.finishBlock(height); err != nil {
			return abapp.FinalizeBlockResp{}, err
		}
		return abapp.FinalizeBlockResp{GasUsed: gasUsed}, nil
	}
	panic("unreachable")
}

// beginBlock checks height is the next block to finalize and returns the
// committed cursor it builds on.
func (a *evmOnlyApplication) beginBlock(height atypes.RoadHeight, unixNano abevm.EvmTimestamp) (evmOnlyCursor, error) {
	for state := range a.cursor.Lock() {
		if state.pending.IsPresent() {
			return evmOnlyCursor{}, fmt.Errorf("EVM-only block %d finalized before the previous block finished finalizing", height)
		}
		if next := state.committed.roadHeight + 1; height != next {
			return evmOnlyCursor{}, fmt.Errorf("EVM-only block height %d does not match next height %d", height, next)
		}
		if unixNano < state.committed.unixNano {
			return evmOnlyCursor{}, fmt.Errorf("EVM-only RoadBlock %d timestamp %d precedes committed timestamp %d", height, unixNano, state.committed.unixNano)
		}
		return state.committed, nil
	}
	panic("unreachable")
}

// abandonPending waits for storage commits and drops the staged cursor if its block is not durable.
// A durable cursor remains pending after a failed finalization.
func (a *evmOnlyApplication) abandonPending(executor *evmonly.Executor, height atypes.RoadHeight) error {
	commitErr := executor.AwaitCommits()
	if a.storage.StateDB().LiveStateDB().Version() >= int64(height) { //nolint:gosec // G115: FinalizeBlock validates the height fits in int64.
		return commitErr
	}
	for state := range a.cursor.Lock() {
		state.pending = utils.None[evmOnlyCursor]()
	}
	return commitErr
}

// startBlock records the RoadBlock hash and returns the preliminary EVM number and parent hash.
func (a *evmOnlyApplication) startBlock(height atypes.RoadHeight, hash common.Hash) (abevm.EvmHeight, common.Hash, bool) {
	for state := range a.cursor.Lock() {
		state.started[height] = hash
		number := state.committed.evmHeight + 1
		if state.committed.roadHeight == height-1 {
			return number, state.committed.evmHash, true
		}
		// In-flight roads may add more than one EVM block. The actual first
		// number and parent are resolved after this road acquires its turn.
		if height > state.committed.roadHeight {
			number = state.committed.evmHeight + abevm.EvmHeight(height-state.committed.roadHeight)
		}
		parent, ok := state.started[height-1]
		return number, parent, ok
	}
	panic("unreachable")
}

// waitTurn waits until every block before height has finished finalizing.
func (a *evmOnlyApplication) waitTurn(ctx context.Context, height atypes.RoadHeight) error {
	for state, ctrl := range a.cursor.Lock() {
		return ctrl.WaitUntil(ctx, func() bool { return state.committed.roadHeight+1 >= height })
	}
	panic("unreachable")
}

// finishBlock publishes the cursor, timestamp and PREVRANDAO of the finalized block.
func (a *evmOnlyApplication) finishBlock(height atypes.RoadHeight) error {
	for state, ctrl := range a.cursor.Lock() {
		pending, ok := state.pending.Get()
		if !ok || pending.roadHeight != height {
			return fmt.Errorf("EVM-only block %d finalized without staging its cursor", height)
		}
		state.committed = pending
		state.pending = utils.None[evmOnlyCursor]()
		delete(state.started, height)
		// Under the cursor lock, so it precedes the next block's turn and its PhaseExecution.
		gigametrics.SetPhase(gigametrics.PhaseConsensus)
		ctrl.Updated()
		return nil
	}
	panic("unreachable")
}

func hashEVMOnlyResult(previous common.Hash, height atypes.RoadHeight, blockHash common.Hash, baseFee *uint256.Int, result *evmonly.BlockResult) (common.Hash, error) {
	h := sha256.New()
	w := newEVMOnlyHashWriter(h)
	w.write(previous[:])
	w.writeUint64(uint64(height))
	w.write(blockHash[:])
	baseFeeBytes := baseFee.Bytes32()
	w.write(baseFeeBytes[:])
	w.writeUint64(result.GasUsed)
	changesets, err := evmonly.EncodeMemoryStoreChangeSet(result.ChangeSet)
	if err != nil {
		return common.Hash{}, err
	}
	for _, changeset := range changesets {
		w.writeSizedString(changeset.Name)
		for _, pair := range changeset.Changeset.Pairs {
			w.writeSized(pair.Key)
			if pair.Delete {
				w.writeByte(1)
			} else {
				w.writeByte(0)
			}
			w.writeSized(pair.Value)
		}
	}
	if err := w.flush(); err != nil {
		return common.Hash{}, err
	}
	return common.BytesToHash(h.Sum(nil)), nil
}

// evmOnlyHashBufferSize is the buffer between the stream and the hash.
const evmOnlyHashBufferSize = 32 << 10

// evmOnlyHashWriter buffers the app-hash byte stream into a hash; flush before reading the digest.
type evmOnlyHashWriter struct {
	buf     *bufio.Writer
	scratch [8]byte
}

func newEVMOnlyHashWriter(h hash.Hash) *evmOnlyHashWriter {
	return &evmOnlyHashWriter{buf: bufio.NewWriterSize(h, evmOnlyHashBufferSize)}
}

func (w *evmOnlyHashWriter) write(value []byte) {
	_, _ = w.buf.Write(value)
}

func (w *evmOnlyHashWriter) writeByte(value byte) {
	_ = w.buf.WriteByte(value)
}

func (w *evmOnlyHashWriter) writeUint64(value uint64) {
	binary.BigEndian.PutUint64(w.scratch[:], value)
	_, _ = w.buf.Write(w.scratch[:])
}

// writeSized writes value behind its length.
func (w *evmOnlyHashWriter) writeSized(value []byte) {
	w.writeUint64(uint64(len(value)))
	_, _ = w.buf.Write(value)
}

func (w *evmOnlyHashWriter) writeSizedString(value string) {
	w.writeUint64(uint64(len(value)))
	_, _ = w.buf.WriteString(value)
}

func (w *evmOnlyHashWriter) flush() error {
	return w.buf.Flush()
}

// GenesisAlloc is each listed account's balance, nonce, code and storage at the chain's initial
// height.
type GenesisAlloc struct {
	InitialHeight atypes.RoadHeight
	Accounts      map[common.Address]evmonly.GenesisAccount
}

// allocInitialHeight returns the genesis alloc's initial height, or None without an alloc.
func (a *evmOnlyApplication) allocInitialHeight() utils.Option[atypes.RoadHeight] {
	return a.alloc.Map(func(g GenesisAlloc) atypes.RoadHeight { return g.InitialHeight })
}

// protocolAccount returns an account g sets that every chain holds as a
// protocol account.
func (g GenesisAlloc) protocolAccount() (common.Address, bool) {
	for addr := range evmonly.ProtocolAccounts() {
		if _, ok := g.Accounts[addr]; ok {
			return addr, true
		}
	}
	return common.Address{}, false
}

// setsBalance reports whether any account has a Balance.
func (g GenesisAlloc) setsBalance() bool {
	for _, account := range g.Accounts {
		if account.Balance != nil {
			return true
		}
	}
	return false
}

// checkBalanceSum requires that the balances in g and in
// evmonly.ProtocolAccounts sum to less than 2^256 wei.
func (g GenesisAlloc) checkBalanceSum() error {
	total := new(big.Int)
	for _, account := range g.Accounts {
		if account.Balance != nil {
			total.Add(total, account.Balance.ToBig())
		}
	}
	for _, account := range evmonly.ProtocolAccounts() {
		if account.Balance != nil {
			total.Add(total, account.Balance.ToBig())
		}
	}
	if total.Cmp(evmOnlyBalanceLimit) >= 0 {
		return fmt.Errorf("evm_alloc balances sum to %s wei, at least 2^256", total)
	}
	return nil
}

// evmOnlyGenesisAllocKey holds the digest of the alloc a chain started with. Like the cursor it is
// written outside the EVM state hash, with the initial height's block.
const evmOnlyGenesisAllocKey = "genesis_alloc"

func (g GenesisAlloc) digest() common.Hash {
	// An alloc of balances alone keeps the digest it had before accounts carried more than a
	// balance, so a chain started with one still resumes.
	if !g.balancesOnly() {
		return g.accountsDigest()
	}
	buf := make([]byte, 0, 8+len(g.Accounts)*(common.AddressLength+32))
	buf = binary.BigEndian.AppendUint64(buf, uint64(g.InitialHeight))
	for _, addr := range slices.SortedFunc(maps.Keys(g.Accounts), common.Address.Cmp) {
		balance := g.Accounts[addr].Balance.Bytes32()
		buf = append(append(buf, addr[:]...), balance[:]...)
	}
	return crypto.Keccak256Hash(buf)
}

// evmOnlyGenesisAccountsDigestTag prefixes the digest input of an alloc with an account that sets
// more or less than a balance.
const evmOnlyGenesisAccountsDigestTag = "accounts-v1"

// accountsDigest is the digest of an alloc with an account that sets more or less than a balance.
func (g GenesisAlloc) accountsDigest() common.Hash {
	buf := []byte(evmOnlyGenesisAccountsDigestTag)
	buf = binary.BigEndian.AppendUint64(buf, uint64(g.InitialHeight))
	for _, addr := range slices.SortedFunc(maps.Keys(g.Accounts), common.Address.Cmp) {
		account := g.Accounts[addr]
		buf = append(buf, addr[:]...)
		if account.Balance != nil {
			balance := account.Balance.Bytes32()
			buf = append(append(buf, 1), balance[:]...)
		} else {
			buf = append(buf, 0)
		}
		buf = binary.BigEndian.AppendUint64(buf, account.Nonce)
		buf = append(buf, crypto.Keccak256(account.Code)...)
		buf = binary.BigEndian.AppendUint64(buf, uint64(len(account.Storage)))
		for _, key := range slices.SortedFunc(maps.Keys(account.Storage), common.Hash.Cmp) {
			value := account.Storage[key]
			buf = append(append(buf, key[:]...), value[:]...)
		}
	}
	return crypto.Keccak256Hash(buf)
}

// balancesOnly reports whether every account sets a balance and nothing else.
func (g GenesisAlloc) balancesOnly() bool {
	for _, account := range g.Accounts {
		if account.Balance == nil || account.Nonce != 0 || len(account.Code) > 0 || len(account.Storage) > 0 {
			return false
		}
	}
	return true
}

func (g GenesisAlloc) miscChange() gigatypes.MiscChange {
	digest := g.digest()
	return gigatypes.MiscChange{
		Module: evmOnlyCursorModule,
		Key:    []byte(evmOnlyGenesisAllocKey),
		Value:  digest[:],
	}
}

// checkStartedWithAlloc refuses to resume a chain with an alloc other than the one it started with:
// adding one would empty every account the chain has not written, and dropping one would give each
// 2^200 wei.
func (a *evmOnlyApplication) checkStartedWithAlloc(store gigatypes.LiveStateStore) error {
	started, found := store.Get(evmOnlyCursorModule, []byte(evmOnlyGenesisAllocKey))
	alloc, ok := a.alloc.Get()
	switch {
	case !ok && found:
		return errors.New("EVM-only chain started with a genesis alloc, but none is set")
	case ok && !found:
		return errors.New("EVM-only chain started without a genesis alloc, but one is set")
	case ok && !bytes.Equal(started, alloc.digest().Bytes()):
		return errors.New("EVM-only genesis alloc differs from the one the chain started with")
	}
	return nil
}

// evmOnlyChainIDKey holds the chain ID the chain runs on, written outside the EVM state hash with
// every block.
const evmOnlyChainIDKey = "chain_id"

func (a *evmOnlyApplication) chainIDMiscChange() gigatypes.MiscChange {
	return gigatypes.MiscChange{
		Module: evmOnlyCursorModule,
		Key:    []byte(evmOnlyChainIDKey),
		Value:  binary.BigEndian.AppendUint64(nil, uint64(a.chainID)),
	}
}

// checkStartedWithChainID refuses to resume a chain on a chain ID other than the one it ran on, which
// would reject its transactions and change what CHAINID returns.
func (a *evmOnlyApplication) checkStartedWithChainID(store gigatypes.LiveStateStore) error {
	raw, found := store.Get(evmOnlyCursorModule, []byte(evmOnlyChainIDKey))
	if !found {
		return errors.New("EVM-only chain has no recorded chain ID; reset it onto a new evm_chain_id")
	}
	if len(raw) != 8 {
		return fmt.Errorf("EVM-only chain ID record has %d bytes, want 8", len(raw))
	}
	started := abevm.ChainID(binary.BigEndian.Uint64(raw))
	if got := a.chainID; got != started {
		return fmt.Errorf("EVM-only chain ID %d differs from %d, the one the chain ran on", got, started)
	}
	return nil
}

type evmOnlyFundedState struct{}

func (evmOnlyFundedState) GetBalance(common.Address) *big.Int {
	return new(big.Int).Set(evmOnlyBaseBalance)
}
func (evmOnlyFundedState) GetNonce(common.Address) uint64                   { return 0 }
func (evmOnlyFundedState) GetCode(common.Address) []byte                    { return nil }
func (evmOnlyFundedState) GetState(common.Address, common.Hash) common.Hash { return common.Hash{} }
