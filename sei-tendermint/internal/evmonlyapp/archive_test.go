package evmonlyapp

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"math/rand/v2"

	filters "github.com/ethereum/go-ethereum/eth/filters"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/testutil"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/archive/chstore"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestMain(m *testing.M) { os.Exit(clickhouse.RunTests(m)) }

// archiveTestDatabase is the ClickHouse database the archive of a test application is in.
const archiveTestDatabase = "sei_archive_evmonlyapp_test"

// dropArchiveTestDatabase drops the archive test database from the ClickHouse server of cfg.
func dropArchiveTestDatabase(t *testing.T, cfg clickhouse.Config) {
	t.Helper()
	cfg.Database = "default"
	client, err := clickhouse.Open(cfg, clickhouse.Options{})
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.Do(context.Background(), ch.Query{Body: "DROP DATABASE IF EXISTS " + archiveTestDatabase + " SYNC"}))
}

// emptyArchiveTestConfig returns the config of an empty archive on the package's ClickHouse server, which is
// dropped when the test ends.
func emptyArchiveTestConfig(t *testing.T) clickhouse.Config {
	t.Helper()
	addr, password := clickhouse.TestServer(t)
	archiveConfig := clickhouse.Config{Addr: addr, Database: archiveTestDatabase, User: "default", Password: password}
	dropArchiveTestDatabase(t, archiveConfig)
	t.Cleanup(func() { dropArchiveTestDatabase(t, archiveConfig) })
	return archiveConfig
}

// newArchivedTestApp returns an initialized application of a chain with alloc, which writes its blocks to an
// empty archive on the package's ClickHouse server and holds the state after its newest block only.
func newArchivedTestApp(t *testing.T, alloc GenesisAlloc) *evmOnlyApplication {
	t.Helper()
	return openArchivedTestApp(t, emptyArchiveTestConfig(t), nil, alloc)
}

// openArchivedTestApp returns an initialized application of a chain with alloc and the genesis validators
// evmOnlyTestGenesisValidators makes of validators, which writes its blocks to the archive in archiveConfig and
// holds the state after its newest block only.
func openArchivedTestApp(t *testing.T, archiveConfig clickhouse.Config, validators abevm.CommitteeWeights, alloc GenesisAlloc) *evmOnlyApplication {
	t.Helper()
	storageConfig, err := seidbconfig.AutobahnStorageConfig(t.TempDir())
	require.NoError(t, err)
	storageConfig.ArchiveConfig = &archiveConfig
	storage := openEVMOnlyTestStorage(t, storageConfig)
	app, err := NewEVMOnlyApplication(
		evmOnlyTestChainID,
		storage,
		openEVMOnlyTestEpochs(t, storage, validators, 1),
		gigaconfig.DefaultConfig.Execution,
		utils.None[precompiles.Registry](),
		alloc,
		utils.None[string](),
	)
	require.NoError(t, err)
	t.Cleanup(func() { closeEVMOnlyTestApp(t, app, storage) })
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	return app.(*evmOnlyApplication)
}

// signedArchiveTestTx signs key's transaction nonce, which sends 1 wei to to, or to the contract that data
// creates when to is nil.
func signedArchiveTestTx(t *testing.T, key *ecdsa.PrivateKey, nonce uint64, to *common.Address, data []byte) []byte {
	t.Helper()
	tx := ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    nonce,
		GasPrice: big.NewInt(evmOnlyMinGasPrice),
		Gas:      200_000,
		To:       to,
		Value:    big.NewInt(1),
		Data:     data,
	})
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)), key)
	require.NoError(t, err)
	raw, err := signed.MarshalBinary()
	require.NoError(t, err)
	return raw
}

// awaitArchive waits until app's archive holds every block up to block.
func awaitArchive(t *testing.T, app *evmOnlyApplication, block uint64) {
	t.Helper()
	require.NoError(t, app.AwaitCommits())
	require.Eventually(t, func() bool { return app.storage.Archive().LatestBlock() >= block },
		30*time.Second, 50*time.Millisecond, "the archive holds block %d", block)
}

