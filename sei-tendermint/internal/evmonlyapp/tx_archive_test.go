package evmonlyapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	evmonlyrpc "github.com/sei-protocol/sei-chain/giga/evmonly/rpc"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	rpccore "github.com/sei-protocol/sei-chain/sei-tendermint/internal/rpc/core"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// blockLookups is what the EVM-only JSON-RPC answers for a block and a set of transaction hashes.
type blockLookups struct {
	receipts []json.RawMessage
	txs      []json.RawMessage
	raws     []hexutil.Bytes
	// block is eth_getBlockByNumber's answer for the block, and listed the full transactions it lists.
	block  json.RawMessage
	listed []json.RawMessage
	// blockReceipts is eth_getBlockReceipts' answer for the block, and feeHistory eth_feeHistory's for it alone.
	blockReceipts json.RawMessage
	feeHistory    json.RawMessage
	// earliest is the number of the block eth_getBlockByNumber answers for the earliest tag.
	earliest hexutil.Uint64
	// logs, topicLogs and hashLogs are the block's logs eth_getLogs returns for its number, for its number and
	// loggingTopic, and for its hash.
	logs      json.RawMessage
	topicLogs json.RawMessage
	hashLogs  json.RawMessage
}

// loggingTopic is the topic the logging contract creation logs under.
var loggingTopic = common.HexToHash("0xaa")

// lookUpOverRPC serves env over the EVM-only JSON-RPC, wired as a node wires it, and returns its
// eth_getTransactionReceipt, eth_getTransactionByHash and eth_getRawTransactionByHash answers for each of hashes,
// its eth_getBlockByNumber, eth_getBlockReceipts, eth_feeHistory and eth_getLogs answers for block number, and the
// block it names earliest.
func lookUpOverRPC(ctx context.Context, env *rpccore.GigaEnvironment, number uint64, hashes []common.Hash) (blockLookups, error) {
	server, err := evmonlyrpc.Start(env, 0, 0, gigaconfig.DefaultConfig.RPC)
	if err != nil {
		return blockLookups{}, err
	}
	return scope.Run1(ctx, func(ctx context.Context, s scope.Scope) (blockLookups, error) {
		s.SpawnBg(func() error {
			if err := server.Serve(ctx); !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})
		defer server.Stop()
		client, err := ethrpc.DialHTTP(fmt.Sprintf("http://127.0.0.1:%d", server.Addr().(*net.TCPAddr).Port))
		if err != nil {
			return blockLookups{}, err
		}
		defer client.Close()

		got := blockLookups{
			receipts: make([]json.RawMessage, len(hashes)),
			txs:      make([]json.RawMessage, len(hashes)),
			raws:     make([]hexutil.Bytes, len(hashes)),
		}
		for i, hash := range hashes {
			if err := client.CallContext(ctx, &got.receipts[i], "eth_getTransactionReceipt", hash); err != nil {
				return got, fmt.Errorf("eth_getTransactionReceipt %s: %w", hash, err)
			}
			if err := client.CallContext(ctx, &got.txs[i], "eth_getTransactionByHash", hash); err != nil {
				return got, fmt.Errorf("eth_getTransactionByHash %s: %w", hash, err)
			}
			if err := client.CallContext(ctx, &got.raws[i], "eth_getRawTransactionByHash", hash); err != nil {
				return got, fmt.Errorf("eth_getRawTransactionByHash %s: %w", hash, err)
			}
		}
		if err := client.CallContext(ctx, &got.block, "eth_getBlockByNumber", hexutil.Uint64(number), true); err != nil {
			return got, fmt.Errorf("eth_getBlockByNumber %d: %w", number, err)
		}
		var block struct {
			Hash         common.Hash       `json:"hash"`
			Transactions []json.RawMessage `json:"transactions"`
		}
		if err := json.Unmarshal(got.block, &block); err != nil {
			return got, fmt.Errorf("decode block %d: %w", number, err)
		}
		got.listed = block.Transactions
		if err := client.CallContext(ctx, &got.blockReceipts, "eth_getBlockReceipts", hexutil.Uint64(number)); err != nil {
			return got, fmt.Errorf("eth_getBlockReceipts %d: %w", number, err)
		}
		if err := client.CallContext(ctx, &got.feeHistory, "eth_feeHistory", hexutil.Uint(1), hexutil.Uint64(number), []float64{25, 42, 50, 75}); err != nil {
			return got, fmt.Errorf("eth_feeHistory of block %d: %w", number, err)
		}
		var earliest struct {
			Number hexutil.Uint64 `json:"number"`
		}
		if err := client.CallContext(ctx, &earliest, "eth_getBlockByNumber", "earliest", false); err != nil {
			return got, fmt.Errorf("eth_getBlockByNumber earliest: %w", err)
		}
		got.earliest = earliest.Number
		byNumber := map[string]any{"fromBlock": hexutil.Uint64(number), "toBlock": hexutil.Uint64(number)}
		if err := client.CallContext(ctx, &got.logs, "eth_getLogs", byNumber); err != nil {
			return got, fmt.Errorf("eth_getLogs of block %d: %w", number, err)
		}
		byNumber["topics"] = [][]common.Hash{{loggingTopic}}
		if err := client.CallContext(ctx, &got.topicLogs, "eth_getLogs", byNumber); err != nil {
			return got, fmt.Errorf("eth_getLogs of block %d under topic %s: %w", number, loggingTopic, err)
		}
		if err := client.CallContext(ctx, &got.hashLogs, "eth_getLogs", map[string]any{"blockHash": block.Hash}); err != nil {
			return got, fmt.Errorf("eth_getLogs of block %s: %w", block.Hash, err)
		}
		return got, nil
	})
}

