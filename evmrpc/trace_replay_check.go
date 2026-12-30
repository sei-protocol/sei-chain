package evmrpc

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"time"

	"github.com/sei-protocol/seilog"
	"golang.org/x/sync/errgroup"

	"github.com/sei-protocol/sei-chain/sei-cosmos/store/cachekv"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	distrtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/distribution/types"
	govtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/gov/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	"github.com/sei-protocol/sei-chain/x/evm/state"
	"github.com/sei-protocol/sei-chain/x/evm/types"
)

const (
	// replayCheckReaders is how many goroutines read committed balances.
	replayCheckReaders = 8
	// minTimeForReplayCheck is the least time a trace must have left for its block to be checked.
	minTimeForReplayCheck = time.Second
	// maxListedMismatches is how many mismatches of a block are logged.
	maxListedMismatches = 20
	// weiDenom stands for a whole native balance, which the bank stores as usei and a remainder in wei.
	weiDenom = "wei"
)

// Reasons a block is not compared in full, besides an ended context and data that cannot be read.
var (
	errReplayedInParallel  = errors.New("a parallel replay leaves no single final state")
	errUpgradeInBlock      = errors.New("the block ran an upgrade, which a replay leaves out")
	errReplayCheckPanicked = errors.New("replay check panicked")
)

var replayCheckLogger = seilog.NewLogger("evmrpc", "trace-replay-check")

// replayCheck compares the replay of one block with the receipts and balances the chain committed for
// it. It reports to logs and metrics only. A nil replayCheck does nothing.
type replayCheck struct {
	backend *Backend
	block   *coretypes.ResultBlock
	bank    *writeRecorder
	// err is why the replay cannot be compared, nil if it can.
	err error
}

// replayMismatch is one difference between a replay and the chain.
type replayMismatch struct {
	kind    string // replayMismatchBalance or replayMismatchReceipt
	subject string // account or transaction hash
	// tx is the position in the block of the transaction, or of the last one that wrote the balance.
	tx                  int
	replayed, committed string
}

func (m replayMismatch) String() string {
	return fmt.Sprintf("%s of %s, tx %d: replayed %s, committed %s", m.kind, m.subject, m.tx, m.replayed, m.committed)
}

// startCheck prepares to check the replay of block on sdkCtx, before its transactions execute. It
// returns nil when checking is off.
func (r replayTracer) startCheck(sdkCtx sdk.Context, block *coretypes.ResultBlock, parallel bool) *replayCheck {
	if !r.checkReplay {
		return nil
	}
	c := &replayCheck{backend: r.backend, block: block, err: errReplayedInParallel}
	if !parallel {
		c.err = c.recordBankWrites(sdkCtx)
	}
	return c
}

// recordBankWrites puts a writeRecorder in place of sdkCtx's bank store.
func (c *replayCheck) recordBankWrites(sdkCtx sdk.Context) (err error) {
	defer recoverReplayCheckPanic(&err)
	bankKey := c.backend.keeper.BankKeeper().GetStoreKey()
	sdkCtx.MultiStore().SetKVStores(func(key storetypes.StoreKey, store storetypes.KVStore) storetypes.CacheWrap {
		if layer, ok := store.(*cachekv.Store); ok && key == bankKey {
			c.bank = &writeRecorder{Store: layer}
			return c.bank
		}
		return store.(storetypes.CacheWrap)
	})
	if c.bank == nil {
		return errors.New("the bank store of the replay cannot be recorded")
	}
	return nil
}

// beginTx notes that the transaction at position tx of the block executes next.
func (c *replayCheck) beginTx(tx int) {
	if c != nil && c.bank != nil {
		c.bank.tx = tx
	}
}

