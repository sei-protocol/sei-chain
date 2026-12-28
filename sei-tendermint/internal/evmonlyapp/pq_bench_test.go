package evmonlyapp

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign"
	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	gigametrics "github.com/sei-protocol/sei-chain/giga/metrics"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// BenchmarkPQBlocks parses and finalizes blocks of transfers from distinct senders, in PQ batches of each size
// and signed with ECDSA, and reports what one block costs before and during its turn to execute. Run it with -benchtime 1x.
func BenchmarkPQBlocks(b *testing.B) {
	txsPerBlock := 40_000
	require.NoError(b, gigametrics.SetupPrometheus())
	if v, err := strconv.Atoi(os.Getenv("PQ_BENCH_TXS")); err == nil {
		txsPerBlock = v
	}
	for _, batch := range []int{0, 1, 16, 64} {
		name := fmt.Sprintf("batch=%d", batch)
		if batch == 0 {
			name = "ecdsa"
		}
		b.Run(name, func(b *testing.B) { benchmarkPQBlocks(b, txsPerBlock, batch) })
	}
}

// blockPhaseSeconds returns the seconds the executor has spent in each phase of a block.
func blockPhaseSeconds(b *testing.B) map[string]float64 {
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(b, err)
	seconds := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "evmonly_block_phase_duration_seconds_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "phase" {
					seconds[l.GetValue()] += m.GetCounter().GetValue()
				}
			}
		}
	}
	return seconds
}