// finalizeRoadBlock writes to app's block store, as road block 1, a block of txs that keys[0], the committee's only
// validator, proposes, and finalizes it on app.
func finalizeRoadBlock(t *testing.T, app *evmOnlyApplication, keys []atypes.SecretKey, txs []abevm.RawTx) {
	t.Helper()
	registry, err := app.EpochRegistry()
	require.NoError(t, err)
	ep, err := registry.Epoch(0)
	require.NoError(t, err)
	payloadTxs := make([][]byte, len(txs))
	for i, tx := range txs {
		payloadTxs[i] = tx
	}
	payload, err := (atypes.PayloadBuilder{CreatedAt: time.Unix(1, 0), Txs: payloadTxs}).Build()
	require.NoError(t, err)
	lane := ep.Committee().Lanes().At(0)
	laneBlock := atypes.NewLaneBlock(ep.Committee().ChainID(), lane, atypes.LaneRangeOpt(utils.None[*atypes.CommitQC](), lane).Next(), atypes.LaneBlockHeaderHash{}, payload)
	laneQC := data.TestLaneQC(ep.EpochIndex(), keys, laneBlock.Header())
	view := atypes.ViewSpec{ConsensusSpec: atypes.ConsensusSpec{Epoch: ep, GenesisTimestamp: time.Unix(1, 0)}}
	proposal, err := atypes.NewProposal(keys[0], view, view.NextTimestamp(), map[atypes.LaneID]*atypes.LaneQC{lane: laneQC})
	require.NoError(t, err)
	prepareQC := atypes.BuildPrepareQC(keys, proposal.Proposal().Msg())
	commitQC := atypes.NewCommitQC([]*atypes.Signed[*atypes.CommitVote]{keys[0].Sign(atypes.NewCommitVote(prepareQC))})
	qc := atypes.NewFullCommitQC(commitQC, []*atypes.LaneBlockHeader{laneBlock.Header()})
	require.NoError(t, qc.Verify(ep, utils.None[*atypes.CommitQC]()))
	block := atypes.NewRoadBlock(qc, []*atypes.LaneBlock{laneBlock})
	require.NoError(t, app.storage.BlockStore().WriteBlock(t.Context(), block))
	header := block.Header()
	parsed, err := newTestSigner(evmOnlyTestChainID, 0).ParseTxs(txs)
	require.NoError(t, err)
	_, err = app.FinalizeBlock(t.Context(), abevm.FinalizeBlockReq{
		Height:     header.Height(),
		Time:       header.Timestamp(),
		Hash:       common.Hash(header.Hash()),
		ParentHash: common.Hash(header.ParentHash().Or(atypes.RoadBlockHeaderHash{})),
		Txs:        parsed,
	})
	require.NoError(t, err)
}