// finish compares the completed replay of jobs on sdkCtx with the chain and reports the outcome.
func (c *replayCheck) finish(ctx context.Context, sdkCtx sdk.Context, jobs []blockTraceJob) {
	if c == nil {
		return
	}
	// compare turns its own panics into errors. This one keeps a failure to report from the trace.
	defer func() { _ = recover() }()
	start := time.Now()
	mismatches, err := c.compare(ctx, sdkCtx, jobs)
	recordReplayCheck(ctx, time.Since(start), mismatches, err)
	logReplayCheck(c.block.Block.Height, mismatches, err)
}

// compare returns how the replay of jobs on sdkCtx differs from the chain. An error is why the block was
// not compared in full, in which case the mismatches are those established before it.
func (c *replayCheck) compare(ctx context.Context, sdkCtx sdk.Context, jobs []blockTraceJob) (mismatches []replayMismatch, err error) {
	defer recoverReplayCheckPanic(&err)
	if c.err != nil {
		return nil, c.err
	}
	ctx, cancel, err := replayCheckContext(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	committed, release, err := traceCtxAtHeight(c.backend.traceCtxProvider, c.block.Block.Height)
	if err != nil {
		return nil, err
	}
	defer release()
	committed = committed.WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))
	replayed := sdkCtx.WithContext(ctx).WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))

	receipts, err := c.compareReceipts(replayed, jobs)
	if err != nil {
		return nil, err
	}
	differing, err := c.differingBalances(ctx, committed)
	if err != nil || len(receipts)+len(differing) == 0 {
		return nil, err
	}
	if c.upgradeInBlock() {
		return nil, errUpgradeInBlock
	}
	balances, err := c.unexplainedBalances(ctx, replayed, committed, differing)
	mismatches = append(receipts, balances...)
	slices.SortFunc(mismatches, func(a, b replayMismatch) int {
		return cmp.Or(cmp.Compare(a.tx, b.tx), cmp.Compare(a.subject, b.subject))
	})
	return mismatches, err
}

// replayCheckContext returns a context that ends halfway to ctx's deadline, or an error if a check may not
// start on ctx.
func replayCheckContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		ctx, cancel := context.WithCancel(ctx)
		return ctx, cancel, nil
	}
	// The caller discards a trace that is returned after the deadline, so the check must end well before it.
	left := time.Until(deadline)
	if left < minTimeForReplayCheck {
		return nil, nil, fmt.Errorf("%w: the trace has %s left", context.DeadlineExceeded, left)
	}
	ctx, cancel := context.WithTimeout(ctx, left/2)
	return ctx, cancel, nil
}

// recoverReplayCheckPanic is deferred to report a panic in err.
func recoverReplayCheckPanic(err *error) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("%w: %v", errReplayCheckPanicked, p)
	}
}

// replaySkipReason returns the metric label for err, "" for nil.
func replaySkipReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errReplayedInParallel):
		return replaySkipParallel
	case errors.Is(err, errUpgradeInBlock):
		return replaySkipUpgrade
	case errors.Is(err, errReplayCheckPanicked):
		return replaySkipPanic
	case errors.Is(err, context.Canceled):
		return replaySkipCancelled
	case errors.Is(err, context.DeadlineExceeded):
		return replaySkipDeadline
	}
	return replaySkipUnavailable
}

// logReplayCheck logs the outcome of checking the block at height.
func logReplayCheck(height int64, mismatches []replayMismatch, err error) {
	if err != nil {
		replayCheckLogger.Debug("block replay not compared in full", "height", height, "reason", replaySkipReason(err), "err", err)
	}
	if len(mismatches) == 0 {
		return
	}
	listed := make([]string, 0, maxListedMismatches)
	for _, m := range mismatches[:min(len(mismatches), maxListedMismatches)] {
		listed = append(listed, m.String())
	}
	replayCheckLogger.Warn("block replay differs from committed state",
		"height", height, "mismatches", listed, "omitted", len(mismatches)-len(listed))
}