func benchmarkPQBlocks(b *testing.B, txsPerBlock, batch int) {
	// The first blocks warm the state caches.
	const blocks, warmup = 12, 4
	senders := txsPerBlock / max(batch, 1)
	alloc := evmOnlyTestAlloc(1)
	if batch > 0 {
		alloc.Accounts[abevm.PQRegistry] = evmonly.GenesisAccount{Nonce: 1, Code: abevm.PQRegistryCode(), Storage: map[common.Hash]common.Hash{}}
	}
	address := func(tag byte, i int) (a common.Address) {
		var h [9]byte
		h[0] = tag
		binary.BigEndian.PutUint64(h[1:], uint64(i))
		copy(a[:], crypto.Keccak256(h[:]))
		return a
	}
	rich := new(uint256.Int).Lsh(uint256.NewInt(1), 100)
	ecdsaKeys := make([][]byte, senders)
	keys := make([]sign.PrivateKey, senders)
	addrs := make([]common.Address, senders)
	for i := range senders {
		addrs[i] = address(1, i)
		if batch == 0 {
			ecdsaKeys[i] = crypto.Keccak256(addrs[i][:])
			addrs[i] = crypto.PubkeyToAddress(utils.OrPanic1(crypto.ToECDSA(ecdsaKeys[i])).PublicKey)
		} else {
			var seed [32]byte
			copy(seed[:], addrs[i][:])
			pk, sk := mldsa44.NewKeyFromSeed(&seed)
			keys[i] = sk
			id := address(2, i)
			alloc.Accounts[id] = evmonly.GenesisAccount{Nonce: 1, Code: append([]byte{0}, utils.OrPanic1(pk.MarshalBinary())...)}
			alloc.Accounts[abevm.PQRegistry].Storage[common.BytesToHash(addrs[i][:])] = common.BytesToHash(id[:])
		}
		alloc.Accounts[addrs[i]] = evmonly.GenesisAccount{Balance: rich}
	}
	for i := range txsPerBlock {
		alloc.Accounts[address(3, i)] = evmonly.GenesisAccount{Balance: uint256.NewInt(1)}
	}
	config, err := seidbconfig.AutobahnStorageConfig(b.TempDir())
	require.NoError(b, err)
	config.ReceiptDBConfig.Enable = false
	storage := openEVMOnlyTestStorage(b, config)
	execution := gigaconfig.DefaultConfig.Execution
	app, err := NewEVMOnlyApplication(evmOnlyTestChainID, storage, openEVMOnlyTestEpochs(b, storage, nil, 1), execution,
		utils.None[precompiles.Registry](), alloc, utils.None[string]())
	require.NoError(b, err)
	b.Cleanup(func() { closeEVMOnlyTestApp(b, app, storage) })
	chain := evmOnlyTestInitChain()
	chain.GasLimit = 1 << 40
	require.NoError(b, app.InitChain(chain))
	chainID := new(big.Int).SetUint64(evmOnlyTestChainID)
	ethSigner := ethtypes.LatestSignerForChainID(chainID)
	signer := abevm.NewSigner(ethSigner, 0, 16)
	signer.SetPQState(app.(*evmOnlyApplication).OpenPQState)
	fee := big.NewInt(100 * evmOnlyMinGasPrice)

	bodies := make([][]abevm.RawTx, blocks)
	var wg sync.WaitGroup
	for n := range bodies {
		bodies[n] = make([]abevm.RawTx, senders*max(batch, 1))
		for w := range 16 {
			wg.Go(func() {
				for s := w; s < senders; s += 16 {
					txs := make([]*abevm.PQTx, max(batch, 1))
					for i := range txs {
						to := address(3, s*len(txs)+i)
						txs[i] = &abevm.PQTx{ChainID: chainID, Nonce: uint64(n*len(txs) + i), GasTipCap: big.NewInt(evmOnlyMinGasPrice), GasFeeCap: fee, Gas: 200_000, To: &to, Value: big.NewInt(1), Sender: addrs[s]}
					}
					switch batch {
					case 0:
						key := utils.OrPanic1(crypto.ToECDSA(ecdsaKeys[s]))
						bodies[n][s] = utils.OrPanic1(utils.OrPanic1(ethtypes.SignNewTx(key, ethSigner, &ethtypes.DynamicFeeTx{ChainID: chainID, Nonce: uint64(n), GasTipCap: txs[0].GasTipCap, GasFeeCap: fee, Gas: 21_000, To: txs[0].To, Value: txs[0].Value})).MarshalBinary())
					case 1:
						bodies[n][s] = utils.OrPanic1(abevm.SignPQTx(txs[0], keys[s]))
					default:
						utils.OrPanic1(abevm.SignPQBatch(txs, keys[s]))
						for i, tx := range txs {
							bodies[n][s*batch+i] = tx.Encode()
						}
					}
				}
			})
		}
	}
	wg.Wait()

	// Block 1 sets up the genesis accounts.
	_, err = app.FinalizeBlock(b.Context(), evmOnlyTestBlock(app, 1))
	require.NoError(b, err)
	b.ResetTimer()
	for range min(b.N, 1) {
		var parse, finalize time.Duration
		var before map[string]float64
		for n, raw := range bodies {
			if n == warmup {
				before = blockPhaseSeconds(b)
			}
			start := time.Now()
			txs, dropped := signer.ParseValidTxs(raw)
			parsed := time.Now()
			require.Empty(b, dropped)
			req := evmOnlyTestBlock(app, int64(n+2))
			req.Txs = txs
			resp, err := app.FinalizeBlock(b.Context(), req)
			require.NoError(b, err)
			require.Greater(b, resp.GasUsed, uint64(20_000*len(raw)))
			if n >= warmup {
				parse += parsed.Sub(start)
				finalize += time.Since(parsed)
			}
		}
		for phase, seconds := range blockPhaseSeconds(b) {
			if ms := 1000 * (seconds - before[phase]) / (blocks - warmup); ms > 1 {
				b.ReportMetric(ms, phase+"-ms")
			}
		}
		b.ReportMetric(float64(parse.Milliseconds())/(blocks-warmup), "parse-ms/block")
		b.ReportMetric(float64(finalize.Milliseconds())/(blocks-warmup), "finalize-ms/block")
		require.NoError(b, app.AwaitCommits())
	}
}