// A node serves the state after a block it no longer holds from the archive, as it served it after the block.
func TestStateAtAPrunedHeightIsReadFromTheArchive(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.HexToAddress("0x1000000000000000000000000000000000000001")
	contract, slot := common.Address{0xc0}, common.Hash{0x02}
	app := newArchivedTestApp(t, GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		sender:   {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
		contract: genesisTestContract(),
	}})

	type state struct {
		senderNonce                     uint64
		senderBalance, recipientBalance uint256.Int
		code                            []byte
		value                           common.Hash
	}
	observe := func() state {
		return state{
			senderNonce:      app.EvmNonce(sender),
			senderBalance:    app.EvmBalance(sender),
			recipientBalance: app.EvmBalance(recipient),
			code:             app.EvmCode(contract),
			value:            app.EvmStorage(contract, slot),
		}
	}
	// after[n] is the state after block n.
	after := []state{{}}
	for height := int64(1); height <= 3; height++ {
		tx := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, uint64(height-1)) //nolint:gosec // G115: test heights are positive.
		finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, height, tx))
		after = append(after, observe())
	}
	awaitArchive(t, app, 3)

	for height := int64(1); height <= 2; height++ {
		requireStateNotHeld(t, app, height)
		want := after[height]

		nonce, err := app.EvmNonceAt(sender, height)
		require.NoError(t, err)
		require.Equal(t, want.senderNonce, nonce, "sender nonce after block %d", height)
		balance, err := app.EvmBalanceAt(sender, height)
		require.NoError(t, err)
		require.Equal(t, want.senderBalance, balance, "sender balance after block %d", height)
		balance, err = app.EvmBalanceAt(recipient, height)
		require.NoError(t, err)
		require.Equal(t, want.recipientBalance, balance, "recipient balance after block %d", height)
		code, err := app.EvmCodeAt(contract, height)
		require.NoError(t, err)
		require.Equal(t, want.code, code, "contract code after block %d", height)
		value, err := app.EvmStorageAt(contract, slot, height)
		require.NoError(t, err)
		require.Equal(t, want.value, value, "contract slot after block %d", height)
	}

	// No block changed this account, so it holds after block 1 the empty state the chain started with.
	nonce, err := app.EvmNonceAt(common.Address{0xaa}, 1)
	require.NoError(t, err)
	require.Zero(t, nonce)
	code, err := app.EvmCodeAt(sender, 1)
	require.NoError(t, err)
	require.Nil(t, code, "an account without code")

	_, err = app.EvmBalanceAt(sender, 0)
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.ErrorContains(t, err, "the EVM state after block 0 is held neither by this node nor by the archive")
}

// An account or slot that a block after height first sets holds the empty state after height, as the archive serves
// it from the state that block replaced.
func TestStateFirstSetAfterAPrunedHeightIsEmptyThere(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	app := newArchivedTestApp(t, GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		sender: {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
	}})
	funded, contract, slot := common.Address{0xf0}, crypto.CreateAddress(sender, 2), common.BigToHash(big.NewInt(2))
	// Sets slot to 1, then deploys evmOnlyTestInitCode's contract.
	initCode := append([]byte{0x60, 0x01, 0x60, 0x02, 0x55}, evmOnlyTestInitCode...)

	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1, signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 0)))
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2,
		signedArchiveTestTx(t, key, 1, &funded, nil),
		signedArchiveTestTx(t, key, 2, nil, initCode)))
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 3))
	awaitArchive(t, app, 3)

	// Block 2 set them.
	balance, err := app.EvmBalanceAt(funded, 2)
	require.NoError(t, err)
	require.Equal(t, *uint256.NewInt(1), balance)
	code, err := app.EvmCodeAt(contract, 2)
	require.NoError(t, err)
	require.Equal(t, []byte{0xfe}, code)
	value, err := app.EvmStorageAt(contract, slot, 2)
	require.NoError(t, err)
	require.Equal(t, common.BigToHash(big.NewInt(1)), value)

	balance, err = app.EvmBalanceAt(funded, 1)
	require.NoError(t, err)
	require.Zero(t, balance.Sign(), "a balance first credited in block 2")
	nonce, err := app.EvmNonceAt(contract, 1)
	require.NoError(t, err)
	require.Zero(t, nonce, "an account created in block 2")
	code, err = app.EvmCodeAt(contract, 1)
	require.NoError(t, err)
	require.Nil(t, code, "a contract created in block 2")
	value, err = app.EvmStorageAt(contract, slot, 1)
	require.NoError(t, err)
	require.Zero(t, value, "a slot first set in block 2")
}

