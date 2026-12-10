package evmonlyapp

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/archive/chstore"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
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
func newArchivedTestApp(t *testing.T, alloc utils.Option[GenesisAlloc]) *evmOnlyApplication {
	t.Helper()
	return openArchivedTestApp(t, emptyArchiveTestConfig(t), alloc)
}

// openArchivedTestApp returns an initialized application of a chain with alloc, which writes its blocks to the
// archive in archiveConfig and holds the state after its newest block only.
func openArchivedTestApp(t *testing.T, archiveConfig clickhouse.Config, alloc utils.Option[GenesisAlloc]) *evmOnlyApplication {
	t.Helper()
	storageConfig, err := seidbconfig.AutobahnStorageConfig(t.TempDir())
	require.NoError(t, err)
	storageConfig.ArchiveConfig = &archiveConfig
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
	app := newArchivedTestApp(t, utils.Some(GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		sender:   {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
		contract: genesisTestContract(),
	}}))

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
		_, err := app.localNonceAt(sender, height)
		require.ErrorIs(t, err, abevm.ErrPruned, "the node no longer holds block %d", height)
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

// An account or slot that a block after height first sets holds after height, as the archive serves it, the
// empty state the chain started with.
func TestStateFirstSetAfterAPrunedHeightIsEmptyThere(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	app := newArchivedTestApp(t, utils.Some(GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		sender: {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
	}}))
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

// An archive that starts after the chain's first block does not hold the state before that block. It serves
// what no block it holds changed from this node's state after its newest block.
func TestStateFromAnArchiveThatStartsAfterTheChain(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	contract, slot, funded := common.Address{0xc0}, common.Hash{0x02}, common.Address{0xf0}
	archiveConfig := emptyArchiveTestConfig(t)
	// The archive starts at block 3, as one enabled on a node that has executed blocks 1 and 2 does.
	exporter, err := chstore.StartExporter(t.Context(), archiveConfig, evmOnlyTestChainID, 3, nil)
	require.NoError(t, err)
	require.NoError(t, exporter.Close())
	app := openArchivedTestApp(t, archiveConfig, utils.Some(GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		sender:   {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
		contract: genesisTestContract(),
	}}))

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

	_, err = app.EvmBalanceAt(funded, 3)
	require.ErrorIs(t, err, abevm.ErrPruned, "a balance first credited in block 4, after the archive's first block")
	require.ErrorContains(t, err, "the EVM state after block 3 is held neither by this node nor by the archive")
	_, err = app.EvmNonceAt(sender, 2)
	require.ErrorIs(t, err, abevm.ErrPruned, "a block before the archive's first")
}

// Without a genesis alloc, every account the store holds nothing for has evmOnlyBaseBalance, which the archive
// does not record.
func TestStateIsNotReadFromTheArchiveWithoutAGenesisAlloc(t *testing.T) {
	app := newArchivedTestApp(t, utils.None[GenesisAlloc]())
	for height := int64(1); height <= 2; height++ {
		finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, height))
	}
	awaitArchive(t, app, 2)

	_, err := app.EvmNonceAt(common.Address{0xaa}, 1)
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.NotContains(t, err.Error(), "archive")
}

func TestArchiveReadErrors(t *testing.T) {
	err := archiveError(5, archive.ErrNotFound)
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.ErrorContains(t, err, "the EVM state after block 5 is held neither by this node nor by the archive")

	down := errors.New("connection refused")
	err = archiveError(5, down)
	require.ErrorIs(t, err, down)
	require.ErrorContains(t, err, "read the EVM state after block 5 from the archive")

	require.NoError(t, unchangedError(5, nil))
	err = unchangedError(5, abevm.ErrPruned)
	require.ErrorIs(t, err, abevm.ErrPruned, "the archive's newest block, which this node no longer holds either")
	require.ErrorContains(t, err, "the EVM state after block 5 is held neither by this node nor by the archive")
}

// The archive serves the receipts and stats of a block the node no longer holds as the node served them before.
func TestReceiptsOfAPrunedBlockAreReadFromTheArchive(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.HexToAddress("0x1000000000000000000000000000000000000001")
	app := newArchivedTestApp(t, utils.Some(GenesisAlloc{InitialHeight: 1, Accounts: map[common.Address]evmonly.GenesisAccount{
		sender: {Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 70)},
	}}))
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
	want := make([]*evmtypes.Receipt, len(txs))
	for i, raw := range txs {
		want[i], err = local.GetReceipt(ctx, raw.Hash())
		require.NoError(t, err, "transaction %d", i)
	}
	require.NotEmpty(t, want[1].Logs, "the creation logs")
	require.Zero(t, want[2].Status, "the failed creation")
	require.NotEmpty(t, want[2].VmError)
	wantStats, err := local.GetBlockStats(ctx, 1)
	require.NoError(t, err)
	require.NotNil(t, wantStats.BaseFee)

	require.NoError(t, local.PruneHistory(2))
	_, err = local.GetReceipt(ctx, txs[0].Hash())
	require.ErrorIs(t, err, receiptdb.ErrNotFound, "the node no longer holds block 1")
	history := app.storage.ArchiveReader()
	for i, raw := range txs {
		archived, err := history.ReceiptByHash(t.Context(), raw.Hash())
		require.NoError(t, err, "transaction %d", i)
		require.Equal(t, block.Hash, archived.Receipt.BlockHash, "transaction %d", i)
		// The archive does not keep the error a failed transaction ran into.
		want[i].VmError = ""
		require.Equal(t, want[i], evmonly.ArchivedReceipt(archived), "transaction %d", i)
	}
	stats, err := app.storage.ReceiptReader().GetBlockStats(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, wantStats.TotalGasUsed, stats.TotalGasUsed)
	require.Zero(t, wantStats.BaseFee.Cmp(stats.BaseFee), "base fee %s", stats.BaseFee)
}