// compareReceipts returns the traced transactions of jobs whose replay on sdkCtx had another outcome than
// their stored receipt.
func (c *replayCheck) compareReceipts(sdkCtx sdk.Context, jobs []blockTraceJob) ([]replayMismatch, error) {
	b := c.backend
	var mismatches []replayMismatch
	for _, job := range jobs {
		if job.tx.eth == nil {
			continue
		}
		hash := job.tx.eth.Hash()
		stored, err := getOrSetCachedReceiptErr(b.cacheCreationMutex, b.globalBlockCache, sdkCtx, b.keeper, c.block, hash)
		if err != nil && !errors.Is(err, receiptdb.ErrNotFound) {
			return nil, err
		}
		if err != nil || int(stored.TransactionIndex) != job.tx.index {
			// The receipt of a transaction the block holds twice describes the other one.
			continue
		}
		replayed, err := b.keeper.GetTransientReceipt(sdkCtx, hash, uint64(job.tx.index)) //nolint:gosec
		if errors.Is(err, receiptdb.ErrNotFound) {
			// The end of the block writes an empty receipt for a transaction that never reached the EVM.
			replayed, err = &types.Receipt{}, nil
		}
		if err != nil {
			return nil, err
		}
		if !sameOutcome(replayed, stored) {
			mismatches = append(mismatches, replayMismatch{
				kind: replayMismatchReceipt, subject: hash.Hex(), tx: job.tx.index,
				replayed: describeOutcome(replayed), committed: describeOutcome(stored),
			})
		}
	}
	return mismatches, nil
}

// sameOutcome returns whether a and b have the same status, gas used and EVM logs.
func sameOutcome(a, b *types.Receipt) bool {
	return a.Status == b.Status && a.GasUsed == b.GasUsed &&
		slices.EqualFunc(evmLogs(a), evmLogs(b), func(x, y *types.Log) bool {
			return x.Address == y.Address && slices.Equal(x.Topics, y.Topics) && bytes.Equal(x.Data, y.Data)
		})
}

// describeOutcome returns the parts of r that sameOutcome compares, with a digest in place of the logs.
func describeOutcome(r *types.Receipt) string {
	outcome := fmt.Sprintf("status=%d gasUsed=%d logs=%d", r.Status, r.GasUsed, len(evmLogs(r)))
	if len(evmLogs(r)) == 0 {
		return outcome
	}
	digest := sha256.New()
	for _, l := range evmLogs(r) {
		_, _ = fmt.Fprintf(digest, "%s%q%x;", l.Address, l.Topics, l.Data)
	}
	return fmt.Sprintf("%s logsDigest=%x", outcome, digest.Sum(nil)[:8])
}

// evmLogs returns the logs of r that the EVM emitted.
func evmLogs(r *types.Receipt) []*types.Log {
	return slices.DeleteFunc(slices.Clone(r.Logs), func(l *types.Log) bool { return l.Synthetic })
}

// holding is the part of an account that is in one denomination, weiDenom for the native one.
type holding struct {
	addr  string // raw bytes
	denom string
}

// balanceWrite is the last write of a replay to one key of the bank store.
type balanceWrite struct {
	key     []byte
	holding holding
	tx      int
}

// balanceWrites returns the writes of the replay to balances it can be held to.
func (c *replayCheck) balanceWrites() []balanceWrite {
	last := make(map[string]int, len(c.bank.writes))
	for _, w := range c.bank.writes {
		last[w.key] = w.tx
	}
	moved := c.accountsBlockEndMoves()
	writes := make([]balanceWrite, 0, len(last))
	for _, key := range slices.Sorted(maps.Keys(last)) {
		held, ok := heldUnder([]byte(key))
		if !ok || moved[held.addr] || bytes.HasPrefix([]byte(held.addr), state.CoinbaseAddressPrefix) {
			continue
		}
		writes = append(writes, balanceWrite{key: []byte(key), holding: held, tx: last[key]})
	}
	return writes
}

