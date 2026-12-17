package evmonly

import (
	"crypto/ecdsa"
	"maps"
	"math/big"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/stretchr/testify/require"
)

// waitEarlySpeculation blocks until the early speculation of block number, if any, has finished.
func waitEarlySpeculation(e *Executor, number abevm.EvmHeight) {
	var s *earlySpeculation
	for state := range e.speculation.Lock() {
		s = state.blocks[number]
	}
	if s != nil {
		s.wg.Wait()
	}
}

// setSpeculation registers s as the early speculation of block number.
func setSpeculation(e *Executor, number abevm.EvmHeight, s *earlySpeculation) {
	for state := range e.speculation.Lock() {
		state.blocks[number] = s
	}
}

// setRecentChanges records changes as those of executed block number.
func setRecentChanges(e *Executor, number abevm.EvmHeight, changes *pendingIndex) {
	for state := range e.speculation.Lock() {
		state.recentChanges[number] = changes
	}
}

func newEarlyExecutor(store *MemoryStore) *Executor {
	return NewExecutor(Config{OCCWorkers: 4, EarlySpeculationWorkers: 3},
		withTestStores(store, NewMemoryReceiptStore()))
}

func TestEarlySpeculationReusesTransactionsByHash(t *testing.T) {
	for _, tc := range []struct {
		name   string
		order  []int
		filled []bool
	}{
		{name: "reordered", order: []int{2, 0, 1}, filled: []bool{true, true, true}},
		{name: "filtered", order: []int{0, 2}, filled: []bool{true, true}},
		{name: "reordered and filtered", order: []int{2, 0}, filled: []bool{true, true}},
		{name: "new transaction", order: []int{2, 3, 0, 1}, filled: []bool{true, false, true, true}},
		{name: "duplicate transaction", order: []int{2, 0, 0, 1}, filled: []bool{true, true, false, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chainID := big.NewInt(testChainID)
			genesis := NewMemoryState()
			raw := make([]abevm.RawTx, 4)
			for i := range raw {
				key, err := crypto.GenerateKey()
				require.NoError(t, err)
				genesis.SetBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(testFundedBalanceWei))
				contract := common.BigToAddress(big.NewInt(int64(1000 + i)))
				genesis.SetCode(contract, log0Code())
				raw[i] = signLegacyTxWithGas(t, key, chainID, 0, &contract, big.NewInt(0), nil, 50_000)
			}
			cfg := Config{OCCWorkers: 4, EarlySpeculationWorkers: 3}
			executor := NewExecutor(cfg, withTestStores(NewMemoryStore(genesis), NewMemoryReceiptStore()))
			defer executor.Close()
			original, err := executor.PrepareBlock(BlockRequest{Context: blockContext(chainID), Txs: raw[:3]})
			require.NoError(t, err)
			finalRaw := make([]abevm.RawTx, len(tc.order))
			for i, j := range tc.order {
				finalRaw[i] = raw[j]
			}
			request := BlockRequest{Context: blockContext(chainID), Txs: finalRaw, TxsOrdered: true}
			final, err := executor.PrepareBlock(request)
			require.NoError(t, err)
			executor.SpeculateEarly(t.Context(), original)
			waitEarlySpeculation(executor, 1)
			results := make([]occTxExecution, len(final.Txs))
			filled := executor.reuseEarlySpeculation(t.Context(), OrderedBlock{Context: final.Context, Txs: final.Txs}, nil, results)
			require.Equal(t, tc.filled, filled)
			for i, reused := range filled {
				if reused {
					require.Equal(t, final.Txs[i].Hash(), results[i].txResult.Hash)
				}
			}

			// Exercise validation and merging with the same reordered results.
			executor.SpeculateEarly(t.Context(), original)
			waitEarlySpeculation(executor, 1)
			got, err := executor.ExecutePreparedBlock(t.Context(), final)
			require.NoError(t, err)
			defer got.Release()
			require.NoError(t, executor.AwaitCommits())
			reference := NewExecutor(Config{OCCWorkers: 1},
				withTestStores(NewMemoryStore(genesis), NewMemoryReceiptStore()))
			defer reference.Close()
			want, err := reference.ExecuteBlock(t.Context(), request)
			require.NoError(t, err)
			defer want.Release()
			require.Equal(t, want.Txs, got.Txs)
			require.Equal(t, want.Receipts, got.Receipts)
			require.Equal(t, want.ChangeSet, got.ChangeSet)
			require.Equal(t, want.GasUsed, got.GasUsed)
		})
	}
}

