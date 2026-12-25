package producer

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

const batchTestGas = 200_000

// batchApp admits every transaction at its sender's nonce and balance, and executes nothing.
type batchApp struct{ *testApp }

func (a batchApp) CheckTx(tx abevm.EvmTx) (abevm.CheckTxResp, error) {
	for inner := range a.inner.Lock() {
		return abevm.CheckTxResp{GasEstimated: tx.Gas(), CommittedNonce: inner.nonces[tx.Sender()],
			SenderBalance: utils.MapAt(inner.balances, tx.Sender()).Or(*new(uint256.Int).SetAllOne())}, nil
	}
	panic("unreachable")
}

func (a batchApp) FinalizeBlock(context.Context, abevm.FinalizeBlockReq) (abevm.FinalizeBlockResp, error) {
	return abevm.FinalizeBlockResp{}, nil
}

// oneKeyState binds every account to one PQ key.
type oneKeyState struct{ key []byte }

func (s oneKeyState) GetState(common.Address, common.Hash) common.Hash {
	return common.BytesToHash([]byte{1})
}

func (s oneKeyState) GetCode(common.Address) []byte { return append([]byte{0}, s.key...) }

func signTestBatch(sender common.Address, first uint64, count int) []abevm.EvmTxRaw {
	pk, sk := mldsa44.NewKeyFromSeed(&[32]byte{1})
	signer := abevm.NewSigner(ethtypes.LatestSignerForChainID(big.NewInt(1)), 0, 1)
	signer.SetPQState(func() (abevm.PQState, func()) {
		return oneKeyState{utils.OrPanic1(pk.MarshalBinary())}, func() {}
	})
	txs := make([]*abevm.PQTx, count)
	for i := range txs {
		txs[i] = &abevm.PQTx{ChainID: big.NewInt(1), Nonce: first + uint64(i), GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(1),
			Gas: batchTestGas, To: &common.Address{1}, Value: new(big.Int), Sender: sender}
	}
	return utils.OrPanic1(signer.ParseSubmission(utils.OrPanic1(abevm.SignPQBatch(txs, sk))))
}

func TestInsertBatchIsAtomic(t *testing.T) {
	app := newTestApp()
	params := types.DefaultEpochParams().ToBuilder()
	params.RoadInterval = time.Hour
	params.ViewTimeout = 2 * time.Hour
	params.MaxTxs = 20
	env := newTestEnvWithParams(t, utils.TestRng(), app.Cfg(), batchApp{app}, utils.OrPanic1(params.Build()))
	poor := common.Address{0xbb}
	app.SetBalance(poor, 3*batchTestGas)
	a, b := common.Address{0xaa}, common.Address{0xcc}
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}
		insert := func(txs []abevm.EvmTxRaw, wantErr error, wantPending uint64) error {
			if err := env.state.InsertBatch(ctx, txs); !errors.Is(err, wantErr) {
				return fmt.Errorf("InsertBatch() = %v, want %v", err, wantErr)
			}
			if got := pendingTxCount(env.state); got != wantPending {
				return fmt.Errorf("the open lane block holds %d transactions, want %d", got, wantPending)
			}
			return nil
		}
		first := signTestBatch(a, 0, 16)
		return errors.Join(
			insert(signTestBatch(a, 1, 16), errNonceTooHigh, 0),
			insert(signTestBatch(poor, 0, 4), core.ErrInsufficientFunds, 0),
			insert(signTestBatch(b, 0, 21), errGasLimit, 0),
			insert(first, nil, 16),
			insert(first, errAlreadyKnown, 16),
			insert(signTestBatch(a, 0, 8), errReplaceUnderpriced, 16),
			insert(signTestBatch(a, 8, 16), errReplaceUnderpriced, 16),
			// Four fit beside the first batch and five do not, so the block is sealed without any of them.
			insert(signTestBatch(b, 0, 4), nil, 20),
			insert(signTestBatch(a, 16, 5), nil, 5),
			func() error {
				for m := range mp.inner.Lock() {
					r := m.pendingRanges[a]
					if r.next != 21 || r.totalMaxCost.Uint64() != (r.next-r.first)*batchTestGas {
						return fmt.Errorf("pending range %+v", r)
					}
				}
				return nil
			}(),
		)
	}))
}