// For every earlier height the archive serves the state the node held right after that block, across blocks whose
// transactions write one account or slot more than once, write it back to its old value, clear it, or write nothing,
// and across the begin-block writes of the EIP-2935 history contract.
func TestArchivedStateMatchesTheStateEveryBlockLeft(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.Address{0xf0}
	contract := crypto.CreateAddress(sender, 0)
	slot := common.Hash{31: 0x01}
	app := newArchivedTestApp(t, GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		sender: {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
	}})

	// The runtime code stores the first word of its calldata at slot 1; the init code returns it.
	runtime := []byte{0x60, 0x00, 0x35, 0x60, 0x01, 0x55, 0x00}
	deploy := append([]byte{0x60, 0x07, 0x60, 0x0c, 0x60, 0x00, 0x39, 0x60, 0x07, 0x60, 0x00, 0xf3}, runtime...)
	nonce := uint64(0)
	send := func(to *common.Address, data []byte) abevm.RawTx {
		raw := signedArchiveTestTx(t, key, nonce, to, data)
		nonce++
		return raw
	}
	set := func(v byte) abevm.RawTx { return send(&contract, common.LeftPadBytes([]byte{v}, common.HashLength)) }
	blocks := [][]abevm.RawTx{
		{send(nil, deploy)},
		{set(0x11), set(0x22), send(&recipient, nil), send(&recipient, nil)},
		{set(0x33), set(0x22)}, // writes the slot and writes it back
		{},
		{set(0)}, // clears it
		{set(0x55), send(&recipient, nil)},
		{},
		{set(0x66)},
	}

	type state struct {
		senderNonce                                      uint64
		senderBalance, recipientBalance, contractBalance uint256.Int
		code                                             []byte
		value                                            common.Hash
		history                                          []common.Hash
	}
	// One history slot per block, which the begin of each block writes.
	historySlots := len(blocks) + 1
	observe := func() state {
		st := state{
			senderNonce:      app.EvmNonce(sender),
			senderBalance:    app.EvmBalance(sender),
			recipientBalance: app.EvmBalance(recipient),
			contractBalance:  app.EvmBalance(contract),
			code:             app.EvmCode(contract),
			value:            app.EvmStorage(contract, slot),
		}
		for i := range historySlots {
			st.history = append(st.history, app.EvmStorage(params.HistoryStorageAddress, common.BigToHash(big.NewInt(int64(i)))))
		}
		return st
	}
	after := []state{{}}
	for i, txs := range blocks {
		finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, int64(i+1), txs...))
		after = append(after, observe())
	}
	last := len(blocks)
	awaitArchive(t, app, uint64(last))

	written := 0
	for h := 1; h < last; h++ {
		want := after[h]
		got := state{}
		got.senderNonce, err = app.EvmNonceAt(sender, int64(h))
		require.NoError(t, err, "height %d", h)
		got.senderBalance, err = app.EvmBalanceAt(sender, int64(h))
		require.NoError(t, err, "height %d", h)
		got.recipientBalance, err = app.EvmBalanceAt(recipient, int64(h))
		require.NoError(t, err, "height %d", h)
		got.contractBalance, err = app.EvmBalanceAt(contract, int64(h))
		require.NoError(t, err, "height %d", h)
		got.code, err = app.EvmCodeAt(contract, int64(h))
		require.NoError(t, err, "height %d", h)
		got.value, err = app.EvmStorageAt(contract, slot, int64(h))
		require.NoError(t, err, "height %d", h)
		for i := range historySlots {
			v, err := app.EvmStorageAt(params.HistoryStorageAddress, common.BigToHash(big.NewInt(int64(i))), int64(h))
			require.NoError(t, err, "height %d history slot %d", h, i)
			got.history = append(got.history, v)
			if v != (common.Hash{}) {
				written++
			}
		}
		require.Equal(t, want, got, "the state after block %d", h)
	}
	// The comparison must cover real begin-block writes and real transaction writes, not only zeros.
	require.Positive(t, written, "the history contract held block hashes at some pruned height")
	require.NotEqual(t, after[1].value, after[2].value, "block 2 writes the slot")
	require.Equal(t, after[2].value, after[3].value, "block 3 writes the slot back to what it held")
	require.NotEqual(t, after[4].value, after[5].value, "block 5 clears the slot")
	require.Zero(t, after[5].value.Big().Sign())
}

// An archive that starts after the chain's first block does not hold the state before that block. It serves
// what no block it holds changed from this node's state after its newest block, and what a block it holds changed
// from the state that block replaced.
func TestStateFromAnArchiveThatStartsAfterTheChain(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	contract, slot, funded := common.Address{0xc0}, common.Hash{0x02}, common.Address{0xf0}
	archiveConfig := midChainArchive(t)
	app := openArchivedTestApp(t, archiveConfig, nil, GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		sender:   {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
		contract: genesisTestContract(),
	}})

	for height := int64(1); height <= 3; height++ {
		tx := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, uint64(height-1)) //nolint:gosec // G115: test heights are positive.
		finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, height, tx))
	}
	senderNonce := app.EvmNonce(sender)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 4, signedArchiveTestTx(t, key, 3, &funded, nil)))
	awaitArchive(t, app, 4)

	nonce, err := app.EvmNonceAt(sender, 3)
	require.NoError(t, err)
	require.Equal(t, senderNonce, nonce, "a nonce block 3 changed")

	code, err := app.EvmCodeAt(contract, 3)
	require.NoError(t, err)
	require.Equal(t, genesisTestCode, code, "code no block the archive holds changed")
	value, err := app.EvmStorageAt(contract, slot, 3)
	require.NoError(t, err)
	require.Equal(t, common.Hash{0x01}, value, "a slot no block the archive holds changed")

	balance, err := app.EvmBalanceAt(funded, 3)
	require.NoError(t, err)
	require.Zero(t, balance.Sign(), "a balance first credited in block 4, which the archive holds")
	_, err = app.EvmNonceAt(sender, 2)
	require.ErrorIs(t, err, abevm.ErrPruned, "a block before the archive's first")
}

func midChainArchive(t *testing.T) clickhouse.Config {
	t.Helper()
	archiveConfig := emptyArchiveTestConfig(t)
	// The archive starts at block 3, as one enabled on a node that has executed blocks 1 and 2 does.
	exporter, err := chstore.StartExporter(t.Context(), archiveConfig, evmOnlyTestChainID, 3, nil)
	require.NoError(t, err)
	require.NoError(t, exporter.Close())
	return archiveConfig
}

