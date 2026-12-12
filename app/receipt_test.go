package app_test

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"testing"
	"time"

	eabi "github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	pcommon "github.com/sei-protocol/sei-chain/precompiles/common"
	"github.com/sei-protocol/sei-chain/precompiles/wasmd"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	clienttx "github.com/sei-protocol/sei-chain/sei-cosmos/client/tx"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/tx/signing"
	xauthsigning "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/signing"
	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	wasmtypes "github.com/sei-protocol/sei-chain/sei-wasmd/x/wasm/types"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/artifacts/cw1155"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/sei-protocol/sei-chain/x/evm/types/ethtx"
	"github.com/stretchr/testify/require"
)

//go:embed wasm_abi.json
var f embed.FS

func TestEvmEventsForCw20(t *testing.T) {
	k := testkeeper.EVMTestApp.EvmKeeper
	wasmKeeper := k.WasmKeeper()
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now()).WithChainID("sei-test").WithBlockHeight(1)
	code, err := os.ReadFile("../contracts/wasm/cw20_base.wasm")
	require.Nil(t, err)
	privKey := testkeeper.MockPrivateKey()
	creator, creatorEvmAddr := testkeeper.PrivateKeyToAddresses(privKey)
	k.SetAddressMapping(ctx, creator, creatorEvmAddr)
	codeID, err := wasmKeeper.Create(ctx, creator, code, nil)
	require.Nil(t, err)
	contractAddr, _, err := wasmKeeper.Instantiate(ctx, codeID, creator, creator, []byte(fmt.Sprintf("{\"name\":\"test\",\"symbol\":\"test\",\"decimals\":6,\"initial_balances\":[{\"address\":\"%s\",\"amount\":\"1000000000\"}]}", creator.String())), "test", sdk.NewCoins())
	require.Nil(t, err)

	_, mockPointerAddr := testkeeper.MockAddressPair()
	k.SetERC20CW20Pointer(ctx, contractAddr.String(), mockPointerAddr)

	amt := sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(1000000000000)))
	k.BankKeeper().MintCoins(ctx, "evm", amt)
	k.BankKeeper().SendCoinsFromModuleToAccount(ctx, "evm", creator, amt)
	recipient, _ := testkeeper.MockAddressPair()
	payload := []byte(fmt.Sprintf("{\"transfer\":{\"recipient\":\"%s\",\"amount\":\"100\"}}", recipient.String()))

	// calling CW contract directly
	requireNoReceiptForCosmosExecute(t, ctx, privKey, contractAddr, payload)

	// calling from wasmd precompile
	receipt := executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)

	// test approval message
	payload = []byte(fmt.Sprintf("{\"increase_allowance\":{\"spender\":\"%s\",\"amount\":\"100\"}}", recipient.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, common.HexToHash("0x64").Bytes(), receipt.Logs[0].Data)
}