// Blocks speculated early against state several blocks old must still execute to exactly what
// synchronous execution produces: every result an intervening block invalidated is re-speculated.
func TestEarlySpeculationMatchesSynchronousExecution(t *testing.T) {
	scenario := newPipelineScenario(t)
	syncStore := NewMemoryStore(scenario.genesis())
	earlyStore := NewMemoryStore(scenario.genesis())
	syncExecutor := NewExecutor(Config{OCCWorkers: 4}, withTestStores(syncStore, NewMemoryReceiptStore()))
	defer syncExecutor.Close()
	earlyExecutor := newEarlyExecutor(earlyStore)
	defer earlyExecutor.Close()

	requests := make([]BlockRequest, 0, 4)
	prepared := make([]PreparedBlock, 0, 4)
	for number := abevm.EvmHeight(1); number <= 4; number++ {
		blockCtx := blockContext(scenario.chainID)
		blockCtx.Number = number
		req := BlockRequest{Context: blockCtx, Txs: scenario.block(t, uint64(number))}
		block, err := earlyExecutor.PrepareBlock(req)
		require.NoError(t, err)
		// Every block is speculated against genesis, before any block executes.
		earlyExecutor.SpeculateEarly(t.Context(), block)
		waitEarlySpeculation(earlyExecutor, number)
		requests = append(requests, req)
		prepared = append(prepared, block)
	}

	for i, req := range requests {
		want, err := syncExecutor.ExecuteBlock(t.Context(), req)
		require.NoError(t, err)
		got, err := earlyExecutor.ExecutePreparedBlock(t.Context(), prepared[i])
		require.NoError(t, err)
		number := req.Context.Number
		require.Equalf(t, want.Txs, got.Txs, "block %d transaction results", number)
		require.Equalf(t, want.Receipts, got.Receipts, "block %d receipts", number)
		require.Equalf(t, want.ChangeSet, got.ChangeSet, "block %d changeset", number)
		require.Equalf(t, want.GasUsed, got.GasUsed, "block %d gas", number)
		want.Release()
		got.Release()
	}
	require.NoError(t, earlyExecutor.AwaitCommits())
}

// A block speculated against the state before an executed block reuses the results that block's
// changes left alone, and re-speculates the rest.
func TestEarlySpeculationReusesOnlyResultsNoExecutedBlockChanged(t *testing.T) {
	scenario := newPipelineScenario(t)
	idle, err := crypto.GenerateKey()
	require.NoError(t, err)
	genesis := scenario.genesis()
	genesis.SetBalance(crypto.PubkeyToAddress(idle.PublicKey), big.NewInt(10*testFundedBalanceWei))
	store := NewMemoryStore(genesis)
	executor := newEarlyExecutor(store)
	defer executor.Close()

	first := blockContext(scenario.chainID)
	first.Number = 1
	block1, err := executor.PrepareBlock(BlockRequest{Context: first, Txs: scenario.block(t, 1)})
	require.NoError(t, err)

	second := blockContext(scenario.chainID)
	second.Number = 2
	untouched := testAddress(0x77)
	ringSender := scenario.ring[1]
	ringRecipient := crypto.PubkeyToAddress(scenario.ring[2].PublicKey)
	block2, err := executor.PrepareBlock(BlockRequest{Context: second, Txs: []abevm.RawTx{
		// The idle account appears in no block-1 transaction, so its speculation stays valid.
		signLegacyTx(t, idle, scenario.chainID, 0, &untouched, big.NewInt(5), nil),
		// This sender's nonce moves in block 1, so its speculation against genesis is stale.
		signLegacyTx(t, ringSender, scenario.chainID, 1, &ringRecipient, big.NewInt(6), nil),
	}})
	require.NoError(t, err)
	executor.SpeculateEarly(t.Context(), block2)
	waitEarlySpeculation(executor, 2)

	result, err := executor.ExecutePreparedBlock(t.Context(), block1)
	require.NoError(t, err)
	result.Release()

	results := make([]occTxExecution, len(block2.Txs))
	filled := executor.reuseEarlySpeculation(t.Context(), OrderedBlock{Context: block2.Context, Txs: block2.Txs}, nil, results)
	require.Equal(t, []bool{true, false}, filled)
	require.NoError(t, executor.AwaitCommits())
}