// requireStateNotHeld requires that app's state DB no longer holds the state after height.
func requireStateNotHeld(t *testing.T, app *evmOnlyApplication, height int64) {
	t.Helper()
	view := app.storage.StateDB().OpenView()
	defer view.Close()
	require.NotEqual(t, height, view.GetBlockHeight(), "the node holds the state after block %d", height)
	_, held := app.storage.StateDB().OpenViewAt(height)
	require.False(t, held, "the node holds the state after block %d", height)
}

// newHistoryTestApp returns an initialized application of a chain with alloc, which holds the state after every
// block it executes and writes to no archive.
func newHistoryTestApp(t *testing.T, alloc GenesisAlloc) *evmOnlyApplication {
	t.Helper()
	storageConfig, err := seidbconfig.AutobahnStorageConfig(t.TempDir())
	require.NoError(t, err)
	storageConfig.WithFullNodeMode()
	storage := openEVMOnlyTestStorage(t, storageConfig)
	app, err := NewEVMOnlyApplication(
		evmOnlyTestChainID,
		storage,
		openEVMOnlyTestEpochs(t, storage, nil, 1),
		gigaconfig.DefaultConfig.Execution,
		utils.None[precompiles.Registry](),
		alloc,
		utils.None[string](),
	)
	require.NoError(t, err)
	t.Cleanup(func() { closeEVMOnlyTestApp(t, app, storage) })
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	return app.(*evmOnlyApplication)
}

// counterCode increments slot 0 and returns its new value: PUSH1 0, SLOAD, PUSH1 1, ADD, DUP1, PUSH1 0, SSTORE,
// PUSH1 0, MSTORE, PUSH1 32, PUSH1 0, RETURN.
var counterCode = []byte{0x60, 0x00, 0x54, 0x60, 0x01, 0x01, 0x80, 0x60, 0x00, 0x55, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3}

// tracedState contains the account and contract values compared during replay.
type tracedState struct {
	senderNonce                        uint64
	senderBalance, recipientBalance    *uint256.Int
	collectorBalance                   *uint256.Int
	count                              common.Hash
	code                               []byte
	codeHash                           common.Hash
	recipientExists, nonexistentExists bool
}

// counterChain increments a contract and transfers one wei in each of the
// first three blocks. Block four advances the live state beyond them.
type counterChain struct {
	alloc                      GenesisAlloc
	sender, recipient, counter common.Address
	txs                        [5][]abevm.RawTx // indexed by height
}

func newCounterChain(t *testing.T) *counterChain {
	t.Helper()
	key := newEVMOnlyTestKey()
	c := &counterChain{
		sender:    crypto.PubkeyToAddress(key.PublicKey),
		recipient: common.HexToAddress("0x1000000000000000000000000000000000000001"),
		counter:   common.Address{0xc0},
	}
	c.alloc = GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		c.sender:  {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
		c.counter: {Code: counterCode},
	}}
	for height := uint64(1); height <= 3; height++ {
		nonce := 2 * (height - 1)
		c.txs[height] = []abevm.RawTx{
			signedArchiveTestTx(t, key, nonce, &c.counter, nil),
			signedArchiveTestTx(t, key, nonce+1, &c.recipient, nil),
		}
	}
	return c
}

func (c *counterChain) finalize(t *testing.T, apps ...*evmOnlyApplication) {
	t.Helper()
	for height := int64(1); height <= 4; height++ {
		for _, app := range apps {
			finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, height, c.txs[height]...))
		}
	}
}

// readTracedState reads the sender, recipient, counter and fee collector.
func (c *counterChain) readTracedState(state *abevm.StateHandle) tracedState {
	return tracedState{
		senderNonce:       state.GetNonce(c.sender),
		senderBalance:     state.GetBalance(c.sender),
		recipientBalance:  state.GetBalance(c.recipient),
		collectorBalance:  state.GetBalance(evmonly.FeeCollectorAddress),
		count:             state.GetState(c.counter, common.Hash{}),
		code:              state.GetCode(c.counter),
		codeHash:          state.GetCodeHash(c.counter),
		recipientExists:   state.Exist(c.recipient),
		nonexistentExists: state.Exist(common.Address{0xaa}),
	}
}