func TestEvmEventsForCw721(t *testing.T) {
	k := testkeeper.EVMTestApp.EvmKeeper
	wasmKeeper := k.WasmKeeper()
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now()).WithChainID("sei-test").WithBlockHeight(1)
	code, err := os.ReadFile("../contracts/wasm/cw721_base.wasm")
	require.Nil(t, err)
	privKey := testkeeper.MockPrivateKey()
	creator, creatorEvmAddr := testkeeper.PrivateKeyToAddresses(privKey)
	k.SetAddressMapping(ctx, creator, creatorEvmAddr)
	codeID, err := wasmKeeper.Create(ctx, creator, code, nil)
	require.Nil(t, err)
	contractAddr, _, err := wasmKeeper.Instantiate(ctx, codeID, creator, creator, []byte(fmt.Sprintf("{\"name\":\"test\",\"symbol\":\"test\",\"minter\":\"%s\"}", creator.String())), "test", sdk.NewCoins())
	require.Nil(t, err)

	_, mockPointerAddr := testkeeper.MockAddressPair()
	k.SetERC721CW721Pointer(ctx, contractAddr.String(), mockPointerAddr)

	amt := sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(1000000000000)))
	k.BankKeeper().MintCoins(ctx, "evm", amt)
	k.BankKeeper().SendCoinsFromModuleToAccount(ctx, "evm", creator, amt)
	privKeyRecipient := testkeeper.MockPrivateKey()
	recipient, recipientEvmAddr := testkeeper.PrivateKeyToAddresses(privKeyRecipient)
	k.SetAddressMapping(ctx, recipient, recipientEvmAddr)
	payload := []byte(fmt.Sprintf("{\"mint\":{\"token_id\":\"1\",\"owner\":\"%s\"}}", recipient.String()))
	receipt := executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)

	payload = []byte(fmt.Sprintf("{\"mint\":{\"token_id\":\"2\",\"owner\":\"%s\"}}", creator.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)

	// test approval message
	payload = []byte(fmt.Sprintf("{\"approve\":{\"spender\":\"%s\",\"token_id\":\"2\"}}", recipient.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, uint32(0), receipt.Logs[0].Index)
	tokenIdHash := receipt.Logs[0].Topics[3]
	require.Equal(t, "0x0000000000000000000000000000000000000000000000000000000000000002", tokenIdHash)
	require.Equal(t, common.HexToHash("0x0").Bytes(), receipt.Logs[0].Data)

	// revoke
	payload = []byte(fmt.Sprintf("{\"revoke\":{\"spender\":\"%s\",\"token_id\":\"2\"}}", recipient.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	tokenIdHash = receipt.Logs[0].Topics[3]
	require.Equal(t, "0x0000000000000000000000000000000000000000000000000000000000000002", tokenIdHash)
	require.Equal(t, common.HexToHash("0x0").Bytes(), receipt.Logs[0].Data)

	// approve all
	payload = []byte(fmt.Sprintf("{\"approve_all\":{\"operator\":\"%s\"}}", recipient.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, common.HexToHash("0x1").Bytes(), receipt.Logs[0].Data)

	// transfer on behalf
	k.BankKeeper().MintCoins(ctx, "evm", amt)
	k.BankKeeper().SendCoinsFromModuleToAccount(ctx, "evm", recipient, amt)
	payload = []byte(fmt.Sprintf("{\"transfer_nft\":{\"token_id\":\"2\",\"recipient\":\"%s\"}}", recipient.String()))
	receipt = executeWasmViaEVM(t, ctx, privKeyRecipient, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, uint32(0), receipt.Logs[0].Index)
	ownerHash := receipt.Logs[0].Topics[1]
	// make sure that the owner is set correctly to the creator, not the spender.
	require.Equal(t, common.BytesToHash(creatorEvmAddr[:]).Hex(), ownerHash)
	tokenIdHash = receipt.Logs[0].Topics[3]
	require.Equal(t, "0x0000000000000000000000000000000000000000000000000000000000000002", tokenIdHash)
	require.Equal(t, common.HexToHash("0x0").Bytes(), receipt.Logs[0].Data)

	// transfer back
	payload = []byte(fmt.Sprintf("{\"transfer_nft\":{\"token_id\":\"2\",\"recipient\":\"%s\"}}", creator.String()))
	receipt = executeWasmViaEVM(t, ctx, privKeyRecipient, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.Equal(t, common.BytesToHash(recipientEvmAddr[:]).Hex(), receipt.Logs[0].Topics[1])

	// burn on behalf
	payload = []byte("{\"burn\":{\"token_id\":\"2\"}}")
	receipt = executeWasmViaEVM(t, ctx, privKeyRecipient, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, uint32(0), receipt.Logs[0].Index)
	ownerHash = receipt.Logs[0].Topics[1]
	// make sure that the owner is set correctly to the creator, not the spender.
	require.Equal(t, common.BytesToHash(creatorEvmAddr[:]).Hex(), ownerHash)
	tokenIdHash = receipt.Logs[0].Topics[3]
	require.Equal(t, "0x0000000000000000000000000000000000000000000000000000000000000002", tokenIdHash)
	require.Equal(t, common.HexToHash("0x0").Bytes(), receipt.Logs[0].Data)

	// revoke all
	payload = []byte(fmt.Sprintf("{\"revoke_all\":{\"operator\":\"%s\"}}", recipient.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, common.HexToHash("0x0").Bytes(), receipt.Logs[0].Data)
}

func TestEvmEventsForMultipleCW721Transfers(t *testing.T) {
	k := testkeeper.EVMTestApp.EvmKeeper
	wasmKeeper := k.WasmKeeper()
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now()).WithChainID("sei-test").WithBlockHeight(1)

	code, err := os.ReadFile("../contracts/wasm/cw721_base.wasm")
	require.Nil(t, err)
	privKey := testkeeper.MockPrivateKey()
	creator, _ := testkeeper.PrivateKeyToAddresses(privKey)
	codeID, err := wasmKeeper.Create(ctx, creator, code, nil)
	require.Nil(t, err)
	contractAddr, _, err := wasmKeeper.Instantiate(ctx, codeID, creator, creator, []byte(fmt.Sprintf("{\"name\":\"test\",\"symbol\":\"test\",\"minter\":\"%s\"}", creator.String())), "test", sdk.NewCoins())
	require.Nil(t, err)

	_, mockPointerAddr := testkeeper.MockAddressPair()
	k.SetERC721CW721Pointer(ctx, contractAddr.String(), mockPointerAddr)

	events := []abci.Event{
		{
			Type: "wasm",
			Attributes: []abci.EventAttribute{
				{Key: []byte("_contract_address"), Value: []byte(contractAddr.String())},
				{Key: []byte("action"), Value: []byte("transfer_nft")},
				{Key: []byte("sender"), Value: []byte("sei1n5n56lvfsda29hm38a2tn5pnf6nx84a3kje530")},
				{Key: []byte("recipient"), Value: []byte("sei1n5n56lvfsda29hm38a2tn5pnf6nx84a3kje530")},
				{Key: []byte("token_id"), Value: []byte("0")},
				{Key: []byte("action"), Value: []byte("transfer_nft")},
				{Key: []byte("sender"), Value: []byte("sei1xj2la8suyhfxjzdv3fc2w4upag32mc6392suyf")},
				{Key: []byte("recipient"), Value: []byte("sei1xj2la8suyhfxjzdv3fc2w4upag32mc6392suyf")},
				{Key: []byte("token_id"), Value: []byte("1")},
			},
		},
	}
	sum := sha256.Sum256([]byte("TestEvmEventsForMultipleCW721Transfers"))

	// a Cosmos transaction gets no receipt for the events
	testkeeper.EVMTestApp.AddCosmosEventsToEVMReceiptIfApplicable(ctx, nil, sum, sdk.DeliverTxHookInput{Events: events})
	_, err = k.GetTransientReceipt(ctx, common.BytesToHash(sum[:]), 0)
	require.Error(t, err)

	// an EVM transaction's receipt gets a log for each transfer
	evmTxHash := common.BytesToHash([]byte("evm tx"))
	require.NoError(t, k.SetTransientReceipt(ctx, evmTxHash, &evmtypes.Receipt{TxHashHex: evmTxHash.Hex()}))
	testkeeper.EVMTestApp.AddCosmosEventsToEVMReceiptIfApplicable(ctx, nil, sum, sdk.DeliverTxHookInput{
		EvmTxInfo: &abci.EvmTxInfo{TxHash: evmTxHash.Hex()},
		Events:    events,
	})
	receipt, err := k.GetTransientReceipt(ctx, evmTxHash, 0)
	require.Nil(t, err)
	require.Equal(t, 2, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
}

// Each Transfer log of a CW721 token transferred twice in one transaction names the owner it was
// transferred from, not the spender.
func TestEvmEventsForCw721TransfersOfOneToken(t *testing.T) {
	k := testkeeper.EVMTestApp.EvmKeeper
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now()).WithChainID("sei-test").WithBlockHeight(1)
	contractAddr, _ := testkeeper.MockAddressPair()
	_, mockPointerAddr := testkeeper.MockAddressPair()
	require.NoError(t, k.SetERC721CW721Pointer(ctx, contractAddr.String(), mockPointerAddr))
	firstOwner, firstOwnerEvmAddr := testkeeper.MockAddressPair()
	k.SetAddressMapping(ctx, firstOwner, firstOwnerEvmAddr)
	secondOwner, secondOwnerEvmAddr := testkeeper.MockAddressPair()
	k.SetAddressMapping(ctx, secondOwner, secondOwnerEvmAddr)

	preTransferOwner := func(owner sdk.AccAddress) abci.Event {
		return abci.Event{
			Type: wasmtypes.EventTypeCW721PreTransferOwner,
			Attributes: []abci.EventAttribute{
				{Key: []byte(wasmtypes.AttributeKeyContractAddr), Value: []byte(contractAddr.String())},
				{Key: []byte(wasmtypes.AttributeKeyTokenId), Value: []byte("1")},
				{Key: []byte(wasmtypes.AttributeKeyOwner), Value: []byte(owner.String())},
			},
		}
	}
	events := []abci.Event{
		preTransferOwner(firstOwner),
		preTransferOwner(secondOwner),
		{
			Type: wasmtypes.WasmModuleEventType,
			Attributes: []abci.EventAttribute{
				{Key: []byte(wasmtypes.AttributeKeyContractAddr), Value: []byte(contractAddr.String())},
				{Key: []byte("action"), Value: []byte("transfer_nft")},
				{Key: []byte("sender"), Value: []byte(secondOwner.String())},
				{Key: []byte("recipient"), Value: []byte(secondOwner.String())},
				{Key: []byte("token_id"), Value: []byte("1")},
				{Key: []byte("action"), Value: []byte("transfer_nft")},
				{Key: []byte("sender"), Value: []byte(secondOwner.String())},
				{Key: []byte("recipient"), Value: []byte(firstOwner.String())},
				{Key: []byte("token_id"), Value: []byte("1")},
			},
		},
	}
	evmTxHash := common.BytesToHash([]byte("transfers of one token"))
	require.NoError(t, k.SetTransientReceipt(ctx, evmTxHash, &evmtypes.Receipt{TxHashHex: evmTxHash.Hex()}))
	testkeeper.EVMTestApp.AddCosmosEventsToEVMReceiptIfApplicable(ctx, nil, [32]byte{}, sdk.DeliverTxHookInput{
		EvmTxInfo: &abci.EvmTxInfo{TxHash: evmTxHash.Hex()},
		Events:    events,
	})
	receipt, err := k.GetTransientReceipt(ctx, evmTxHash, 0)
	require.NoError(t, err)
	require.Equal(t, 2, len(receipt.Logs))
	require.Equal(t, common.BytesToHash(firstOwnerEvmAddr[:]).Hex(), receipt.Logs[0].Topics[1])
	require.Equal(t, common.BytesToHash(secondOwnerEvmAddr[:]).Hex(), receipt.Logs[1].Topics[1])
}

func TestEvmEventsForCw1155(t *testing.T) {
	k := testkeeper.EVMTestApp.EvmKeeper
	wasmKeeper := k.WasmKeeper()
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now()).WithChainID("sei-test").WithBlockHeight(1)
	// Create account 1 and associate its addresses
	amt := sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(1000000000000)))
	privKey := testkeeper.MockPrivateKey()
	creator, creatorEvmAddr := testkeeper.PrivateKeyToAddresses(privKey)
	creatorHash := common.BytesToHash(creatorEvmAddr[:]).Hex()
	k.BankKeeper().MintCoins(ctx, "evm", amt)
	k.BankKeeper().SendCoinsFromModuleToAccount(ctx, "evm", creator, amt)
	k.SetAddressMapping(ctx, creator, creatorEvmAddr)
	// Create account 2 and associate its addresses
	privKeyRecipient := testkeeper.MockPrivateKey()
	recipient, recipientEvmAddr := testkeeper.PrivateKeyToAddresses(privKeyRecipient)
	recipientHash := common.BytesToHash(recipientEvmAddr[:]).Hex()
	k.BankKeeper().MintCoins(ctx, "evm", amt)
	k.BankKeeper().SendCoinsFromModuleToAccount(ctx, "evm", recipient, amt)
	k.SetAddressMapping(ctx, recipient, recipientEvmAddr)
	// Deploy contract
	code, err := os.ReadFile("../contracts/wasm/cw1155_base.wasm")
	require.Nil(t, err)
	codeID, err := wasmKeeper.Create(ctx, creator, code, nil)
	require.Nil(t, err)
	contractAddr, _, err := wasmKeeper.Instantiate(ctx, codeID, creator, creator, []byte(fmt.Sprintf("{\"name\":\"test\",\"symbol\":\"test\",\"minter\":\"%s\"}", creator.String())), "test", sdk.NewCoins())
	require.Nil(t, err)
	_, mockPointerAddr := testkeeper.MockAddressPair()
	k.SetERC1155CW1155Pointer(ctx, contractAddr.String(), mockPointerAddr)

	// mint
	payload := []byte(fmt.Sprintf("{\"mint\":{\"recipient\":\"%s\",\"msg\":{\"token_id\":\"1\",\"amount\":\"10\"}}}", recipient.String()))
	receipt := executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[1])
	require.Equal(t, common.HexToHash("0x0").Hex(), receipt.Logs[0].Topics[2])
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[3])
	expectedData := append(common.BigToHash(big.NewInt(1)).Bytes(), common.BigToHash(big.NewInt(10)).Bytes()...)
	require.Equal(t, expectedData, receipt.Logs[0].Data)

	// mint_batch
	payload = []byte(fmt.Sprintf("{\"mint_batch\":{\"recipient\":\"%s\",\"msgs\":[{\"token_id\":\"1\",\"amount\":\"30\"},{\"token_id\":\"2\",\"amount\":\"40\"}]}}", creator.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[1])
	require.Equal(t, common.HexToHash("0x0").Hex(), receipt.Logs[0].Topics[2])
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[3])
	tokenIDsArg := cw1155.GetParsedABI().Events["TransferBatch"].Inputs[3]
	tokenAmountsArg := cw1155.GetParsedABI().Events["TransferBatch"].Inputs[4]
	require.Equal(t, "ids", tokenIDsArg.Name)
	require.Equal(t, "values", tokenAmountsArg.Name)
	dataArgs := eabi.Arguments{tokenIDsArg, tokenAmountsArg}
	expectedData, err = dataArgs.Pack([]*big.Int{big.NewInt(1), big.NewInt(2)}, []*big.Int{big.NewInt(30), big.NewInt(40)})
	require.Nil(t, err)
	require.Equal(t, expectedData, receipt.Logs[0].Data)

	// send
	payload = []byte(fmt.Sprintf("{\"send\":{\"to\":\"%s\",\"token_id\":\"1\",\"amount\":\"2\"}}", recipient.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[1])
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[2])
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[3])
	expectedData = append(common.HexToHash("0x1").Bytes(), common.HexToHash("0x2").Bytes()...)
	require.Equal(t, expectedData, receipt.Logs[0].Data)

	// send_batch
	payload = []byte(fmt.Sprintf("{\"send_batch\":{\"to\":\"%s\",\"batch\":[{\"token_id\":\"1\",\"amount\":\"1\"},{\"token_id\":\"2\",\"amount\":\"2\"}]}}", recipient.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[1])
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[2])
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[3])
	expectedData, err = dataArgs.Pack([]*big.Int{big.NewInt(1), big.NewInt(2)}, []*big.Int{big.NewInt(1), big.NewInt(2)})
	require.Nil(t, err)
	require.Equal(t, expectedData, receipt.Logs[0].Data)

	// approve all
	payload = []byte(fmt.Sprintf("{\"approve_all\":{\"operator\":\"%s\"}}", recipient.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[1])
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[2])
	require.Equal(t, common.HexToHash("0x1").Bytes(), receipt.Logs[0].Data)

	// send on behalf
	payload = []byte(fmt.Sprintf("{\"send\":{\"to\":\"%s\",\"from\":\"%s\",\"token_id\":\"1\",\"amount\":\"1\"}}", recipient.String(), creator.String()))
	receipt = executeWasmViaEVM(t, ctx, privKeyRecipient, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[1])
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[2])
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[3])
	expectedData = append(common.HexToHash("0x1").Bytes(), common.HexToHash("0x1").Bytes()...)
	require.Equal(t, expectedData, receipt.Logs[0].Data)

	// send_batch on behalf
	payload = []byte(fmt.Sprintf("{\"send_batch\":{\"to\":\"%s\",\"from\":\"%s\",\"batch\":[{\"token_id\":\"1\",\"amount\":\"1\"},{\"token_id\":\"2\",\"amount\":\"1\"}]}}", recipient.String(), creator.String()))
	receipt = executeWasmViaEVM(t, ctx, privKeyRecipient, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[1])
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[2])
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[3])
	expectedData, err = dataArgs.Pack([]*big.Int{big.NewInt(1), big.NewInt(2)}, []*big.Int{big.NewInt(1), big.NewInt(1)})
	require.Nil(t, err)
	require.Equal(t, expectedData, receipt.Logs[0].Data)

	// burn on behalf
	payload = []byte(fmt.Sprintf("{\"burn\":{\"from\":\"%s\",\"token_id\":\"1\",\"amount\":\"1\"}}", creator.String()))
	receipt = executeWasmViaEVM(t, ctx, privKeyRecipient, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[1])
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[2])
	require.Equal(t, common.HexToHash("0x0").Hex(), receipt.Logs[0].Topics[3])
	expectedData = append(common.HexToHash("0x1").Bytes(), common.HexToHash("0x1").Bytes()...)
	require.Equal(t, expectedData, receipt.Logs[0].Data)

	// burn_batch on behalf
	payload = []byte(fmt.Sprintf("{\"burn_batch\":{\"from\":\"%s\",\"batch\":[{\"token_id\":\"1\",\"amount\":\"1\"},{\"token_id\":\"2\",\"amount\":\"1\"}]}}", creator.String()))
	receipt = executeWasmViaEVM(t, ctx, privKeyRecipient, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[1])
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[2])
	require.Equal(t, common.HexToHash("0x0").Hex(), receipt.Logs[0].Topics[3])
	expectedData, err = dataArgs.Pack([]*big.Int{big.NewInt(1), big.NewInt(2)}, []*big.Int{big.NewInt(1), big.NewInt(1)})
	require.Nil(t, err)
	require.Equal(t, expectedData, receipt.Logs[0].Data)

	// revoke all
	payload = []byte(fmt.Sprintf("{\"revoke_all\":{\"operator\":\"%s\"}}", recipient.String()))
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[1])
	require.Equal(t, recipientHash, receipt.Logs[0].Topics[2])
	require.Equal(t, common.HexToHash("0x0").Bytes(), receipt.Logs[0].Data)

	// burn
	payload = []byte("{\"burn\":{\"token_id\":\"2\",\"amount\":\"1\"}}")
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[1])
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[2])
	require.Equal(t, common.HexToHash("0x0").Hex(), receipt.Logs[0].Topics[3])
	expectedData = append(common.HexToHash("0x2").Bytes(), common.HexToHash("0x1").Bytes()...)
	require.Equal(t, expectedData, receipt.Logs[0].Data)

	// burn_batch
	payload = []byte("{\"burn_batch\":{\"batch\":[{\"token_id\":\"1\",\"amount\":\"1\"},{\"token_id\":\"2\",\"amount\":\"1\"}]}}")
	receipt = executeWasmViaEVM(t, ctx, privKey, contractAddr, payload)
	require.Equal(t, 1, len(receipt.Logs))
	require.NotEmpty(t, receipt.LogsBloom)
	require.Equal(t, mockPointerAddr.Hex(), receipt.Logs[0].Address)
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[1])
	require.Equal(t, creatorHash, receipt.Logs[0].Topics[2])
	require.Equal(t, common.HexToHash("0x0").Hex(), receipt.Logs[0].Topics[3])
	expectedData, err = dataArgs.Pack([]*big.Int{big.NewInt(1), big.NewInt(2)}, []*big.Int{big.NewInt(1), big.NewInt(1)})
	require.Nil(t, err)
	require.Equal(t, expectedData, receipt.Logs[0].Data)
}

