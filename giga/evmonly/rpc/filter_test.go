package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"testing"

	receiptfixture "github.com/sei-protocol/sei-chain/sei-db/receipt_db/testutil"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

var (
	filterContractA = common.HexToAddress("0x3000000000000000000000000000000000000003")
	filterContractB = common.HexToAddress("0x4000000000000000000000000000000000000004")
	filterTopicX    = common.HexToHash("0xaaaa")
	filterTopicY    = common.HexToHash("0xbbbb")
)

func filterBlockHash(height uint64) common.Hash {
	return (abevm.EvmBlockHeader{Height: abevm.EvmHeight(height)}).Hash()
}

func filterTxHash(height uint64, txIndex uint32) common.Hash {
	return common.BytesToHash(fmt.Appendf(nil, "tx-%d-%d", height, txIndex))
}

// filterFixtureStore seeds blocks 5..9. Block 5 holds two transactions, the
// first emitting one log for contract B and the second emitting two logs for
// contract A (block-wide indexes 1 and 2), so the second transaction's logs
// exercise the first-log-index rebasing. Block 8 holds one contract A log.
func filterFixtureStore(t *testing.T) *evmonly.MemoryReceiptStore {
	t.Helper()
	store := evmonly.NewMemoryReceiptStore()
	log := func(address common.Address, index uint32, topics ...common.Hash) *evmtypes.Log {
		hexTopics := make([]string, len(topics))
		for i, topic := range topics {
			hexTopics[i] = topic.Hex()
		}
		return &evmtypes.Log{Address: address.Hex(), Topics: hexTopics, Data: []byte{byte(index)}, Index: index}
	}
	stored := func(height uint64, txIndex uint32, logs ...*evmtypes.Log) receipttypes.ReceiptRecord {
		hash := filterTxHash(height, txIndex)
		return receipttypes.ReceiptRecord{TxHash: hash, Receipt: &evmtypes.Receipt{
			TxHashHex:        hash.Hex(),
			BlockNumber:      height,
			TransactionIndex: txIndex,
			Logs:             logs,
		}}
	}
	ctx := t.Context()
	require.NoError(t, receiptfixture.SetReceiptsAtHeight(store, ctx, 0, nil, []receipttypes.ReceiptRecord{
		stored(5, 0, log(filterContractB, 0, filterTopicY)),
		stored(5, 1, log(filterContractA, 1, filterTopicX), log(filterContractA, 2, filterTopicY)),
	}))
	require.NoError(t, receiptfixture.SetReceiptsAtHeight(store, ctx, 0, nil, []receipttypes.ReceiptRecord{stored(6, 0)}))
	require.NoError(t, receiptfixture.SetReceiptsAtHeight(store, ctx, 0, nil, []receipttypes.ReceiptRecord{stored(8, 0, log(filterContractA, 0, filterTopicX))}))
	require.NoError(t, store.SetLatestVersion(9))
	return store
}

func filterFixtureBackend(t *testing.T, head uint64) *testBackend {
	t.Helper()
	return &testBackend{
		blockNumber: func() uint64 { return head },
		block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			require.NotNil(t, req.Height)
			height := uint64(*req.Height)
			return &abevm.EvmBlock{
				EvmBlockHeader: abevm.EvmBlockHeader{Height: abevm.EvmHeight(height)},
			}, nil
		},
		blockByHash: func(_ context.Context, req *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
			for height := uint64(1); height <= head; height++ {
				if common.BytesToHash(req.Hash) == filterBlockHash(height) {
					return &abevm.EvmBlock{
						EvmBlockHeader: abevm.EvmBlockHeader{Height: abevm.EvmHeight(height)},
					}, nil
				}
			}
			return nil, nil
		},
	}
}