// A node serves a block's transactions, their receipts, their binary encodings and their logs from the archive once
// it no longer holds them, as it served them while it did.
func TestLookupsOfAPrunedBlockAreReadFromTheArchive(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := atypes.GenCommittee(rng, 1)
	validators := abevm.CommitteeWeights{keys[0].Public(): committee.Weight(keys[0].Public())}
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.HexToAddress("0x1000000000000000000000000000000000000001")
	app := openArchivedTestApp(t, emptyArchiveTestConfig(t), validators, GenesisAlloc{InitialHeight: 1,
		Accounts: map[common.Address]evmonly.GenesisAccount{sender: {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)}}})
	chainID := new(big.Int).SetUint64(evmOnlyTestChainID)
	signTyped := func(inner ethtypes.TxData) abevm.RawTx {
		signed, err := ethtypes.SignNewTx(key, ethtypes.LatestSignerForChainID(chainID), inner)
		require.NoError(t, err)
		return utils.OrPanic1(signed.MarshalBinary())
	}
	// The creation emits byte 0x42 under topic 0xaa, then a LOG0 with no data or topics.
	logging := []byte{0x60, 0x42, 0x60, 0x00, 0x53, 0x60, 0xaa, 0x60, 0x01, 0x60, 0x00, 0xa1, 0x60, 0, 0x60, 0, 0xa0, 0x00}
	txs := []abevm.RawTx{
		signedArchiveTestTx(t, key, 0, &recipient, nil),
		signedArchiveTestTx(t, key, 1, nil, logging),
		// The creation fails on the INVALID opcode.
		signedArchiveTestTx(t, key, 2, nil, []byte{0xfe}),
		signTyped(&ethtypes.DynamicFeeTx{ChainID: chainID, Nonce: 3, GasTipCap: big.NewInt(evmOnlyMinGasPrice),
			GasFeeCap: big.NewInt(4 * evmOnlyMinGasPrice), Gas: 21_000, To: &recipient, Value: big.NewInt(1)}),
		signTyped(&ethtypes.AccessListTx{ChainID: chainID, Nonce: 4, GasPrice: big.NewInt(2 * evmOnlyMinGasPrice),
			Gas: 30_000, To: &recipient, Value: big.NewInt(1),
			AccessList: ethtypes.AccessList{{Address: recipient, StorageKeys: []common.Hash{{0x01}}}}}),
	}
	hashes := make([]common.Hash, 0, len(txs)+1)
	for _, tx := range txs {
		hashes = append(hashes, tx.Hash())
	}
	unknown := common.Hash{0xee}
	hashes = append(hashes, unknown)

	finalizeRoadBlock(t, app, keys, txs)
	// A later block, so that block 1 can be pruned.
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2))
	awaitArchive(t, app, 2)
	local := app.storage.ReceiptDB()
	require.NoError(t, local.Flush())
	env := &rpccore.GigaEnvironment{
		Proxy:       abevm.NewProxy(app),
		ChainReader: app.storage.ChainReader(),
		GenDoc:      &types.GenesisDoc{ChainID: "tx-archive-test", InitialHeight: 1},
	}

	held, err := lookUpOverRPC(t.Context(), env, 1, hashes)
	require.NoError(t, err)
	require.Len(t, held.listed, len(txs), "every transaction of block 1 executed")
	statuses := []uint64{1, 1, 0, 1, 1}
	for i, tx := range txs {
		var receipt struct {
			Status          hexutil.Uint64  `json:"status"`
			ContractAddress *common.Address `json:"contractAddress"`
			Logs            []json.RawMessage
		}
		require.NoError(t, json.Unmarshal(held.receipts[i], &receipt), "transaction %d", i)
		require.Equal(t, statuses[i], uint64(receipt.Status), "transaction %d", i)
		require.Equal(t, hexutil.Bytes(tx), held.raws[i], "transaction %d is served as it was submitted", i)
		require.JSONEq(t, string(held.listed[i]), string(held.txs[i]), "transaction %d is served as its block lists it", i)
		if i == 1 {
			require.NotNil(t, receipt.ContractAddress, "the creation")
			require.NotEmpty(t, receipt.Logs, "the creation's logs")
		}
	}
	var topicLogs []ethtypes.Log
	require.NoError(t, json.Unmarshal(held.topicLogs, &topicLogs))
	require.Len(t, topicLogs, 1, "the creation's log is the block's only one under its topic")
	require.Equal(t, hashes[1], topicLogs[0].TxHash)
	require.JSONEq(t, string(held.logs), string(held.hashLogs), "the block's logs, by its hash")
	last := len(hashes) - 1
	require.Equal(t, "null", string(held.receipts[last]), "a receipt neither holds")
	require.Equal(t, "null", string(held.txs[last]), "a transaction neither holds")
	require.Empty(t, held.raws[last], "a transaction neither holds")

	require.NoError(t, local.SetPruningHeight(2))
	for _, tx := range txs {
		pruned, err := local.GetReceipt(sdk.Context{}.WithContext(t.Context()), tx.Hash())
		require.NoError(t, err)
		require.False(t, pruned.IsPresent(), "the node no longer holds block 1")
	}
	withoutArchive := bootstrap.NewChainReader(app.storage.BlockStore(), local, nil)
	_, err = withoutArchive.BlockByNumber(t.Context(), utils.Some[int64](1))
	require.ErrorIs(t, err, abevm.ErrPruned, "the node no longer holds block 1")

	archived, err := lookUpOverRPC(t.Context(), env, 1, hashes)
	require.NoError(t, err)
	for i := range hashes {
		require.JSONEq(t, string(held.receipts[i]), string(archived.receipts[i]), "receipt %d", i)
		require.JSONEq(t, string(held.txs[i]), string(archived.txs[i]), "transaction %d", i)
		require.Equal(t, held.raws[i], archived.raws[i], "binary transaction %d", i)
	}
	var logs []ethtypes.Log
	require.NoError(t, json.Unmarshal(archived.logs, &logs))
	topicless := logs[topicLogs[0].Index+1]
	require.Equal(t, hashes[1], topicless.TxHash)
	require.Equal(t, []common.Hash{}, topicless.Topics)
	require.JSONEq(t, string(held.logs), string(archived.logs), "the block's logs")
	require.JSONEq(t, string(held.topicLogs), string(archived.topicLogs), "the block's logs under a topic")
	require.JSONEq(t, string(held.hashLogs), string(archived.hashLogs), "the block's logs, by its hash")
	require.Len(t, archived.listed, len(held.listed))
	for i := range held.listed {
		require.JSONEq(t, string(held.listed[i]), string(archived.listed[i]), "listed transaction %d", i)
	}
	heldBlock, heldSize := withoutSize(t, held.block)
	archivedBlock, archivedSize := withoutSize(t, archived.block)
	require.Equal(t, heldBlock, archivedBlock, "the block, with its gas used and logs bloom")
	// This node measures the stored road block and the archive the block it serves, so only the size differs.
	require.NotZero(t, heldSize, "the block's size on this node")
	require.NotZero(t, archivedSize, "the block's size from the archive")
	require.JSONEq(t, string(held.blockReceipts), string(archived.blockReceipts), "the block's receipts")
	require.JSONEq(t, string(held.feeHistory), string(archived.feeHistory), "the block's fee history, with its rewards")
	require.Equal(t, hexutil.Uint64(1), archived.earliest, "the earliest block is the archive's first")
}