// Archive-backed execution at a pruned height must match a node that kept the state.
func TestExecutionAtAPrunedHeightReadsTheArchive(t *testing.T) {
	chain := newCounterChain(t)
	archived := newArchivedTestApp(t, chain.alloc)
	reference := newHistoryTestApp(t, chain.alloc)
	chain.finalize(t, archived, reference)
	awaitArchive(t, archived, 4)
	reference.storage.StateDB().HistoricalStateDB().WaitForPendingWrites()
	header := func(height int64) abevm.BlockRef {
		if height == chain.alloc.InitialHeight {
			return traceTestHeader(height, common.Hash{})
		}
		return traceTestHeader(height, evmOnlyTestBlock(archived, height-1).Hash)
	}

	for height := int64(1); height <= 3; height++ {
		requireStateNotHeld(t, archived, height)
		block := header(height)
		msg := callMessage(chain.sender, &chain.counter)

		want, err := reference.EvmCallAt(t.Context(), msg, block, abevm.CallOverrides{})
		require.NoError(t, err)
		require.Equal(t, common.BigToHash(big.NewInt(height+1)).Bytes(), want.ReturnData, "the count after block %d, plus one", height)
		got, err := archived.EvmCallAt(t.Context(), msg, block, abevm.CallOverrides{})
		require.NoError(t, err, "call after block %d", height)
		require.Equal(t, want, got, "call after block %d", height)

		wantGas, wantRevert, err := reference.EvmEstimateGasAt(t.Context(), msg, 0, block, abevm.CallOverrides{})
		require.NoError(t, err)
		gotGas, gotRevert, err := archived.EvmEstimateGasAt(t.Context(), msg, 0, block, abevm.CallOverrides{})
		require.NoError(t, err, "gas estimate after block %d", height)
		require.Equal(t, wantGas, gotGas, "gas estimate after block %d", height)
		require.Equal(t, wantRevert, gotRevert, "gas estimate after block %d", height)

		wantList, wantResult, err := reference.EvmCreateAccessListAt(t.Context(), msg, block)
		require.NoError(t, err)
		gotList, gotResult, err := archived.EvmCreateAccessListAt(t.Context(), msg, block)
		require.NoError(t, err, "access list after block %d", height)
		require.Equal(t, wantList, gotList, "access list after block %d", height)
		require.Equal(t, wantResult, gotResult, "access list after block %d", height)

		chain.requireSameTracedState(t, fmt.Sprintf("the state after block %d", height),
			func(app *evmOnlyApplication) (*abevm.StateHandle, error) { return app.EvmStateAt(t.Context(), height) },
			reference, archived)
	}

	for height := int64(1); height <= 3; height++ {
		txs := chain.txs[height]
		for prefix := 0; prefix <= len(txs); prefix++ {
			chain.requireSameTracedState(t, fmt.Sprintf("the state before transaction %d of block %d", prefix, height),
				func(app *evmOnlyApplication) (*abevm.StateHandle, error) {
					return app.EvmStateBeforeTx(t.Context(), header(height), txs[:prefix])
				},
				reference, archived)
		}
	}

	_, err := archived.EvmCallAt(t.Context(), callMessage(chain.sender, &chain.counter), traceTestHeader(0, common.Hash{}), abevm.CallOverrides{})
	require.ErrorIs(t, err, abevm.ErrPruned, "the state before the archive's first block")
}

// requireSameTracedState compares the replay state on the reference and archive nodes.
func (c *counterChain) requireSameTracedState(
	t *testing.T,
	about string,
	open func(*evmOnlyApplication) (*abevm.StateHandle, error),
	reference, archived *evmOnlyApplication,
) {
	t.Helper()
	want, err := open(reference)
	require.NoError(t, err, about)
	defer want.Close()
	got, err := open(archived)
	require.NoError(t, err, about)
	defer got.Close()
	require.Equal(t, c.readTracedState(want), c.readTracedState(got), about)
	require.NoError(t, want.Error(), about)
	require.NoError(t, got.Error(), about)
}

// The archive serves the receipts and stats of a block the node no longer holds as the node served them before.
func TestReceiptsOfAPrunedBlockAreReadFromTheArchive(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.HexToAddress("0x1000000000000000000000000000000000000001")
	app := newArchivedTestApp(t, GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		sender: {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
	}})
	// logging creates a contract without code that logs byte 0x42 under topic 0xaa: PUSH1 0x42, PUSH1 0, MSTORE8,
	// PUSH1 0xaa, PUSH1 1, PUSH1 0, LOG1, STOP.
	logging := []byte{0x60, 0x42, 0x60, 0x00, 0x53, 0x60, 0xaa, 0x60, 0x01, 0x60, 0x00, 0xa1, 0x00}
	txs := []abevm.RawTx{
		signedArchiveTestTx(t, key, 0, &recipient, nil),
		signedArchiveTestTx(t, key, 1, nil, logging),
		// The creation fails on the INVALID opcode.
		signedArchiveTestTx(t, key, 2, nil, []byte{0xfe}),
	}
	block := evmOnlyTestBlock(app, 1, txs...)
	finalizeEVMOnlyTestBlock(t, app, block)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2))
	awaitArchive(t, app, 2)
	local := app.storage.ReceiptDB()
	require.NoError(t, local.Flush())
	ctx := sdk.Context{}.WithContext(t.Context())
	want := make([]receipthash.IndexedReceipt, len(txs))
	for i, raw := range txs {
		found, err := local.GetReceipt(ctx, raw.Hash())
		require.NoError(t, err, "transaction %d", i)
		want[i] = found.OrPanic("held receipt")
	}
	require.NotEmpty(t, want[1].Receipt.Logs(), "the creation logs")
	require.False(t, want[2].Receipt.Succeeded(), "the failed creation")
	wantStats, err := local.GetBlockStats(ctx, 1)
	require.NoError(t, err)
	require.NotNil(t, wantStats.BaseFee)

	require.NoError(t, local.SetPruningHeight(2))
	pruned, err := local.GetReceipt(ctx, txs[0].Hash())
	require.NoError(t, err)
	require.False(t, pruned.IsPresent(), "the node no longer holds block 1")
	chain := app.storage.ChainReader()
	for i, raw := range txs {
		found, err := chain.TransactionReceipt(t.Context(), raw.Hash())
		require.NoError(t, err, "transaction %d", i)
		archived, ok := found.Get()
		require.True(t, ok, "transaction %d", i)
		require.Equal(t, block.Hash, archived.BlockHash, "transaction %d", i)
		if len(want[i].Receipt.Logs()) == 0 {
			// A receipt without logs has no first log, and one archived receipt does not tell how many logs
			// precede it in its block.
			archived.Receipt.FirstLogIndex = want[i].FirstLogIndex
		}
		require.Equal(t, want[i], archived.Receipt, "transaction %d", i)
	}
	stats, err := chain.GetBlockStats(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, wantStats.TotalGasUsed, stats.TotalGasUsed)
	require.Zero(t, wantStats.BaseFee.Cmp(stats.BaseFee), "base fee %s", stats.BaseFee)
}