// A reused early result credits the coinbase without reading it, so the credit has to land on the balance
// the blocks executed in between left rather than the one the speculation read.
func TestEarlySpeculationCreditsTheBalanceBlocksInBetweenLeft(t *testing.T) {
	scenario := newPipelineScenario(t)
	idle, err := crypto.GenerateKey()
	require.NoError(t, err)
	idle2, err := crypto.GenerateKey()
	require.NoError(t, err)
	genesis := func() *MemoryStore {
		g := scenario.genesis()
		g.SetBalance(crypto.PubkeyToAddress(idle.PublicKey), big.NewInt(10*testFundedBalanceWei))
		g.SetBalance(crypto.PubkeyToAddress(idle2.PublicKey), big.NewInt(10*testFundedBalanceWei))
		return NewMemoryStore(g)
	}
	syncExecutor := NewExecutor(Config{OCCWorkers: 4}, withTestStores(genesis(), NewMemoryReceiptStore()))
	defer syncExecutor.Close()
	earlyExecutor := newEarlyExecutor(genesis())
	defer earlyExecutor.Close()

	first := blockContext(scenario.chainID)
	first.Number = 1
	second := blockContext(scenario.chainID)
	second.Number = 2
	untouched := testAddress(0x77)
	requests := []BlockRequest{
		{Context: first, Txs: scenario.block(t, 1)},
		{Context: second, Txs: []abevm.RawTx{
			signLegacyTx(t, idle, scenario.chainID, 0, &untouched, big.NewInt(5), nil),
			signLegacyTx(t, idle2, scenario.chainID, 0, &untouched, big.NewInt(6), nil),
		}},
	}
	prepared := make([]PreparedBlock, len(requests))
	for i, req := range requests {
		prepared[i], err = earlyExecutor.PrepareBlock(req)
		require.NoError(t, err)
	}
	earlyExecutor.SpeculateEarly(t.Context(), prepared[1])
	waitEarlySpeculation(earlyExecutor, 2)

	for i, req := range requests {
		want, err := syncExecutor.ExecuteBlock(t.Context(), req)
		require.NoError(t, err)
		got, err := earlyExecutor.ExecutePreparedBlock(t.Context(), prepared[i])
		require.NoError(t, err)
		require.Truef(t, slices.ContainsFunc(want.ChangeSet.Accounts, func(c AccountChange) bool {
			return c.Address == req.Context.Coinbase
		}), "block %d credits the coinbase", req.Context.Number)
		require.Equalf(t, want.ChangeSet, got.ChangeSet, "block %d changeset", req.Context.Number)
		want.Release()
		got.Release()
	}
	require.NoError(t, earlyExecutor.AwaitCommits())
}

// Early results computed for other block constants are never reused.
func TestEarlySpeculationIsDiscardedForAnotherBlockContext(t *testing.T) {
	scenario := newPipelineScenario(t)
	executor := newEarlyExecutor(NewMemoryStore(scenario.genesis()))
	defer executor.Close()

	blockCtx := blockContext(scenario.chainID)
	blockCtx.Number = 1
	block, err := executor.PrepareBlock(BlockRequest{Context: blockCtx, Txs: scenario.block(t, 1)})
	require.NoError(t, err)
	executor.SpeculateEarly(t.Context(), block)
	waitEarlySpeculation(executor, 1)

	block.Context.Timestamp++
	results := make([]occTxExecution, len(block.Txs))
	require.Nil(t, executor.reuseEarlySpeculation(t.Context(), OrderedBlock{Context: block.Context, Txs: block.Txs}, nil, results))
}

// Taking over a speculation releases its workers still waiting for an early slot.
func TestEarlySpeculationStopsWorkersWaitingForASlot(t *testing.T) {
	scenario := newPipelineScenario(t)
	executor := newEarlyExecutor(NewMemoryStore(scenario.genesis()))
	defer executor.Close()
	for range executor.cfg.EarlySpeculationWorkers {
		_, ok := executor.speculationSlots.TryAcquire()
		require.True(t, ok)
	}

	blockCtx := blockContext(scenario.chainID)
	blockCtx.Number = 1
	block, err := executor.PrepareBlock(BlockRequest{Context: blockCtx, Txs: scenario.block(t, 1)})
	require.NoError(t, err)
	executor.SpeculateEarly(t.Context(), block)
	var s *earlySpeculation
	for state := range executor.speculation.Lock() {
		s = state.blocks[1]
	}
	// Once every worker has claimed a chunk, the workers holding one are waiting for a slot.
	workers := executor.cfg.EarlySpeculationWorkers
	claimedByAll := int64(min(len(block.Txs), workers*occChunkSize(len(block.Txs), workers)))
	require.Eventually(t, func() bool { return s.claimed.Load() >= claimedByAll }, time.Second, time.Millisecond)

	results := make([]occTxExecution, len(block.Txs))
	require.Equal(t, make([]bool, len(block.Txs)), executor.reuseEarlySpeculation(t.Context(), OrderedBlock{Context: block.Context, Txs: block.Txs}, nil, results))
}