func TestGetLogsAddressRangeQuery(t *testing.T) {
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 9), filterFixtureStore(t))}
	logs, err := api.GetLogs(t.Context(), filters.FilterCriteria{
		FromBlock: big.NewInt(1),
		ToBlock:   big.NewInt(9),
		Addresses: []common.Address{filterContractA},
	})
	require.NoError(t, err)
	require.Len(t, logs, 3)

	require.Equal(t, uint64(5), logs[0].BlockNumber)
	require.Equal(t, filterBlockHash(5), logs[0].BlockHash)
	require.Equal(t, filterTxHash(5, 1), logs[0].TxHash)
	require.Equal(t, uint(1), logs[0].TxIndex)
	require.Equal(t, uint(1), logs[0].Index)
	require.Equal(t, []common.Hash{filterTopicX}, logs[0].Topics)
	require.Equal(t, []byte{1}, logs[0].Data)

	require.Equal(t, uint(2), logs[1].Index)
	require.Equal(t, filterTxHash(5, 1), logs[1].TxHash)

	require.Equal(t, uint64(8), logs[2].BlockNumber)
	require.Equal(t, filterBlockHash(8), logs[2].BlockHash)
	require.Equal(t, filterTxHash(8, 0), logs[2].TxHash)
	require.Equal(t, uint(0), logs[2].TxIndex)
	require.Equal(t, uint(0), logs[2].Index)
}

func TestGetLogsTopicFilter(t *testing.T) {
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 9), filterFixtureStore(t))}
	logs, err := api.GetLogs(t.Context(), filters.FilterCriteria{
		FromBlock: big.NewInt(5),
		ToBlock:   big.NewInt(5),
		Topics:    [][]common.Hash{{filterTopicY}},
	})
	require.NoError(t, err)
	require.Len(t, logs, 2)
	require.Equal(t, filterContractB, logs[0].Address)
	require.Equal(t, uint(0), logs[0].Index)
	require.Equal(t, filterContractA, logs[1].Address)
	require.Equal(t, uint(2), logs[1].Index)

	logs, err = api.GetLogs(t.Context(), filters.FilterCriteria{
		Addresses: []common.Address{filterContractA},
		Topics:    [][]common.Hash{{filterTopicY}},
	})
	require.NoError(t, err)
	require.Empty(t, logs)
}

// TestGetLogsTopicPositionsBeyondLogNeverMatch pins go-ethereum's rule that a
// filter with more topic positions than a log has topics never matches it,
// even when the extra positions are wildcards.
func TestGetLogsTopicPositionsBeyondLogNeverMatch(t *testing.T) {
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 9), filterFixtureStore(t))}
	logs, err := api.GetLogs(t.Context(), filters.FilterCriteria{
		FromBlock: big.NewInt(5),
		ToBlock:   big.NewInt(5),
		Topics:    [][]common.Hash{{filterTopicY}, nil},
	})
	require.NoError(t, err)
	require.Empty(t, logs)

	logs, err = api.GetLogs(t.Context(), filters.FilterCriteria{
		FromBlock: big.NewInt(5),
		ToBlock:   big.NewInt(5),
		Topics:    [][]common.Hash{nil},
	})
	require.NoError(t, err)
	require.Len(t, logs, 3)
}

func TestGetLogsBlockHashForm(t *testing.T) {
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 9), filterFixtureStore(t))}
	blockHash := filterBlockHash(5)
	logs, err := api.GetLogs(t.Context(), filters.FilterCriteria{BlockHash: &blockHash})
	require.NoError(t, err)
	require.Len(t, logs, 3)
	for _, lg := range logs {
		require.Equal(t, uint64(5), lg.BlockNumber)
		require.Equal(t, blockHash, lg.BlockHash)
	}

	unknown := common.HexToHash("0xdead")
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{BlockHash: &unknown})
	require.ErrorIs(t, err, errUnknownBlock)
}