// Parity: the archive answers eth_getLogs filters as the local stores do.

// dataset is a generated chain: its blocks, and the addresses and topics its logs draw from.
type dataset struct {
	blocks []archive.ExecutedBlock
	addrs  []common.Address
	topics []common.Hash
}

// generate returns a deterministic chain of blocks 1 through n. Each block holds one to four transactions, each
// with zero to three logs of zero to four topics drawn from a small pool that includes the zero hash, so filters
// meet repeated and empty values. Log indexes are block-wide, as the executor numbers them.
func generate(seed uint64, n uint64) dataset {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	d := dataset{}
	for i := range 5 {
		d.addrs = append(d.addrs, common.Address{byte(0xa0 + i)})
	}
	d.topics = []common.Hash{{}, {0x01}, {0x02}, {0x03}, {0x04}, {0x05}}
	for number := uint64(1); number <= n; number++ {
		block := archive.ExecutedBlock{
			Number:     number,
			Hash:       common.BytesToHash([]byte{0xb0, byte(number)}),
			ParentHash: common.BytesToHash([]byte{0xb0, byte(number - 1)}),
			UnixNano:   (1_700_000_000 + number) * uint64(time.Second),
			GasLimit:   10_000_000,
			GasUsed:    21_000,
			BaseFee:    big.NewInt(7),
		}
		var logIndex uint
		for i := range 1 + rng.IntN(4) {
			sender := d.addrs[rng.IntN(len(d.addrs))]
			to := d.addrs[rng.IntN(len(d.addrs))]
			tx := ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: number*100 + uint64(i), Gas: 21_000, GasPrice: big.NewInt(1), To: &to})
			receipt := &ethtypes.Receipt{
				Type: ethtypes.LegacyTxType, Status: 1, TxHash: tx.Hash(),
				GasUsed: 21_000, CumulativeGasUsed: uint64(i+1) * 21_000, EffectiveGasPrice: big.NewInt(1),
			}
			for range rng.IntN(4) {
				lg := &ethtypes.Log{Address: d.addrs[rng.IntN(len(d.addrs))], Index: logIndex}
				for range rng.IntN(5) {
					lg.Topics = append(lg.Topics, d.topics[rng.IntN(len(d.topics))])
				}
				lg.Data = make([]byte, rng.IntN(4))
				for j := range lg.Data {
					lg.Data[j] = byte(rng.IntN(256))
				}
				logIndex++
				receipt.Logs = append(receipt.Logs, lg)
			}
			block.Txs = append(block.Txs, archive.Tx{Tx: tx, Sender: sender, Receipt: receipt})
		}
		d.blocks = append(d.blocks, block)
	}
	return d
}

// writeArchive writes blocks through the exporter the node runs, and closes it so every block is committed.
func writeArchive(t *testing.T, cfg clickhouse.Config, blocks []archive.ExecutedBlock) {
	exporter, err := chstore.StartExporter(t.Context(), cfg, evmOnlyTestChainID, 1, nil)
	require.NoError(t, err)
	for i := range blocks {
		require.NoError(t, exporter.ArchiveBlock(t.Context(), &blocks[i]))
	}
	require.NoError(t, exporter.Close())
}

// localKind is a local receipt store the node can run, opened over blocks.
type localKind struct {
	name string
	open func(t *testing.T, blocks []archive.ExecutedBlock) receiptdb.GigaReceiptStore
}

// localKinds are the local stores the archive is compared against: the production store and the reference store.
var localKinds = []localKind{
	{name: "littidx", open: openLittIdx},
	{name: "memory", open: openMemory},
}