// withoutSize returns block, a JSON block, without its size, and that size.
func withoutSize(t *testing.T, block json.RawMessage) (map[string]any, hexutil.Uint64) {
	t.Helper()
	var fields map[string]any
	require.NoError(t, json.Unmarshal(block, &fields))
	var size hexutil.Uint64
	require.NoError(t, size.UnmarshalText([]byte(fields["size"].(string))))
	delete(fields, "size")
	return fields, size
}

// dialEVMOnlyRPC returns a test client for app's EVM-only JSON-RPC server.
func dialEVMOnlyRPC(t *testing.T, app *evmOnlyApplication) *ethrpc.Client {
	t.Helper()
	env := &rpccore.GigaEnvironment{
		Proxy:       abevm.NewProxy(app),
		ChainReader: app.storage.ChainReader(),
		GenDoc:      &types.GenesisDoc{ChainID: "tx-archive-test", InitialHeight: app.alloc.InitialHeight},
	}
	server, err := evmonlyrpc.Start(env, 0, 0, gigaconfig.DefaultConfig.RPC)
	require.NoError(t, err)
	served := scope.SpawnGlobal(server.Serve)
	t.Cleanup(func() {
		server.Stop()
		if err := served.Terminate(); !errors.Is(err, context.Canceled) {
			require.ErrorIs(t, err, http.ErrServerClosed)
		}
	})
	client, err := ethrpc.DialHTTP(fmt.Sprintf("http://127.0.0.1:%d", server.Addr().(*net.TCPAddr).Port))
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client
}