func TestGetLogsResolvesTagsAgainstIndexedRange(t *testing.T) {
	store := filterFixtureStore(t)
	// The committed head (20) is ahead of the store's indexed head (9).
	head := uint64(20)
	backend := filterFixtureBackend(t, 0)
	backend.blockNumber = func() uint64 { return head }
	api := &filterAPI{backend: withStore(backend, store)}

	// Neither bound set: latest indexed..latest indexed.
	logs, err := api.GetLogs(t.Context(), filters.FilterCriteria{})
	require.NoError(t, err)
	require.Empty(t, logs)

	// Head tags resolve to the indexed head, not the committed one.
	logs, err = api.GetLogs(t.Context(), filters.FilterCriteria{
		FromBlock: big.NewInt(8), ToBlock: big.NewInt(ethrpc.LatestBlockNumber.Int64()),
	})
	require.NoError(t, err)
	require.Len(t, logs, 1)

	// Earliest tag follows the retention floor as history is pruned.
	logs, err = api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(ethrpc.EarliestBlockNumber.Int64())})
	require.NoError(t, err)
	require.Len(t, logs, 4)
	// Unpruned, earliest is block 1 (not 0), so a full-width window from
	// genesis fits the range cap.
	head = maxBlocksForLogs
	store.SetLatestVersion(maxBlocksForLogs)
	logs, err = api.GetLogs(t.Context(), filters.FilterCriteria{
		FromBlock: big.NewInt(ethrpc.EarliestBlockNumber.Int64()), ToBlock: big.NewInt(maxBlocksForLogs),
	})
	require.NoError(t, err)
	require.Len(t, logs, 4)
	head = 20
	store.SetLatestVersion(9)
	require.NoError(t, store.PruneHistory(6))
	logs, err = api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(ethrpc.EarliestBlockNumber.Int64())})
	require.NoError(t, err)
	require.Len(t, logs, 1)
}

func TestGetLogsRejectsBoundsOutsideIndexedRange(t *testing.T) {
	store := filterFixtureStore(t)
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 20), store)}

	// An explicit toBlock between the indexed head and the committed head must
	// not be answered partially: the caller would advance past unseen logs.
	_, err := api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(8), ToBlock: big.NewInt(10)})
	require.ErrorIs(t, err, errLogRangeNotIndexed)
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(50)})
	require.ErrorIs(t, err, errLogRangeInverted)
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(50), ToBlock: big.NewInt(60)})
	require.ErrorIs(t, err, errLogRangeNotIndexed)
	blockHash := filterBlockHash(12)
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{BlockHash: &blockHash})
	require.ErrorIs(t, err, errLogRangeNotIndexed)

	// A pruned fromBlock is reported rather than silently skipped.
	require.NoError(t, store.PruneHistory(6))
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(5), ToBlock: big.NewInt(8)})
	require.ErrorIs(t, err, errLogRangePruned)
	blockHash = filterBlockHash(5)
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{BlockHash: &blockHash})
	require.ErrorIs(t, err, errLogRangePruned)
	logs, err := api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(6), ToBlock: big.NewInt(9)})
	require.NoError(t, err)
	require.Len(t, logs, 1)
}

// pruningReceiptStore prunes the underlying store the moment FilterLogs is
// called, after the RPC layer has already validated the range.
type pruningReceiptStore struct {
	*evmonly.MemoryReceiptStore
	pruneTo uint64
}

func (s pruningReceiptStore) FilterLogs(
	ctx context.Context,
	fromBlock, toBlock abevm.EvmHeight,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if err := s.PruneHistory(s.pruneTo); err != nil {
		return nil, err
	}
	return s.MemoryReceiptStore.FilterLogs(ctx, fromBlock, toBlock, crit, budget)
}

func TestGetLogsRejectsRangePrunedDuringQuery(t *testing.T) {
	store := pruningReceiptStore{MemoryReceiptStore: filterFixtureStore(t), pruneTo: 7}
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 9), store)}
	_, err := api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(5), ToBlock: big.NewInt(9)})
	require.ErrorIs(t, err, errLogRangePruned)

	logs, err := api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(7), ToBlock: big.NewInt(9)})
	require.NoError(t, err)
	require.Len(t, logs, 1)
}