// recordsOf returns the receipts the node writes for block: one per transaction, with the logs it emitted.
func recordsOf(t *testing.T, block *archive.ExecutedBlock) []receipthash.HashableReceipt {
	t.Helper()
	receipts := make([]receipthash.HashableReceipt, 0, len(block.Txs))
	for _, tx := range block.Txs {
		logs := make([]receipthash.HashableLog, 0, len(tx.Receipt.Logs))
		for _, lg := range tx.Receipt.Logs {
			log, err := receipthash.NewHashableLog(lg.Address, lg.Topics, lg.Data)
			require.NoError(t, err)
			logs = append(logs, log)
		}
		to := utils.None[common.Address]()
		if recipient := tx.Tx.To(); recipient != nil {
			to = utils.Some(*recipient)
		}
		receipt, err := receipthash.NewHashableReceipt(true, tx.Tx.Hash(), 0, tx.Tx.Type(), tx.Sender, to,
			utils.None[common.Address](), big.NewInt(0), logs)
		require.NoError(t, err)
		receipts = append(receipts, receipt)
	}
	return receipts
}

// openMemory returns the reference in-memory store holding blocks.
func openMemory(t *testing.T, blocks []archive.ExecutedBlock) receiptdb.GigaReceiptStore {
	store := evmonly.NewMemoryReceiptStore()
	ctx := sdk.Context{}.WithContext(t.Context())
	for i := range blocks {
		require.NoError(t, store.SetReceipts(ctx, blocks[i].Number, nil, recordsOf(t, &blocks[i])))
	}
	return store
}