// accountsBlockEndMoves returns the module accounts whose balance changes in every block after its last
// transaction.
func (c *replayCheck) accountsBlockEndMoves() map[string]bool {
	accounts := map[string]bool{}
	for _, name := range []string{
		authtypes.FeeCollectorName, types.ModuleName, distrtypes.ModuleName, govtypes.ModuleName,
		stakingtypes.BondedPoolName, stakingtypes.NotBondedPoolName,
	} {
		accounts[string(c.backend.keeper.AccountKeeper().GetModuleAddress(name))] = true
	}
	return accounts
}

// heldUnder returns what the bank store holds the balance of under key, and false if it is no balance.
func heldUnder(key []byte) (holding, bool) {
	switch {
	case len(key) > 1 && key[0] == banktypes.WeiBalancesPrefix[0]:
		return holding{addr: string(key[1:]), denom: weiDenom}, true
	case len(key) > 1 && key[0] == banktypes.BalancesPrefix[0] && len(key) > 2+int(key[1]):
		end := 2 + int(key[1])
		denom := string(key[end:])
		if denom == sdk.MustGetBaseDenom() {
			denom = weiDenom
		}
		return holding{addr: string(key[2:end]), denom: denom}, true
	}
	return holding{}, false
}

// differingBalances returns the holdings whose stored value in committed is not the one the replay left,
// each with the last transaction that wrote it.
func (c *replayCheck) differingBalances(ctx context.Context, committed sdk.Context) (map[holding]int, error) {
	writes := c.balanceWrites()
	bank := committed.MultiStore().GetKVStore(c.backend.keeper.BankKeeper().GetStoreKey())
	found := make([][]balanceWrite, min(replayCheckReaders, len(writes)))
	pool, ctx := errgroup.WithContext(ctx)
	for reader := range found {
		pool.Go(func() (err error) {
			defer recoverReplayCheckPanic(&err)
			for i := reader; i < len(writes); i += len(found) {
				if err := ctx.Err(); err != nil {
					return err
				}
				if !bytes.Equal(c.bank.Get(writes[i].key), bank.Get(writes[i].key)) {
					found[reader] = append(found[reader], writes[i])
				}
			}
			return nil
		})
	}
	if err := pool.Wait(); err != nil {
		return nil, err
	}
	differing := map[holding]int{}
	for _, w := range slices.Concat(found...) {
		differing[w.holding] = max(differing[w.holding], w.tx)
	}
	return differing, nil
}

// upgradeInBlock returns whether the block ran an upgrade.
func (c *replayCheck) upgradeInBlock() bool {
	latest := c.backend.ctxProvider(LatestCtxHeight).WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))
	for _, upgrade := range c.backend.keeper.UpgradeKeeper().GetDoneUpgrades(latest) {
		if upgrade.BlockHeight == c.block.Block.Height {
			return true
		}
	}
	return false
}

// unexplainedBalances returns the differing holdings that the chain did not change by the same amount
// outside of the block's transactions.
func (c *replayCheck) unexplainedBalances(ctx context.Context, replayed, committed sdk.Context, differing map[holding]int) ([]replayMismatch, error) {
	if len(differing) == 0 {
		return nil, nil
	}
	results, err := c.backend.tmClient.BlockResults(ctx, &c.block.Block.Height)
	if err != nil {
		return nil, err
	}
	moved, err := movedByEvents(results.FinalizeBlockEvents)
	if err != nil {
		return nil, err
	}
	var mismatches []replayMismatch
	for held, tx := range differing {
		got, want := c.amountHeld(replayed, held), c.amountHeld(committed, held)
		explained := new(big.Int).Set(got)
		if amount, ok := moved[held]; ok {
			explained.Add(explained, amount)
		}
		if explained.Cmp(want) != 0 {
			mismatches = append(mismatches, replayMismatch{
				kind: replayMismatchBalance, subject: sdk.AccAddress(held.addr).String(), tx: tx,
				replayed: got.String() + held.denom, committed: want.String() + held.denom,
			})
		}
	}
	return mismatches, nil
}