// executeWasmViaEVM sends payload to contract through the wasmd precompile in an EVM transaction signed
// by privKey and returns the transaction's receipt.
func executeWasmViaEVM(t *testing.T, ctx sdk.Context, privKey cryptotypes.PrivKey, contract sdk.AccAddress, payload []byte) *evmtypes.Receipt {
	t.Helper()
	k := testkeeper.EVMTestApp.EvmKeeper
	abi := pcommon.MustGetABI(f, "wasm_abi.json")
	emptyCoins, err := sdk.NewCoins().MarshalJSON()
	require.NoError(t, err)
	data, err := abi.Pack("execute", contract.String(), payload, emptyCoins)
	require.NoError(t, err)
	key, err := crypto.HexToECDSA(hex.EncodeToString(privKey.Bytes()))
	require.NoError(t, err)
	wasmAddr := common.HexToAddress(wasmd.WasmdAddress)
	ethCfg := evmtypes.DefaultChainConfig().EthereumConfig(k.ChainID(ctx))
	signer := ethtypes.MakeSigner(ethCfg, big.NewInt(ctx.BlockHeight()), uint64(ctx.BlockTime().Unix()))
	signedTx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    k.GetNonce(ctx, crypto.PubkeyToAddress(key.PublicKey)),
		GasPrice: big.NewInt(100000000000),
		Gas:      2000000,
		To:       &wasmAddr,
		Data:     data,
	}), signer, key)
	require.NoError(t, err)
	typedTx, err := ethtx.NewLegacyTx(signedTx)
	require.NoError(t, err)
	emsg, err := evmtypes.NewMsgEVMTransaction(typedTx)
	require.NoError(t, err)
	txBuilder := testkeeper.EVMTestApp.GetTxConfig().NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(emsg))
	tx := txBuilder.GetTx()
	txbz, err := testkeeper.EVMTestApp.GetTxConfig().TxEncoder()(tx)
	require.NoError(t, err)
	res := testkeeper.EVMTestApp.DeliverTx(ctx.WithEventManager(sdk.NewEventManager()).WithTxIndex(1), abci.RequestDeliverTxV2{Tx: txbz}, tx, sha256.Sum256(txbz))
	require.Equal(t, uint32(0), res.Code, res.Log)
	receipt, err := k.GetTransientReceipt(ctx, signedTx.Hash(), 1)
	require.NoError(t, err)
	return receipt
}