func TestGetLogsRejectsBadRanges(t *testing.T) {
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 9), filterFixtureStore(t))}
	_, err := api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(8), ToBlock: big.NewInt(7)})
	require.ErrorIs(t, err, errLogRangeInverted)

	store := filterFixtureStore(t)
	require.NoError(t, store.SetLatestVersion(5000))
	api = &filterAPI{backend: withStore(filterFixtureBackend(t, 5000), store)}
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(2001)})
	require.ErrorIs(t, err, errLogRangeTooWide)
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(2000)})
	require.NoError(t, err)

	tooBig := new(big.Int).Lsh(big.NewInt(1), 70)
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: tooBig})
	require.ErrorContains(t, err, "exceeds int64")
}

func TestGetLogsEnforcesLogBudget(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	logs := make([]*evmtypes.Log, maxLogsPerQuery+1)
	for i := range logs {
		logs[i] = &evmtypes.Log{Address: filterContractA.Hex(), Index: uint32(i)} //nolint:gosec // small test count
	}
	hash := filterTxHash(1, 0)
	require.NoError(t, receiptfixture.SetReceiptsAtHeight(store, t.Context(), 0, nil, []receipttypes.ReceiptRecord{{
		TxHash:  hash,
		Receipt: &evmtypes.Receipt{TxHashHex: hash.Hex(), BlockNumber: 1, Logs: logs},
	}}))
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 1), store)}
	_, err := api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(1)})
	require.Error(t, err)
	require.ErrorContains(t, err, "filter logs")

	// Logs the topic-count rule excludes are never charged against the budget:
	// [null, null] wants at least two topics, and none of these has any.
	logs2, err := api.GetLogs(t.Context(), filters.FilterCriteria{
		FromBlock: big.NewInt(1),
		ToBlock:   big.NewInt(1),
		Topics:    [][]common.Hash{nil, nil},
	})
	require.NoError(t, err)
	require.Empty(t, logs2)
}

func TestGetLogsSurfacesStoreAndBlockErrors(t *testing.T) {
	boom := errors.New("boom")
	backend := filterFixtureBackend(t, 9)
	backend.block = func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return nil, boom
	}
	api := &filterAPI{backend: withStore(backend, filterFixtureStore(t))}
	_, err := api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(5), ToBlock: big.NewInt(5)})
	require.ErrorIs(t, err, boom)

	api = &filterAPI{backend: withStore(filterFixtureBackend(t, 9), logFailingStore{
		GigaReceiptStore: filterFixtureStore(t),
		err:              boom,
	})}
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(5), ToBlock: big.NewInt(5)})
	require.ErrorIs(t, err, boom)
}

// logFailingStore fails every FilterLogs with err.
type logFailingStore struct {
	receiptdb.GigaReceiptStore
	err error
}

func (s logFailingStore) FilterLogs(
	context.Context,
	abevm.EvmHeight,
	abevm.EvmHeight,
	filters.FilterCriteria,
	*logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	return nil, s.err
}

func TestGetLogsEndToEnd(t *testing.T) {
	handler, err := newHandler(withStore(filterFixtureBackend(t, 9), filterFixtureStore(t)), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got []*ethtypes.Log
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getLogs", map[string]any{
		"fromBlock": "0x1",
		"toBlock":   "0x9",
		"address":   filterContractA,
	}))
	require.Len(t, got, 3)
	require.Equal(t, filterBlockHash(5), got[0].BlockHash)
	require.Equal(t, uint(1), got[0].Index)
	require.Equal(t, filterBlockHash(8), got[2].BlockHash)

	got = nil
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getLogs", map[string]any{
		"blockHash": filterBlockHash(8),
		"topics":    []any{[]common.Hash{filterTopicX, filterTopicY}},
	}))
	require.Len(t, got, 1)
	require.Equal(t, filterTxHash(8, 0), got[0].TxHash)

	got = nil
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getLogs", map[string]any{
		"fromBlock": "0x6",
		"toBlock":   "0x7",
	}))
	require.NotNil(t, got)
	require.Empty(t, got)

	err = client.CallContext(t.Context(), &got, "eth_getLogs", map[string]any{
		"fromBlock": "0x8",
		"toBlock":   "0x7",
	})
	requireErrorCode(t, err, rpcerr.CodeInvalidParams)
}