// amountHeld returns the balance of held in ctx.
func (c *replayCheck) amountHeld(ctx sdk.Context, held holding) *big.Int {
	bank, addr := c.backend.keeper.BankKeeper(), sdk.AccAddress(held.addr)
	if held.denom != weiDenom {
		return bank.GetBalance(ctx, addr, held.denom).Amount.BigInt()
	}
	amount := bank.GetBalance(ctx, addr, sdk.MustGetBaseDenom()).Amount.BigInt()
	amount.Mul(amount, state.UseiToSweiMultiplier)
	return amount.Add(amount, bank.GetWeiBalance(ctx, addr).BigInt())
}

// movedByEvents returns the net amount that bank events say each holding received.
func movedByEvents(events []abci.Event) (map[holding]*big.Int, error) {
	moved := map[holding]*big.Int{}
	for _, event := range events {
		amounts, sign, err := movedByEvent(event)
		if err != nil {
			return nil, err
		}
		for held, amount := range amounts {
			if moved[held] == nil {
				moved[held] = new(big.Int)
			}
			moved[held].Add(moved[held], amount.Mul(amount, big.NewInt(sign)))
		}
	}
	return moved, nil
}

// movedByEvent returns the amounts in a bank event, with a sign of -1 if they were spent. Other events have
// no amounts.
func movedByEvent(event abci.Event) (amounts map[holding]*big.Int, sign int64, err error) {
	sign = 1
	switch event.Type {
	case banktypes.EventTypeCoinSpent, banktypes.EventTypeWeiSpent:
		sign = -1
	case banktypes.EventTypeCoinReceived, banktypes.EventTypeWeiReceived:
	default:
		return nil, sign, nil
	}
	var addr sdk.AccAddress
	var amount string
	for _, attribute := range event.Attributes {
		switch string(attribute.Key) {
		case banktypes.AttributeKeySpender, banktypes.AttributeKeyReceiver:
			if addr, err = sdk.AccAddressFromBech32(string(attribute.Value)); err != nil {
				return nil, sign, err
			}
		case sdk.AttributeKeyAmount:
			amount = string(attribute.Value)
		}
	}
	if event.Type == banktypes.EventTypeWeiSpent || event.Type == banktypes.EventTypeWeiReceived {
		wei, ok := new(big.Int).SetString(amount, 10)
		if !ok {
			return nil, sign, fmt.Errorf("event %s has amount %q", event.Type, amount)
		}
		return map[holding]*big.Int{{addr: string(addr), denom: weiDenom}: wei}, sign, nil
	}
	coins, err := sdk.ParseCoinsNormalized(amount)
	if err != nil {
		return nil, sign, err
	}
	amounts = make(map[holding]*big.Int, len(coins))
	for _, coin := range coins {
		if coin.Denom == sdk.MustGetBaseDenom() {
			amounts[holding{addr: string(addr), denom: weiDenom}] = new(big.Int).Mul(coin.Amount.BigInt(), state.UseiToSweiMultiplier)
			continue
		}
		amounts[holding{addr: string(addr), denom: coin.Denom}] = coin.Amount.BigInt()
	}
	return amounts, sign, nil
}

// writeRecorder is a store layer that remembers what the layers above it wrote.
type writeRecorder struct {
	*cachekv.Store
	tx     int // position in the block of the transaction being executed
	writes []recordedWrite
}

type recordedWrite struct {
	key string
	tx  int
}

func (r *writeRecorder) Set(key, value []byte) {
	r.Store.Set(key, value)
	r.record(key)
}

func (r *writeRecorder) Delete(key []byte) {
	r.Store.Delete(key)
	r.record(key)
}

// record remembers a write to key.
func (r *writeRecorder) record(key []byte) {
	// A panic here would reach the transaction being replayed, so anything that can fail is left to the check.
	r.writes = append(r.writes, recordedWrite{key: string(key), tx: r.tx})
}

func (r *writeRecorder) CacheWrap(storeKey storetypes.StoreKey) storetypes.CacheWrap {
	return cachekv.NewStore(r, storeKey, storetypes.DefaultCacheSizeLimit)
}
