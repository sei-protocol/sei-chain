package evmonly

import (
	"crypto/ecdsa"
	"math/big"
	"math/rand/v2"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// chainBlock is a random block whose senders send several transactions each, to each other, to shared
// contracts, to the coinbase and to new accounts, some of which the block rejects.
func chainBlock(t *testing.T, rng *rand.Rand) (func() *MemoryState, BlockRequest) {
	t.Helper()
	chainID := big.NewInt(testChainID)
	keys := make([]*ecdsa.PrivateKey, 2+rng.IntN(12))
	for i := range keys {
		var err error
		keys[i], err = crypto.ToECDSA(crypto.Keccak256([]byte{byte(rng.Uint32()), byte(rng.Uint32()), byte(i)}))
		require.NoError(t, err)
	}
	poor := rng.IntN(len(keys))
	counter, clearer := testAddress(0xc8), testAddress(0xc9)
	newState := func() *MemoryState {
		state := NewMemoryState()
		for i, key := range keys {
			balance := new(big.Int).Mul(big.NewInt(testFundedBalanceWei), big.NewInt(1000))
			if i == poor {
				balance = big.NewInt(testFundedBalanceWei / 2)
			}
			state.SetBalance(crypto.PubkeyToAddress(key.PublicKey), balance)
		}
		state.SetCode(counter, counterRuntime(testHash(1)))
		state.SetCode(clearer, storeCode(testHash(1), common.Hash{}))
		state.SetState(clearer, testHash(1), testHash(9))
		return state
	}
	block := blockContext(chainID)
	nonces := make([]uint64, len(keys))
	var txs []abevm.RawTx
	for range 70 + rng.IntN(130) {
		from := rng.IntN(len(keys))
		var to common.Address
		switch rng.IntN(10) {
		case 0:
			to = counter
		case 1:
			to = clearer
		case 2:
			to = block.Coinbase
		case 3, 4:
			to = crypto.PubkeyToAddress(keys[rng.IntN(len(keys))].PublicKey)
		default:
			to = common.BigToAddress(new(big.Int).SetUint64(rng.Uint64() | 1<<63))
		}
		nonce := nonces[from]
		if rng.IntN(40) == 0 {
			nonce++
		} else {
			nonces[from]++
		}
		txs = append(txs, signLegacyTxWithGas(t, keys[from], chainID, nonce, &to, big.NewInt(int64(rng.IntN(100))), nil, 50_000+uint64(rng.IntN(6))*60_000))
	}
	if rng.IntN(3) == 0 {
		block.GasLimit = 400_000 + uint64(len(txs))*uint64(rng.IntN(25_000))
	}
	return newState, BlockRequest{TxsOrdered: true, Context: block, Txs: txs}
}

func TestSenderChainsMatchSequentialExecution(t *testing.T) {
	reruns, clean := 0, 0
	for seed := range uint64(300) {
		newState, req := chainBlock(t, rand.New(rand.NewPCG(seed, 1))) //nolint:gosec // reproducible test input.
		sequential := NewExecutor(Config{}, withTestState(newState()))
		want, err := sequential.ExecuteBlock(t.Context(), req)
		require.NoError(t, err)
		parallel := NewExecutor(Config{OCCWorkers: 4}, withTestState(newState()))
		got, err := parallel.ExecuteBlock(t.Context(), req)
		require.NoError(t, err)

		require.True(t, got.OCCStats.Attempted)
		require.Equal(t, want.GasUsed, got.GasUsed, "seed %d", seed)
		require.Equal(t, canonicalChangeSet(want.ChangeSet), canonicalChangeSet(got.ChangeSet), "seed %d", seed)
		for i := range want.Txs {
			require.Equal(t, want.Txs[i].Status, got.Txs[i].Status, "seed %d tx %d", seed, i)
			require.Equal(t, want.Txs[i].Rejected, got.Txs[i].Rejected, "seed %d tx %d", seed, i)
			require.Equal(t, want.Txs[i].GasUsed, got.Txs[i].GasUsed, "seed %d tx %d", seed, i)
			require.Equal(t, want.Receipts[i], got.Receipts[i], "seed %d tx %d", seed, i)
		}
		if got.OCCStats.RerunCount > 0 {
			reruns++
		} else {
			clean++
		}
		sequential.Close()
		parallel.Close()
	}
	t.Logf("blocks with reruns %d, without %d", reruns, clean)
	require.Positive(t, reruns)
}

func TestIndependentSenderChainsNeedNoRerun(t *testing.T) {
	chainID := big.NewInt(testChainID)
	state := NewMemoryState()
	var txs []abevm.RawTx
	for i := range 20 {
		key, err := crypto.ToECDSA(crypto.Keccak256([]byte{byte(i)}))
		require.NoError(t, err)
		state.SetBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(1000*testFundedBalanceWei))
		for nonce := range uint64(16) {
			to := common.BytesToAddress([]byte{1, byte(i), byte(nonce)})
			txs = append(txs, signLegacyTx(t, key, chainID, nonce, &to, big.NewInt(1), nil))
		}
	}
	block := blockContext(chainID)
	block.GasLimit = 1 << 40
	executor := NewExecutor(Config{OCCWorkers: 4}, withTestState(state))
	defer executor.Close()
	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{Context: block, Txs: txs})
	require.NoError(t, err)
	require.Zero(t, result.OCCStats.RerunCount)
	require.Len(t, result.Txs, len(txs))
	for _, tx := range result.Txs {
		require.NoError(t, tx.Err)
	}
}