// logHistory is an archive holding logs, which it answers FilterLogs from as an archive does, and whose first block
// is first.
type logHistory struct {
	archive.ArchivalReader
	logs  []*ethtypes.Log
	first abevm.EvmHeight
	head  abevm.EvmHeight
}

func (h logHistory) FirstBlock(context.Context) (abevm.EvmHeight, error) { return h.first, nil }

func (h logHistory) LatestBlock() abevm.EvmHeight { return h.head }

func (h logHistory) FilterLogs(
	_ context.Context,
	from abevm.EvmHeight,
	to abevm.EvmHeight,
	_ filters.FilterCriteria,
	yield func(*ethtypes.Log) error,
) error {
	for _, lg := range h.logs {
		height := abevm.EvmHeight(lg.BlockNumber)
		if height < from || height > to || height > h.head {
			continue
		}
		if err := yield(lg); err != nil {
			return err
		}
	}
	return nil
}

// archivedFixtureLogs returns the logs of the filter fixture's blocks 5 and 8, carrying the block hash and the
// block-wide index the archive stores.
func archivedFixtureLogs() []*ethtypes.Log {
	return []*ethtypes.Log{
		{Address: filterContractB, Topics: []common.Hash{filterTopicY}, Data: []byte{0}, BlockNumber: 5,
			BlockHash: filterBlockHash(5), TxHash: filterTxHash(5, 0), TxIndex: 0, Index: 0},
		{Address: filterContractA, Topics: []common.Hash{filterTopicX}, Data: []byte{1}, BlockNumber: 5,
			BlockHash: filterBlockHash(5), TxHash: filterTxHash(5, 1), TxIndex: 1, Index: 1},
		{Address: filterContractA, Topics: []common.Hash{filterTopicY}, Data: []byte{2}, BlockNumber: 5,
			BlockHash: filterBlockHash(5), TxHash: filterTxHash(5, 1), TxIndex: 1, Index: 2},
		{Address: filterContractA, Topics: []common.Hash{filterTopicX}, Data: []byte{0}, BlockNumber: 8,
			BlockHash: filterBlockHash(8), TxHash: filterTxHash(8, 0), TxIndex: 0, Index: 0},
	}
}

func TestGetLogsServesARangeBelowTheLocalFloorFromTheArchive(t *testing.T) {
	local := filterFixtureStore(t)
	require.NoError(t, local.SetEarliestVersion(6))
	backend := filterFixtureBackend(t, 9)
	// The backend no longer serves block 5, so a log that asked the backend for its block hash would fail.
	block := backend.block
	boom := errors.New("block 5 is pruned from the node")
	backend.block = func(ctx context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		if req.Height != nil && *req.Height == 5 {
			return nil, boom
		}
		return block(ctx, req)
	}
	api := &filterAPI{backend: withStore(backend, local), history: logHistory{logs: archivedFixtureLogs(), first: 1, head: 9}}
	// Block and state reads keep the local floor; only eth_getLogs reaches back into the archive.
	require.EqualValues(t, 6, earliestRetainedHeight(backend))
	earliest, _ := api.logIndexedRange(t.Context())
	require.EqualValues(t, 1, earliest)
	crit := filters.FilterCriteria{
		FromBlock: big.NewInt(1),
		ToBlock:   big.NewInt(9),
		Addresses: []common.Address{filterContractA},
	}

	got, err := api.GetLogs(t.Context(), crit)
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.Equal(t, filterBlockHash(5), got[0].BlockHash)
	require.Equal(t, uint(1), got[0].Index, "the block-wide index the receipt reports")
	require.Equal(t, uint(2), got[1].Index)
	require.Equal(t, filterBlockHash(8), got[2].BlockHash)

	// A range the archive does not reach is refused as pruned, not answered with an empty list.
	reaching := &filterAPI{backend: withStore(backend, local), history: logHistory{logs: archivedFixtureLogs(), first: 3, head: 9}}
	_, err = reaching.GetLogs(t.Context(), crit)
	require.ErrorIs(t, err, errLogRangePruned)
}

