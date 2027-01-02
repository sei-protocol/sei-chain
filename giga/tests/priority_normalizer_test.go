package giga_test

import (
	"math/big"
	"testing"
	"time"

	gigatypes "github.com/sei-protocol/sei-chain/giga/deps/xevm/types"
	"github.com/sei-protocol/sei-chain/occ_tests/utils"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

// With PriorityNormalizer != 1, Giga must report GasWanted/GasUsed in the same
// (normalized) units as V2, since they enter LastResultsHash and the summed
// GasUsed drives the EndBlock base fee update.
func TestPriorityNormalizer_GasAndBaseFeeMatchV2(t *testing.T) {
	for _, pn := range []string{"1.0", "2.0", "0.5"} {
		t.Run(pn, func(t *testing.T) {
			signer := utils.NewSigner()
			to := utils.NewSigner().EvmAddress
			type out struct {
				results []int64
				baseFee sdk.Dec
			}
			run := func(mode ExecutorMode, workers int) out {
				tCtx := NewGigaTestContext(t, utils.NewTestAccounts(3), time.Now(), workers, mode)
				tCtx.Ctx = tCtx.Ctx.WithConsensusParams(&tmproto.ConsensusParams{Block: &tmproto.BlockParams{MaxGas: 10_000_000}})
				d := sdk.MustNewDecFromStr(pn)
				tCtx.TestApp.EvmKeeper.Paramstore.Set(tCtx.Ctx, evmtypes.KeyPriorityNormalizer, d)
				tCtx.TestApp.EvmKeeper.Paramstore.Set(tCtx.Ctx, evmtypes.KeyTargetGasUsedPerBlock, uint64(30000))
				if tCtx.isGigaMode() {
					tCtx.TestApp.GigaEvmKeeper.Paramstore.Set(tCtx.Ctx, gigatypes.KeyPriorityNormalizer, d)
					tCtx.TestApp.GigaEvmKeeper.Paramstore.Set(tCtx.Ctx, gigatypes.KeyTargetGasUsedPerBlock, uint64(30000))
				}
				txs := CreateEVMTransferTxs(t, tCtx, []EVMTransfer{
					{Signer: signer, To: to, Value: big.NewInt(1e12), Nonce: 0},
					{Signer: signer, To: to, Value: big.NewInt(1e12), Nonce: 1},
				}, tCtx.isGigaMode())
				_, res, err := RunBlock(t, tCtx, txs)
				require.NoError(t, err)
				var o out
				for _, r := range res {
					require.Equal(t, uint32(0), r.Code, r.Log)
					o.results = append(o.results, r.GasWanted, r.GasUsed)
				}
				o.baseFee = tCtx.TestApp.EvmKeeper.GetNextBaseFeePerGas(tCtx.Ctx)
				return o
			}
			v2 := run(ModeV2withOCC, 1)
			for _, m := range []struct {
				mode    ExecutorMode
				workers int
			}{{ModeGigaSequential, 1}, {ModeGigaOCC, 4}} {
				g := run(m.mode, m.workers)
				require.Equal(t, v2.results, g.results, "gas wanted/used, %v", m.mode)
				require.True(t, v2.baseFee.Equal(g.baseFee), "next base fee %s vs %s, %v", v2.baseFee, g.baseFee, m.mode)
			}
		})
	}
}