// callTrace is the part of go-ethereum's callTracer result the test reads.
type callTrace struct {
	GasUsed hexutil.Uint64 `json:"gasUsed"`
	Output  hexutil.Bytes  `json:"output"`
	Error   string         `json:"error"`
}

// A node traces, calls and estimates against a block whose transactions, receipts and state only the archive holds.
func TestTracesAndCallsOfABlockOnlyTheArchiveHolds(t *testing.T) {
	chain := newCounterChain(t)
	app := newArchivedTestApp(t, chain.alloc)
	chain.finalize(t, app)
	awaitArchive(t, app, 4)
	local := app.storage.ReceiptDB()
	require.NoError(t, local.Flush())
	require.NoError(t, local.SetPruningHeight(4))
	for height := int64(1); height <= 3; height++ {
		requireStateNotHeld(t, app, height)
		pruned, err := local.GetReceipt(sdk.Context{}.WithContext(t.Context()), chain.txs[height][0].Hash())
		require.NoError(t, err)
		require.False(t, pruned.IsPresent(), "the node no longer holds block %d", height)
	}
	client := dialEVMOnlyRPC(t, app)
	ctx := t.Context()
	callTracer := map[string]any{"tracer": "callTracer"}

	for height := int64(1); height <= 3; height++ {
		number := hexutil.Uint64(height) //nolint:gosec // G115: test heights are positive.
		gasUsed := make([]hexutil.Uint64, len(chain.txs[height]))
		for i, tx := range chain.txs[height] {
			var receipt struct {
				GasUsed hexutil.Uint64 `json:"gasUsed"`
			}
			require.NoError(t, client.CallContext(ctx, &receipt, "eth_getTransactionReceipt", tx.Hash()))
			gasUsed[i] = receipt.GasUsed
		}
		count := common.BigToHash(big.NewInt(height)).Bytes()

		type tracedTx struct {
			TxHash common.Hash `json:"txHash"`
			Result callTrace   `json:"result"`
		}
		var block, byHash []tracedTx
		require.NoError(t, client.CallContext(ctx, &block, "debug_traceBlockByNumber", number, callTracer), "block %d", height)
		require.NoError(t, client.CallContext(ctx, &byHash, "debug_traceBlockByHash", evmOnlyTestBlock(app, height).Hash, callTracer))
		require.Equal(t, block, byHash)
		require.Len(t, block, len(chain.txs[height]), "block %d", height)
		for i, traced := range block {
			require.Equal(t, chain.txs[height][i].Hash(), traced.TxHash, "transaction %d of block %d", i, height)
			require.Empty(t, traced.Result.Error, "transaction %d of block %d", i, height)
			require.Equal(t, gasUsed[i], traced.Result.GasUsed, "transaction %d of block %d", i, height)
		}
		require.Equal(t, hexutil.Bytes(count), block[0].Result.Output, "the count block %d left", height)

		for i, tx := range chain.txs[height] {
			var traced callTrace
			require.NoError(t, client.CallContext(ctx, &traced, "debug_traceTransaction", tx.Hash(), callTracer))
			require.Equal(t, gasUsed[i], traced.GasUsed, "transaction %d of block %d", i, height)
		}
		var prestate map[common.Address]struct {
			Nonce   uint64                      `json:"nonce"`
			Storage map[common.Hash]common.Hash `json:"storage"`
		}
		require.NoError(t, client.CallContext(ctx, &prestate, "debug_traceTransaction", chain.txs[height][0].Hash(),
			map[string]any{"tracer": "prestateTracer"}))
		require.Equal(t, common.BigToHash(big.NewInt(height-1)), prestate[chain.counter].Storage[common.Hash{}],
			"the count before block %d", height)
		require.Equal(t, uint64(2*(height-1)), prestate[chain.sender].Nonce, "the sender's nonce before block %d", height) //nolint:gosec // G115: test heights are positive.
	}

	for height := int64(1); height <= 3; height++ {
		number := hexutil.Uint64(height) //nolint:gosec // G115: test heights are positive.
		call := map[string]any{"from": chain.sender, "to": chain.counter}
		var output hexutil.Bytes
		require.NoError(t, client.CallContext(ctx, &output, "eth_call", call, number), "call after block %d", height)
		require.Equal(t, hexutil.Bytes(common.BigToHash(big.NewInt(height+1)).Bytes()), output, "the count after block %d, plus one", height)
		var gas hexutil.Uint64
		require.NoError(t, client.CallContext(ctx, &gas, "eth_estimateGas", call, number), "gas estimate after block %d", height)
		require.Greater(t, uint64(gas), uint64(21_000))
		var list struct {
			AccessList ethtypes.AccessList `json:"accessList"`
		}
		require.NoError(t, client.CallContext(ctx, &list, "eth_createAccessList", call, number), "access list after block %d", height)
		require.Equal(t, ethtypes.AccessList{{Address: chain.counter, StorageKeys: []common.Hash{{}}}}, list.AccessList)
		var traced callTrace
		require.NoError(t, client.CallContext(ctx, &traced, "debug_traceCall", call, number, callTracer), "traced call after block %d", height)
		require.Equal(t, output, traced.Output)
	}
}

