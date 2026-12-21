package evmonly

import (
	"math/big"
	"testing"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestPrepareDecodedBlock(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	recipient := testAddress(1)
	raw := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(1), nil)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	executor := NewExecutor(Config{ParseWorkers: 2})
	defer executor.Close()
	block, err := executor.PrepareBlock(BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{raw}})
	require.NoError(t, err)
	require.Equal(t, sender, block.Txs[0].Sender())
	prepared, dropped, err := executor.PrepareDecodedBlock(t.Context(), blockContext(chainID), block.Txs)
	require.NoError(t, err)
	require.Empty(t, dropped)
	require.Len(t, prepared.Txs, 1)
	require.Same(t, block.Txs[0].Transaction(), prepared.Txs[0].Transaction())
	require.Equal(t, sender, prepared.Txs[0].Sender())
	block, err = executor.PrepareBlock(BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{raw}})
	require.NoError(t, err)
	prepared, dropped, err = executor.PrepareDecodedBlock(t.Context(), blockContext(big.NewInt(testChainID+1)), block.Txs)
	require.NoError(t, err)
	require.Empty(t, prepared.Txs)
	require.Len(t, dropped, 1)
	require.Equal(t, 0, dropped[0].Index)
	require.ErrorIs(t, dropped[0].Err, ethtypes.ErrInvalidChainId)
	blob := utils.OrPanic1(ethtypes.NewTx(&ethtypes.BlobTx{}).MarshalBinary())
	_, err = executor.PrepareBlock(BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{blob}})
	require.ErrorIs(t, err, ethtypes.ErrTxTypeNotSupported)
}

func TestPrepareBlockRejectsUnprotectedTransactions(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	tx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{}), ethtypes.HomesteadSigner{}, key)
	require.NoError(t, err)
	raw := utils.OrPanic1(tx.MarshalBinary())
	executor := NewExecutor(Config{})
	defer executor.Close()
	block, err := executor.PrepareBlock(BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{raw}})
	require.Error(t, err)
	require.Empty(t, block.Txs)
}

func TestPrepareDecodedBlockChecksFork(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(1)
	setCode, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.SetCodeTx{ChainID: uint256.MustFromBig(chainID)}), ethtypes.LatestSignerForChainID(chainID), key)
	require.NoError(t, err)
	raws := []abevm.RawTx{
		signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(1), nil),
		utils.OrPanic1(setCode.MarshalBinary()),
		signLegacyTx(t, key, chainID, 1, &recipient, big.NewInt(1), nil),
		utils.OrPanic1(setCode.MarshalBinary()),
	}
	executor := NewExecutor(Config{})
	defer executor.Close()
	block, err := executor.PrepareBlock(BlockRequest{Context: blockContext(chainID), Txs: raws})
	require.NoError(t, err)
	cfg := DefaultChainConfig()
	cfg.PragueTime = nil
	beforePrague := NewExecutor(Config{ChainConfig: cfg})
	defer beforePrague.Close()

	prepared, dropped, err := beforePrague.PrepareDecodedBlock(t.Context(), blockContext(chainID), block.Txs)

	// Both set-code transactions are dropped, since Prague is off, each with its index in the input.
	require.NoError(t, err)
	require.Len(t, dropped, 2)
	for i, want := range []int{1, 3} {
		require.Equal(t, want, dropped[i].Index)
		require.ErrorIs(t, dropped[i].Err, ethtypes.ErrTxTypeNotSupported)
	}
	// The legacy transactions around it stay, in input order, with their senders.
	require.Len(t, prepared.Txs, 2)
	for i, want := range []abevm.EvmTx{block.Txs[0], block.Txs[2]} {
		require.Equal(t, want.Transaction().Hash(), prepared.Txs[i].Transaction().Hash())
		require.Equal(t, sender, prepared.Txs[i].Sender())
	}
}