// An early result that wrote, even without reading, state a block executed since changed is stale.
func TestEarlySpeculationTreatsAWriteToChangedStateAsStale(t *testing.T) {
	scenario := newPipelineScenario(t)
	executor := newEarlyExecutor(NewMemoryStore(scenario.genesis()))
	defer executor.Close()

	blockCtx := blockContext(scenario.chainID)
	blockCtx.Number = 2
	block, err := executor.PrepareBlock(BlockRequest{Context: blockCtx, Txs: scenario.block(t, 2)})
	require.NoError(t, err)
	block.Txs = block.Txs[:2]
	changed, untouched := testAddress(0x77), testAddress(0x78)
	s := &earlySpeculation{
		block:   block,
		results: make([]occTxExecution, 2),
		done:    make([]atomic.Bool, 2),
		cancel:  func() {},
	}
	for i, addr := range []common.Address{changed, untouched} {
		s.results[i].writeSet = map[stateAccessKey]struct{}{{kind: stateAccessNonce, address: addr}: {}}
		s.done[i].Store(true)
	}
	setSpeculation(executor, 2, s)
	setRecentChanges(executor, 1, newPendingIndex(&StateChangeSet{
		Accounts: []AccountChange{{Address: changed, Account: AccountState{Balance: big.NewInt(1), Nonce: 1}}},
	}))

	results := make([]occTxExecution, 2)
	require.Equal(t, []bool{false, true}, executor.reuseEarlySpeculation(t.Context(), OrderedBlock{Context: block.Context, Txs: block.Txs}, nil, results))
}

// An early result that read state the block's own begin blockers wrote is stale: the speculation ran
// without them.
func TestEarlySpeculationTreatsABeginBlockerWriteAsAChange(t *testing.T) {
	scenario := newPipelineScenario(t)
	executor := newEarlyExecutor(NewMemoryStore(scenario.genesis()))
	defer executor.Close()

	blockCtx := blockContext(scenario.chainID)
	blockCtx.Number = 1
	block, err := executor.PrepareBlock(BlockRequest{Context: blockCtx, Txs: scenario.block(t, 1)})
	require.NoError(t, err)
	block.Txs = block.Txs[:2]
	written, untouched := testAddress(0x77), testAddress(0x78)
	slot := common.HexToHash("0x01")
	s := &earlySpeculation{
		block:   block,
		results: make([]occTxExecution, 2),
		done:    make([]atomic.Bool, 2),
		cancel:  func() {},
	}
	for i, addr := range []common.Address{written, untouched} {
		s.results[i].readSet = map[stateAccessKey]struct{}{{kind: stateAccessStorage, address: addr, slot: slot}: {}}
		s.done[i].Store(true)
	}
	setSpeculation(executor, 1, s)

	begin := &StateChangeSet{Storage: []StorageChange{{Address: written, Key: slot, Value: common.HexToHash("0x02")}}}
	results := make([]occTxExecution, 2)
	require.Equal(t, []bool{false, true}, executor.reuseEarlySpeculation(t.Context(), OrderedBlock{Context: block.Context, Txs: block.Txs}, begin, results))
}

// A block that touched an account without writing its balance records whatever balance it read,
// which can be the missing-account fallback, so a credit is rebased onto the balance the last
// balance-writing block left, or onto the one the speculation read.
func TestNewestAccountStateTakesTheBalanceFromTheLastBlockThatWroteIt(t *testing.T) {
	addr := common.HexToAddress("0x1000000000000000000000000000000000000001")
	fallback := new(big.Int).Lsh(big.NewInt(1), 200)
	block := func(account overlayAccount) *pendingIndex {
		return &pendingIndex{accounts: map[common.Address]overlayAccount{addr: account}}
	}
	wroteBalance := block(overlayAccount{state: AccountState{Balance: big.NewInt(50), Nonce: 1}, balanceChanged: true})
	nonceOnly := block(overlayAccount{state: AccountState{Balance: fallback, Nonce: 2}})
	prior := big.NewInt(10)

	got, ok := newestAccountState([]*pendingIndex{wroteBalance, nonceOnly}, addr, prior)
	require.True(t, ok)
	require.Equal(t, big.NewInt(50), got.Balance)
	require.Equal(t, uint64(2), got.Nonce)

	got, ok = newestAccountState([]*pendingIndex{nonceOnly}, addr, prior)
	require.True(t, ok)
	require.Equal(t, prior, got.Balance)
	require.Equal(t, uint64(2), got.Nonce)

	_, ok = newestAccountState([]*pendingIndex{block(overlayAccount{})}, common.HexToAddress("0x2"), prior)
	require.False(t, ok)
}