func TestMidChainArchiveReplaysAContractDeployedBeforeArchival(t *testing.T) {
	key := newEVMOnlyTestKey()
	sender := crypto.PubkeyToAddress(key.PublicKey)
	counter := common.Address{0xc0}
	app := openArchivedTestApp(t, midChainArchive(t), nil, GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		sender:  {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
		counter: {Code: counterCode},
	}})
	var tx abevm.RawTx
	for height := int64(1); height <= 5; height++ {
		var txs []abevm.RawTx
		if height == 3 || height == 4 {
			tx = signedArchiveTestTx(t, key, uint64(height-3), &counter, nil) //nolint:gosec // G115: heights 3 and 4.
			txs = append(txs, tx)
		}
		finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, height, txs...))
	}
	awaitArchive(t, app, 5)
	requireStateNotHeld(t, app, 3)
	// Block 3 changed the contract balance and storage but did not deploy its code.
	msg := callMessage(sender, &counter)
	result, err := app.EvmCallAt(t.Context(), msg, traceTestHeader(3, evmOnlyTestBlock(app, 2).Hash), abevm.CallOverrides{})
	require.NoError(t, err)
	require.Equal(t, common.BigToHash(big.NewInt(2)).Bytes(), result.ReturnData)
	parent := evmOnlyTestBlock(app, 3).Hash
	state, err := app.EvmStateBeforeTx(t.Context(), traceTestHeader(4, parent), nil)
	require.NoError(t, err)
	defer state.Close()
	require.Equal(t, parent, state.GetState(params.HistoryStorageAddress, common.BigToHash(big.NewInt(3))))
	require.Equal(t, common.BigToHash(big.NewInt(1)), state.GetState(counter, common.Hash{}))
	require.Equal(t, counterCode, state.GetCode(counter))
	require.NoError(t, state.Error())

	client := dialEVMOnlyRPC(t, app)
	tracer := map[string]any{"tracer": "callTracer"}
	var traced callTrace
	require.NoError(t, client.CallContext(t.Context(), &traced, "debug_traceTransaction", tx.Hash(), tracer))
	require.Empty(t, traced.Error)
	require.Equal(t, hexutil.Bytes(result.ReturnData), traced.Output)
	var call callTrace
	require.NoError(t, client.CallContext(t.Context(), &call, "debug_traceCall", map[string]any{"from": sender, "to": counter}, "0x3", tracer))
	require.Empty(t, call.Error)
	require.Equal(t, traced.Output, call.Output)
}