// requireNoReceiptForCosmosExecute sends payload to contract in a Cosmos transaction signed by privKey
// and requires that it succeeds without a receipt or deferred info.
func requireNoReceiptForCosmosExecute(t *testing.T, ctx sdk.Context, privKey cryptotypes.PrivKey, contract sdk.AccAddress, payload []byte) {
	t.Helper()
	k := testkeeper.EVMTestApp.EvmKeeper
	sender, _ := testkeeper.PrivateKeyToAddresses(privKey)
	txBuilder := testkeeper.EVMTestApp.GetTxConfig().NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(&wasmtypes.MsgExecuteContract{
		Sender:   sender.String(),
		Contract: contract.String(),
		Msg:      payload,
	}))
	txBuilder.SetFeeAmount(sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(1000000))))
	txBuilder.SetGasLimit(300000)
	tx := signTx(txBuilder, privKey, k.AccountKeeper().GetAccount(ctx, sender))
	txbz, err := testkeeper.EVMTestApp.GetTxConfig().TxEncoder()(tx)
	require.NoError(t, err)
	sum := sha256.Sum256(txbz)
	txCtx := ctx.WithEventManager(sdk.NewEventManager()).WithTxIndex(0)
	deferredBefore, _ := k.GetEVMTxDeferredInfo(txCtx)
	res := testkeeper.EVMTestApp.DeliverTx(txCtx, abci.RequestDeliverTxV2{Tx: txbz}, tx, sum)
	require.Equal(t, uint32(0), res.Code, res.Log)
	_, err = k.GetTransientReceipt(ctx, common.BytesToHash(sum[:]), 0)
	require.Error(t, err)
	deferredAfter, _ := k.GetEVMTxDeferredInfo(txCtx)
	require.Equal(t, deferredBefore, deferredAfter)
}