// Executed changes are kept while a listed speculation could be checked against them, however many
// blocks that spans, and dropped once none could.
func TestEarlySpeculationKeepsChangesOnlyWhileASpeculationNeedsThem(t *testing.T) {
	scenario := newPipelineScenario(t)
	executor := newEarlyExecutor(NewMemoryStore(scenario.genesis()))
	defer executor.Close()
	recorded := func() []abevm.EvmHeight {
		for state := range executor.speculation.Lock() {
			return slices.Sorted(maps.Keys(state.recentChanges))
		}
		panic("unreachable")
	}

	setSpeculation(executor, 9, &earlySpeculation{base: 1, cancel: func() {}})
	for number := abevm.EvmHeight(2); number <= 8; number++ {
		executor.recordExecutedChanges(number, newPendingIndex(&StateChangeSet{}))
	}
	require.Equal(t, []abevm.EvmHeight{2, 3, 4, 5, 6, 7, 8}, recorded())

	executor.stopEarlySpeculation()
	executor.recordExecutedChanges(9, newPendingIndex(&StateChangeSet{}))
	require.Equal(t, []abevm.EvmHeight{9}, recorded())
}

// A block speculated before the blocks ahead of it start has no stored hashes for them, so a
// transaction reading BLOCKHASH of any block but the parent runs again when the block executes.
func TestEarlySpeculationRerunsABlockHashReadOfAnUnstartedBlock(t *testing.T) {
	chainID := big.NewInt(testChainID)
	recorder := testAddress(0xb1)
	keys := make([]*ecdsa.PrivateKey, 2)
	genesis := func() *MemoryStore {
		g := NewMemoryState()
		g.SetCode(recorder, blockHashRecorderCode)
		for _, key := range keys {
			g.SetBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(testFundedBalanceWei))
		}
		return NewMemoryStore(g)
	}
	for i := range keys {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		keys[i] = key
	}
	cfg := Config{OCCWorkers: 4, MinGasPrice: big.NewInt(0)}
	syncExecutor := NewExecutor(cfg, withTestStores(genesis(), NewMemoryReceiptStore()), WithGenesisAlloc(1, nil))
	defer syncExecutor.Close()
	cfg.EarlySpeculationWorkers = 3
	earlyExecutor := NewExecutor(cfg, withTestStores(genesis(), NewMemoryReceiptStore()), WithGenesisAlloc(1, nil))
	defer earlyExecutor.Close()

	request := func(number abevm.EvmHeight, txs []abevm.RawTx) BlockRequest {
		ctx := blockContext(chainID)
		ctx.Number = number
		if number > 1 {
			ctx.ParentHash = historyTestHash(uint64(number - 1))
		}
		return BlockRequest{Context: ctx, Txs: txs}
	}
	for number := abevm.EvmHeight(1); number <= 8; number++ {
		for _, executor := range []*Executor{syncExecutor, earlyExecutor} {
			result, err := executor.ExecuteBlock(t.Context(), request(number, nil))
			require.NoError(t, err)
			result.Release()
		}
	}
	requests := []BlockRequest{
		request(9, nil),
		request(10, []abevm.RawTx{
			signLegacyTx(t, keys[0], chainID, 0, &recorder, big.NewInt(0), common.BigToHash(big.NewInt(9)).Bytes()),
			// Block 9's start stores block 8's hash, after the speculation read its state.
			signLegacyTx(t, keys[1], chainID, 0, &recorder, big.NewInt(0), common.BigToHash(big.NewInt(8)).Bytes()),
		}),
	}
	prepared := make([]PreparedBlock, len(requests))
	for i, req := range requests {
		var err error
		prepared[i], err = earlyExecutor.PrepareBlock(req)
		require.NoError(t, err)
	}
	earlyExecutor.SpeculateEarly(t.Context(), prepared[1])
	waitEarlySpeculation(earlyExecutor, 10)

	for i, req := range requests {
		want, err := syncExecutor.ExecuteBlock(t.Context(), req)
		require.NoError(t, err)
		got, err := earlyExecutor.ExecutePreparedBlock(t.Context(), prepared[i])
		require.NoError(t, err)
		require.Equalf(t, want.ChangeSet, got.ChangeSet, "block %d changeset", req.Context.Number)
		want.Release()
		got.Release()
	}
	require.NoError(t, syncExecutor.AwaitCommits())
	require.NoError(t, earlyExecutor.AwaitCommits())
}