func TestMidChainArchiveTracesReportUnavailableState(t *testing.T) {
	chain := newCounterChain(t)
	// The archive starts at 3. This sender's first archived balance and nonce are from block 4.
	key := newEVMOnlyTestKey()
	sender := crypto.PubkeyToAddress(key.PublicKey)
	chain.alloc.Accounts[sender] = evmonly.GenesisAccount{Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)}
	chain.txs[4] = []abevm.RawTx{signedArchiveTestTx(t, key, 0, &chain.counter, nil)}
	app := openArchivedTestApp(t, midChainArchive(t), nil, chain.alloc)
	chain.finalize(t, app)
	awaitArchive(t, app, 4)
	requireStateNotHeld(t, app, 3)
	local := app.storage.ReceiptDB()
	require.NoError(t, local.Flush())
	require.NoError(t, local.SetPruningHeight(4))
	client := dialEVMOnlyRPC(t, app)

	// A call on the state after block 3 succeeds even though replaying block 3 needs block 2.
	var output hexutil.Bytes
	call := map[string]any{"from": chain.sender, "to": chain.counter}
	require.NoError(t, client.CallContext(t.Context(), &output, "eth_call", call, "earliest"))
	require.Equal(t, hexutil.Bytes(common.BigToHash(big.NewInt(4)).Bytes()), output)
	tracer := map[string]any{"tracer": "callTracer"}
	var traced callTrace
	require.NoError(t, client.CallContext(t.Context(), &traced, "debug_traceCall", call, "earliest", tracer))
	require.Equal(t, output, traced.Output)

	unavailable := func(method string, args ...any) {
		t.Helper()
		var result json.RawMessage
		err := client.CallContext(t.Context(), &result, method, args...)
		rpcErr, ok := errors.AsType[ethrpc.Error](err)
		require.True(t, ok, "%s: %v", method, err)
		require.Equal(t, rpcerr.CodeResourceUnavailable, rpcErr.ErrorCode(), "%s: %v", method, err)
		require.Empty(t, result)
	}
	unavailable("debug_traceBlockByNumber", "0x2", tracer)
	unavailable("debug_traceBlockByNumber", "earliest", tracer)
	unavailable("debug_traceBlockByNumber", "0x3", tracer)
	unavailable("debug_traceTransaction", chain.txs[3][0].Hash(), tracer)

	// Block 3 is available, but its state cannot answer reads of the second sender.
	transfer := map[string]any{"from": chain.sender, "to": sender, "value": "0x1"}
	unavailable("debug_traceCall", transfer, "0x3", tracer)
	unavailable("debug_traceTransaction", chain.txs[4][0].Hash(), tracer)
	unavailable("debug_traceBlockByNumber", "0x4", tracer)
	unavailable("debug_traceBlockByHash", evmOnlyTestBlock(app, 4).Hash, tracer)
}