func TestGetLogsSplitsAtTheArchivesHead(t *testing.T) {
	local := filterFixtureStore(t)
	require.NoError(t, local.SetEarliestVersion(6))
	// The archive trails the local store: it holds blocks through 5, while the local store holds 6 through 9.
	history := logHistory{logs: archivedFixtureLogs(), first: 1, head: 5}
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 9), local), history: history}
	crit := filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(9), Addresses: []common.Address{filterContractA}}

	got, err := api.GetLogs(t.Context(), crit)
	require.NoError(t, err)
	require.Len(t, got, 3, "the archive's block 5 logs, then the local store's block 8 log")
	require.Equal(t, uint64(5), got[0].BlockNumber)
	require.Equal(t, uint64(8), got[2].BlockNumber, "the block above the archive's head is not dropped")
	require.Equal(t, filterBlockHash(8), got[2].BlockHash)
}

func TestGetLogsRefusesABlockNeitherArchivedNorRetained(t *testing.T) {
	local := filterFixtureStore(t)
	require.NoError(t, local.SetEarliestVersion(6))
	// The archive holds through block 2 and the local store starts at 6, so blocks 3 through 5 are in neither.
	history := logHistory{logs: archivedFixtureLogs(), first: 1, head: 2}
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 9), local), history: history}
	crit := filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(9)}

	_, err := api.GetLogs(t.Context(), crit)
	require.ErrorIs(t, err, errLogRangeNotIndexed)
	requireErrorCode(t, err, rpcerr.CodeResourceUnavailable)
	_, err = api.GetLogs(t.Context(), filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(2)})
	require.NoError(t, err, "a range the archive holds in full is still served")
}

// cancelSensitiveHistory is an archive whose first-block read fails once its context ends, as a client read does.
type cancelSensitiveHistory struct {
	logHistory
}

func (h cancelSensitiveHistory) FirstBlock(ctx context.Context) (abevm.EvmHeight, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return h.first, nil
}

func TestArchiveFirstBlockSurvivesACancelledRequest(t *testing.T) {
	local := filterFixtureStore(t)
	require.NoError(t, local.SetEarliestVersion(6))
	history := cancelSensitiveHistory{logHistory{logs: archivedFixtureLogs(), first: 1, head: 9}}
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 9), local), history: history}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	earliest, _ := api.logIndexedRange(cancelled)
	require.EqualValues(t, 1, earliest, "a cancelled request does not fail the read for the others")
	earliest, _ = api.logIndexedRange(t.Context())
	require.EqualValues(t, 1, earliest, "the next request gets the archive's first block without waiting out a retry")
}

// connectionErrorHistory is an archive whose scans fail with a connection error, as ClickHouse reports a cancelled
// scan.
type connectionErrorHistory struct {
	logHistory
}

func (connectionErrorHistory) FilterLogs(context.Context, abevm.EvmHeight, abevm.EvmHeight, filters.FilterCriteria,
	func(*ethtypes.Log) error) error {
	return errors.New("write: connection reset by peer")
}

func TestArchiveScanReportsARequestsCancellation(t *testing.T) {
	local := filterFixtureStore(t)
	require.NoError(t, local.SetEarliestVersion(6))
	api := &filterAPI{backend: withStore(filterFixtureBackend(t, 9), local), history: connectionErrorHistory{logHistory{first: 1, head: 9}}}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := api.archiveLogs(cancelled, filters.FilterCriteria{}, 1, 5, logfilter.NewLogBudget(10, logfilter.DefaultMaxLogBytes))
	require.ErrorIs(t, err, context.Canceled)

	_, err = api.archiveLogs(t.Context(), filters.FilterCriteria{}, 1, 5, logfilter.NewLogBudget(10, logfilter.DefaultMaxLogBytes))
	require.ErrorContains(t, err, "connection reset", "a scan the request did not cancel reports its own error")
}