func signTx(txBuilder client.TxBuilder, privKey cryptotypes.PrivKey, acc authtypes.AccountI) sdk.Tx {
	var sigsV2 []signing.SignatureV2
	sigV2 := signing.SignatureV2{
		PubKey: privKey.PubKey(),
		Data: &signing.SingleSignatureData{
			SignMode:  testkeeper.EVMTestApp.GetTxConfig().SignModeHandler().DefaultMode(),
			Signature: nil,
		},
		Sequence: acc.GetSequence(),
	}
	sigsV2 = append(sigsV2, sigV2)
	_ = txBuilder.SetSignatures(sigsV2...)
	sigsV2 = []signing.SignatureV2{}
	signerData := xauthsigning.SignerData{
		ChainID:       "sei-test",
		AccountNumber: acc.GetAccountNumber(),
		Sequence:      acc.GetSequence(),
	}
	sigV2, _ = clienttx.SignWithPrivKey(
		testkeeper.EVMTestApp.GetTxConfig().SignModeHandler().DefaultMode(),
		signerData,
		txBuilder,
		privKey,
		testkeeper.EVMTestApp.GetTxConfig(),
		acc.GetSequence(),
	)
	sigsV2 = append(sigsV2, sigV2)
	_ = txBuilder.SetSignatures(sigsV2...)
	return txBuilder.GetTx()
}
