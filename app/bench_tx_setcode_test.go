package app

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/evmrpc"
)

func benchTxMarkNames(e evmrpc.BenchTxExec) []string {
	out := make([]string, len(e.Marks))
	for i, m := range e.Marks {
		out[i] = m.Name
	}
	return out
}

// TestBenchTxSetCode exercises debug_benchTx's EIP-7702 additions on the test
// app: arm-specific fixtures (association, nonce), the authorization-loop
// bracket, call counts, and the per-transaction v2 fallback after a giga abort.
func TestBenchTxSetCode(t *testing.T) {
	a := Setup(t, false, false, false)
	chainID := a.EvmKeeper.ChainID(a.GetCheckCtx())

	senderKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	stop := common.HexToAddress("0x00000000000000000000000000000000005700aa")
	target := common.HexToAddress("0x000000000000000000000000000000000000c0de")
	stopCode := hexutil.Bytes{0x00}

	const K = 2
	var auths []ethtypes.SetCodeAuthorization
	var addrs []common.Address
	var pubs []hexutil.Bytes
	for i := 0; i < K; i++ {
		k, err := crypto.GenerateKey()
		require.NoError(t, err)
		au, err := ethtypes.SignSetCode(k, ethtypes.SetCodeAuthorization{ChainID: *uint256.MustFromBig(chainID), Address: target, Nonce: 0})
		require.NoError(t, err)
		auths = append(auths, au)
		addrs = append(addrs, crypto.PubkeyToAddress(k.PublicKey))
		pubs = append(pubs, crypto.CompressPubkey(&k.PublicKey))
	}
	fee := uint256.NewInt(1_000_000_000_000)
	t4, err := ethtypes.SignNewTx(senderKey, ethtypes.NewPragueSigner(chainID), &ethtypes.SetCodeTx{
		ChainID: uint256.MustFromBig(chainID), Nonce: 0, GasTipCap: uint256.NewInt(1_000_000_000), GasFeeCap: fee,
		Gas: 250000, To: stop, Value: uint256.NewInt(0), AuthList: auths,
	})
	require.NoError(t, err)
	t2, err := ethtypes.SignNewTx(senderKey, ethtypes.NewPragueSigner(chainID), &ethtypes.DynamicFeeTx{
		ChainID: chainID, Nonce: 0, GasTipCap: big.NewInt(1_000_000_000), GasFeeCap: fee.ToBig(),
		Gas: 250000, To: &stop, Value: big.NewInt(0),
	})
	require.NoError(t, err)
	raw4, err := t4.MarshalBinary()
	require.NoError(t, err)
	raw2, err := t2.MarshalBinary()
	require.NoError(t, err)

	usei := (*hexutil.Big)(big.NewInt(1000))
	one := hexutil.Uint64(1)
	var assoc, funded, ahead []evmrpc.BenchTxFixture
	for i := range addrs {
		pk := pubs[i]
		assoc = append(assoc, evmrpc.BenchTxFixture{Address: addrs[i], AssociatePubKey: &pk, AddUsei: usei})
		funded = append(funded, evmrpc.BenchTxFixture{Address: addrs[i], AddUsei: usei})
		ahead = append(ahead, evmrpc.BenchTxFixture{Address: addrs[i], AssociatePubKey: &pk, AddUsei: usei, Nonce: &one})
	}
	base := evmrpc.BenchTxRequest{
		Fixtures:   []evmrpc.BenchTxFixture{{Address: stop, Code: &stopCode}, {Address: target, Code: &stopCode}},
		FundSender: (*hexutil.Big)(new(big.Int).Exp(big.NewInt(10), big.NewInt(15), nil)),
		Associate:  true, Pairs: 2, Instrumented: true, Watch: addrs, PinCPU: -1,
	}
	delegation := ethtypes.AddressToDelegation(target)

	// 1. associated authorities (giga applies both) against the type-2 call.
	req := base
	req.TxA, req.TxB, req.FixturesA, req.Detail = raw4, raw2, assoc, true
	resp, err := a.BenchDeliverEVMTx(&req)
	require.NoError(t, err)
	require.Len(t, resp.Execs, 2+2*2)
	for _, e := range resp.Execs {
		require.Empty(t, e.Err, e.Arm)
		require.Equal(t, uint32(0), e.Code, e.Log)
		require.Equal(t, "giga", e.Path)
		require.Equal(t, uint64(0), e.NonceBefore)
		require.Equal(t, uint64(1), e.NonceAfter)
		names := benchTxMarkNames(e)
		require.Contains(t, names, "authgate")
		require.Contains(t, names, "authloop_start")
		require.Contains(t, names, "authloop_end")
		if e.Arm == "A" {
			require.Equal(t, uint8(ethtypes.SetCodeTxType), e.TxType)
			require.Equal(t, K, e.AuthCount)
			// 21,000 + 2 x 25,000 = 71,000; refund counter 2 x 12,500 capped at 71,000 / 5.
			require.Equal(t, int64(71000-14200), e.GasUsed)
			require.NotNil(t, e.RefundCounter)
			require.Equal(t, uint64(25000), *e.RefundCounter)
			for _, w := range e.Watch {
				require.True(t, w.AssociatedBefore)
				require.True(t, w.ExistBefore)
				require.Equal(t, uint64(0), w.NonceBefore)
				require.Equal(t, uint64(1), w.NonceAfter)
				require.Empty(t, w.CodeBefore)
				require.Equal(t, delegation, []byte(w.CodeAfter))
				require.Equal(t, w.UseiBefore, w.UseiAfter)
			}
			require.Contains(t, names, "a_setcode_end")
			if e.Kind == "check" {
				require.Equal(t, map[string]int{"addaddress": K, "getcode": K, "getnonce": K, "exist": K, "addrefund": K, "setnonce": K, "setcode": K}, e.AuthCalls)
				require.Equal(t, addrs, e.AuthWarmed)
				require.Equal(t, K, e.Journal["refundChange"])
				require.Equal(t, K, e.Journal["codeCacheChange"])
				require.GreaterOrEqual(t, e.Journal["accessListAddAccountChange"], K)
			}
		} else {
			require.Equal(t, int64(21000), e.GasUsed)
			require.Equal(t, 0, e.AuthCount)
			require.NotContains(t, names, "a_setcode_end")
			for _, w := range e.Watch {
				require.False(t, w.AssociatedBefore)
				require.False(t, w.ExistBefore)
				require.Equal(t, uint64(0), w.NonceAfter)
				require.Empty(t, w.CodeAfter)
			}
		}
	}

	// 2. same signed transaction: authorities absent but associated (A, applied, no
	// refund) against authorities one nonce ahead (B, every entry skipped).
	var bare []evmrpc.BenchTxFixture
	for i := range addrs {
		pk := pubs[i]
		bare = append(bare, evmrpc.BenchTxFixture{Address: addrs[i], AssociatePubKey: &pk})
	}
	req = base
	req.TxA, req.TxB, req.FixturesA, req.FixturesB = raw4, raw4, bare, ahead
	resp, err = a.BenchDeliverEVMTx(&req)
	require.NoError(t, err)
	for _, e := range resp.Execs {
		require.Empty(t, e.Err)
		require.Equal(t, uint32(0), e.Code, e.Log)
		require.Equal(t, "giga", e.Path)
		require.Equal(t, int64(71000), e.GasUsed)
		require.Equal(t, uint64(0), *e.RefundCounter)
		for _, w := range e.Watch {
			require.True(t, w.AssociatedBefore)
			if e.Arm == "A" {
				require.False(t, w.ExistBefore)
				require.Equal(t, uint64(1), w.NonceAfter)
				require.Equal(t, delegation, []byte(w.CodeAfter))
			} else {
				require.True(t, w.ExistBefore)
				require.Equal(t, uint64(1), w.NonceBefore)
				require.Equal(t, uint64(1), w.NonceAfter)
				require.Empty(t, w.CodeAfter)
			}
		}
		if e.Kind == "check" && e.Arm == "B" {
			require.Equal(t, map[string]int{"addaddress": K, "getcode": K, "getnonce": K}, e.AuthCalls)
		}
	}

	// 3. unassociated authorities: giga aborts; with Fallback the transaction is
	// re-delivered through v2, which pre-associates and applies; without it the
	// abort is reported.
	req = base
	req.TxA, req.TxB, req.FixturesA, req.Fallback = raw4, raw4, funded, true
	resp, err = a.BenchDeliverEVMTx(&req)
	require.NoError(t, err)
	for _, e := range resp.Execs {
		require.Empty(t, e.Err)
		require.Equal(t, uint32(0), e.Code, e.Log)
		require.Equal(t, "v2", e.Path)
		require.Equal(t, gigaFallbackBalanceMigration, e.Abort)
		require.Greater(t, e.GigaNs, int64(0))
		require.GreaterOrEqual(t, e.OuterNs, e.GigaNs)
		require.Equal(t, uint64(1), e.NonceAfter)
		require.Contains(t, benchTxMarkNames(e), "giga_abort")
		for _, w := range e.Watch {
			require.False(t, w.AssociatedBefore)
			require.True(t, w.AssociatedAfter)
			require.Equal(t, uint64(1), w.NonceAfter)
			require.Equal(t, delegation, []byte(w.CodeAfter))
			if e.Arm == "A" {
				require.True(t, w.ExistBefore)
				require.Equal(t, "1000", w.UseiAfter) // migrated to the associated address
			} else {
				require.False(t, w.ExistBefore)
			}
		}
		if e.Arm == "A" {
			require.Equal(t, int64(71000-14200), e.GasUsed)
		} else {
			require.Equal(t, int64(71000), e.GasUsed)
		}
	}
	req.Fallback = false
	resp, err = a.BenchDeliverEVMTx(&req)
	require.NoError(t, err)
	for _, e := range resp.Execs {
		require.NotEmpty(t, e.Err)
		require.Equal(t, "giga", e.Path)
		require.Equal(t, uint64(0), e.NonceAfter)
	}
}