// openLittIdx returns the production store, opened the way the node opens it, holding blocks. Its writes land
// asynchronously, so the store is flushed before it is read.
func openLittIdx(t *testing.T, blocks []archive.ExecutedBlock) receiptdb.GigaReceiptStore {
	cfg := seidbconfig.DefaultReceiptStoreConfig()
	cfg.DBDirectory = t.TempDir()
	cfg.KeepRecent = 0
	cfg.AsyncWriteBuffer = 0
	store, err := littidx.NewReceiptStore(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ctx := testutil.DefaultContext(storetypes.NewKVStoreKey("evm"), storetypes.NewTransientStoreKey("evm_transient"))
	for i := range blocks {
		require.NoError(t, store.SetReceipts(ctx, blocks[i].Number, nil, recordsOf(t, &blocks[i])))
	}
	require.NoError(t, store.Flush())
	return store
}

// logKey is the part of a log both stores must agree on.
type logKey struct {
	block   uint64
	txIndex uint
	index   uint
	txHash  common.Hash
	address common.Address
	topics  []common.Hash
	data    []byte
}

func keyOf(lg *ethtypes.Log) logKey {
	topics := append([]common.Hash{}, lg.Topics...)
	data := append([]byte{}, lg.Data...)
	return logKey{block: lg.BlockNumber, txIndex: lg.TxIndex, index: lg.Index, txHash: lg.TxHash,
		address: lg.Address, topics: topics, data: data}
}

// localLogs returns the logs of the local store over [from, to] matching crit, as the RPC asks for them.
func localLogs(t *testing.T, store receiptdb.GigaReceiptStore, from, to uint64, crit filters.FilterCriteria) []logKey {
	ctx := sdk.Context{}.WithContext(logfilter.WithStrictTopicCount(t.Context()))
	logs, err := store.FilterLogs(ctx, from, to, crit, nil)
	require.NoError(t, err)
	return keysOf(logs)
}

// archiveLogs returns the logs of the archive over [from, to] matching crit. It requires each log's block hash to
// be the one the block was written with.
func archiveLogs(t *testing.T, r *chstore.Reader, blocks []archive.ExecutedBlock, from, to uint64, crit filters.FilterCriteria) []logKey {
	var logs []*ethtypes.Log
	hashes := make(map[uint64]common.Hash, len(blocks))
	for _, b := range blocks {
		hashes[b.Number] = b.Hash
	}
	err := r.FilterLogs(t.Context(), from, to, crit, func(lg *ethtypes.Log) error {
		require.Equal(t, hashes[lg.BlockNumber], lg.BlockHash, "block %d's hash", lg.BlockNumber)
		logs = append(logs, lg)
		return nil
	})
	require.NoError(t, err)
	return keysOf(logs)
}

func keysOf(logs []*ethtypes.Log) []logKey {
	keys := make([]logKey, 0, len(logs))
	for _, lg := range logs {
		keys = append(keys, keyOf(lg))
	}
	return keys
}

// requireSameLogs requires the two answers to be the same logs in the same order.
func requireSameLogs(t *testing.T, want, got []logKey, format string, args ...any) {
	t.Helper()
	require.Equal(t, want, got, append([]any{format}, args...)...)
}

// openArchive returns a reader of the archive in cfg whose newest committed block is head.
func openArchive(t *testing.T, cfg clickhouse.Config, head uint64) *chstore.Reader {
	r, err := chstore.OpenReader(t.Context(), cfg, func() uint64 { return head })
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	return r
}

// randomFilter returns a filter over the dataset's values, including values no log holds, empty lists and
// positions beyond the four a log can have.
func randomFilter(rng *rand.Rand, d dataset) filters.FilterCriteria {
	var crit filters.FilterCriteria
	absent := common.Address{0xff}
	for range rng.IntN(3) {
		if rng.IntN(5) == 0 {
			crit.Addresses = append(crit.Addresses, absent)
			continue
		}
		crit.Addresses = append(crit.Addresses, d.addrs[rng.IntN(len(d.addrs))])
	}
	for range rng.IntN(6) {
		if rng.IntN(3) == 0 {
			crit.Topics = append(crit.Topics, nil)
			continue
		}
		var options []common.Hash
		for range 1 + rng.IntN(3) {
			options = append(options, d.topics[rng.IntN(len(d.topics))])
		}
		crit.Topics = append(crit.Topics, options)
	}
	return crit
}

// TestArchiveAnswersLikeTheLocalStore compares the two stores over random filters and windows, with the archive
// holding the whole chain and then holding more than the local store, which holds only up to a head.
func TestArchiveAnswersLikeTheLocalStore(t *testing.T) {
	const blocks = 8
	cfg := emptyArchiveTestConfig(t)
	d := generate(1, blocks)
	writeArchive(t, cfg, d.blocks)
	rng := rand.New(rand.NewPCG(7, 11))

	matched, nonEmpty := 0, 0
	for _, kind := range localKinds {
		for _, head := range []uint64{blocks, 5} {
			local := kind.open(t, d.blocks[:head])
			archived := openArchive(t, cfg, head)
			for range 300 {
				crit := randomFilter(rng, d)
				from := rng.Uint64N(blocks + 3)
				to := from + rng.Uint64N(blocks+3-from)
				want := localLogs(t, local, from, to, crit)
				requireSameLogs(t, want, archiveLogs(t, archived, d.blocks, from, to, crit),
					"%s, head %d, blocks %d through %d, filter %+v", kind.name, head, from, to, crit)
				matched += len(want)
				if len(want) > 0 {
					nonEmpty++
				}
			}
		}
	}
	// The comparison must cover real matches, or equal empty answers would pass trivially.
	t.Logf("compared %d matching logs; %d of 600 filters matched any log", matched, nonEmpty)
	require.Greater(t, matched, 300, "too few matching logs to compare")
	require.Greater(t, nonEmpty, 100, "too few filters matched anything")
}

// TestArchiveAnswersEdgeCasesLikeTheLocalStore compares the two stores on filters picked for their edges: zero
// topics, the zero hash, four and five positions, wildcards, duplicates, and windows at the chain's ends.
func TestArchiveAnswersEdgeCasesLikeTheLocalStore(t *testing.T) {
	const blocks = 8
	cfg := emptyArchiveTestConfig(t)
	d := generate(2, blocks)
	writeArchive(t, cfg, d.blocks)
	archived := openArchive(t, cfg, blocks)

	a, b := d.addrs[0], d.addrs[1]
	zero := common.Hash{}
	one := common.Hash{0x01}
	cases := map[string]filters.FilterCriteria{
		"no criteria":                 {},
		"zero hash in position 0":     {Topics: [][]common.Hash{{zero}}},
		"two wildcards, strict count": {Topics: [][]common.Hash{nil, nil}},
		"three positions, last set":   {Topics: [][]common.Hash{nil, nil, {one}}},
		"four positions":              {Topics: [][]common.Hash{{one}, nil, nil, {{0x02}}}},
		"five positions, never a log": {Topics: [][]common.Hash{nil, nil, nil, nil, {one}}},
		"empty list is a wildcard":    {Topics: [][]common.Hash{{}, {one}}},
		"duplicate addresses":         {Addresses: []common.Address{a, a, a}},
		"duplicate topics in a list":  {Topics: [][]common.Hash{{one, one, one}}},
		"address no log holds":        {Addresses: []common.Address{{0xee}}},
		"two addresses, one topic":    {Addresses: []common.Address{a, b}, Topics: [][]common.Hash{{one}}},
		"every value, every position": {Addresses: d.addrs, Topics: [][]common.Hash{d.topics, d.topics, d.topics, d.topics}},
		"topic that no log has":       {Topics: [][]common.Hash{{{0x77}}}},
	}
	windows := [][2]uint64{{1, blocks}, {1, 1}, {4, 4}, {0, 3}, {blocks, blocks + 5}, {blocks + 1, blocks + 2}, {3, 2}}
	matched := make(map[string]int, len(cases))
	for _, kind := range localKinds {
		local := kind.open(t, d.blocks)
		for name, crit := range cases {
			for _, w := range windows {
				if w[0] > w[1] {
					continue // an inverted range is rejected before it reaches the stores
				}
				want := localLogs(t, local, w[0], w[1], crit)
				requireSameLogs(t, want, archiveLogs(t, archived, d.blocks, w[0], w[1], crit),
					"%s, %s over blocks %d through %d", kind.name, name, w[0], w[1])
				matched[name] += len(want)
			}
		}
	}
	for name, n := range matched {
		t.Logf("%s: %d matching logs over the windows, both stores", name, n)
	}
	require.Greater(t, matched["no criteria"], 0, "the chain holds logs")
}
