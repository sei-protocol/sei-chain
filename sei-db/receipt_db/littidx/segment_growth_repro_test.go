package littidx_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/testutil"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	dbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/stretchr/testify/require"
)

const reproTxPerBlock = 4

// rpcRead is the receipt-store call one RPC request makes against a block.
type rpcRead struct {
	name string
	read func(t *testing.T, store receiptdb.ReceiptStore, block uint64)
}

var rpcReads = []rpcRead{
	{name: "none", read: func(*testing.T, receiptdb.ReceiptStore, uint64) {}},
	{
		// eth_getTransactionReceipt's receipt lookup: a litt point Get by tx hash.
		name: "GetReceipt",
		read: func(t *testing.T, store receiptdb.ReceiptStore, block uint64) {
			ctx := testutil.DefaultContext(storetypes.NewKVStoreKey("evm"), storetypes.NewTransientStoreKey("t"))
			for tx := uint32(0); tx < reproTxPerBlock; tx++ {
				_, err := store.GetReceipt(ctx, litTxHash(block, tx))
				require.NoError(t, err)
			}
		},
	},
	{
		// Every block-resolving RPC (GigaRouterCommon.evmBlock -> App.EvmBlockTxHashes).
		name: "GetBlockTxHashes",
		read: func(t *testing.T, store receiptdb.ReceiptStore, block uint64) {
			got, err := store.GetBlockTxHashes(int64(block)) //nolint:gosec // small test heights
			require.NoError(t, err)
			require.Len(t, got.OrPanic("block"), reproTxPerBlock)
		},
	},
	{
		// receiptRecordsFromIterator: eth_getBlockReceipts, full-tx blocks, fee history, traces.
		name: "IterateReceipts",
		read: func(t *testing.T, store receiptdb.ReceiptStore, block uint64) {
			it, err := store.IterateReceipts(block)
			require.NoError(t, err)
			n := 0
			for {
				ok, err := it.Next()
				require.NoError(t, err)
				if !ok || it.BlockNumber() != block {
					break
				}
				_, err = it.Receipt()
				require.NoError(t, err)
				n++
			}
			require.NoError(t, it.Close())
			require.Equal(t, reproTxPerBlock, n)
		},
	},
}

// TestReproSegmentPerIteratorOpen writes blocks into a littidx store with one RPC-path read of the
// block just written after each write, then measures the litt segments left behind and the cost of
// reopening them.
//
//	SEGMENT_REPRO=1 SEGMENT_REPRO_BLOCKS=2000,8000 scripts/ramtest.sh ./sei-db/receipt_db/littidx/ \
//	  -run TestReproSegmentPerIteratorOpen -v -count=1
func TestReproSegmentPerIteratorOpen(t *testing.T) {
	if os.Getenv("SEGMENT_REPRO") == "" {
		t.Skip("set SEGMENT_REPRO=1 to run")
	}
	logReproHeader(t)
	for _, blocks := range reproBlockCounts(t) {
		for _, r := range rpcReads {
			cfg, store, ctx := openReproStore(t)
			start := time.Now()
			for block := uint64(1); block <= blocks; block++ {
				writeReproBlock(t, store, ctx, block)
				r.read(t, store, block)
			}
			logReproRow(t, cfg, store, r.name, blocks, blocks, time.Since(start))
		}
	}
}

// TestReproSegmentGrowthAtGigaRate writes 9 blocks/s while a concurrent client issues
// IterateReceipts for the head block at a fixed request rate.
//
//	SEGMENT_REPRO=1 SEGMENT_REPRO_SECONDS=20 scripts/ramtest.sh ./sei-db/receipt_db/littidx/ \
//	  -run TestReproSegmentGrowthAtGigaRate -v -count=1
func TestReproSegmentGrowthAtGigaRate(t *testing.T) {
	if os.Getenv("SEGMENT_REPRO") == "" {
		t.Skip("set SEGMENT_REPRO=1 to run")
	}
	seconds := 20
	if v := os.Getenv("SEGMENT_REPRO_SECONDS"); v != "" {
		var err error
		seconds, err = strconv.Atoi(v)
		require.NoError(t, err)
	}
	const blocksPerSecond = 9
	duration := time.Duration(seconds) * time.Second
	logReproHeader(t)
	for _, rps := range []int{0, 1, 5, 50} {
		cfg, store, ctx := openReproStore(t)
		stop := make(chan struct{})
		var reads uint64
		var wg sync.WaitGroup
		if rps > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tick := time.NewTicker(time.Second / time.Duration(rps))
				defer tick.Stop()
				for {
					select {
					case <-stop:
						return
					case <-tick.C:
						if head := store.LatestVersion(); head > 0 {
							rpcReads[3].read(t, store, uint64(head)) //nolint:gosec // positive
							reads++
						}
					}
				}
			}()
		}
		start := time.Now()
		tick := time.NewTicker(time.Second / blocksPerSecond)
		blocks := uint64(0)
		for time.Since(start) < duration {
			<-tick.C
			blocks++
			writeReproBlock(t, store, ctx, blocks)
		}
		tick.Stop()
		close(stop)
		wg.Wait()
		logReproRow(t, cfg, store, "IterateReceipts@"+strconv.Itoa(rps)+"rps", blocks, reads, time.Since(start))
	}
}

func reproBlockCounts(t *testing.T) []uint64 {
	v := os.Getenv("SEGMENT_REPRO_BLOCKS")
	if v == "" {
		return []uint64{2000}
	}
	var counts []uint64
	for _, s := range strings.Split(v, ",") {
		n, err := strconv.ParseUint(s, 10, 64)
		require.NoError(t, err)
		counts = append(counts, n)
	}
	return counts
}

func openReproStore(t *testing.T) (dbconfig.ReceiptStoreConfig, receiptdb.ReceiptStore, sdk.Context) {
	cfg := dbconfig.DefaultReceiptStoreConfig()
	cfg.DBDirectory = t.TempDir()
	storeKey := storetypes.NewKVStoreKey("evm")
	ctx := testutil.DefaultContext(storeKey, storetypes.NewTransientStoreKey("evm_transient"))
	store, err := littidx.NewReceiptStore(cfg, storeKey)
	require.NoError(t, err)
	return cfg, store, ctx
}

// writeReproBlock writes reproTxPerBlock receipts for block and waits until the store's head reaches it.
func writeReproBlock(t *testing.T, store receiptdb.ReceiptStore, ctx sdk.Context, block uint64) {
	addr := common.HexToAddress("0x1111111111111111111111111111111111111111")
	records := make([]receipttypes.ReceiptRecord, 0, reproTxPerBlock)
	for tx := uint32(0); tx < reproTxPerBlock; tx++ {
		records = append(records, litReceipt(block, tx, addr, common.Hash{1}))
	}
	require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(int64(block)), records)) //nolint:gosec // small
	for store.LatestVersion() < int64(block) {                                        //nolint:gosec // small
		time.Sleep(50 * time.Microsecond)
	}
}

func logReproHeader(t *testing.T) {
	t.Logf("%-22s %6s %6s %8s %6s %10s %9s %8s %12s",
		"read", "blocks", "reads", "segments", "files", "disk(KiB)", "elapsed", "reopen", "reopen heap")
}

// logReproRow closes store, then reopens it from cfg and logs its on-disk footprint, reopen time
// and the heap the reopened store holds.
func logReproRow(
	t *testing.T, cfg dbconfig.ReceiptStoreConfig, store receiptdb.ReceiptStore,
	name string, blocks, reads uint64, elapsed time.Duration,
) {
	require.NoError(t, store.Close())
	segments, files, diskBytes := countSegmentFiles(t, filepath.Join(cfg.DBDirectory, "littdb"))

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	openStart := time.Now()
	reopened, err := littidx.NewReceiptStore(cfg, storetypes.NewKVStoreKey("evm"))
	require.NoError(t, err)
	reopen := time.Since(openStart)
	runtime.GC()
	runtime.ReadMemStats(&after)
	heap := int64(after.HeapAlloc) - int64(before.HeapAlloc) //nolint:gosec // test stats
	require.NoError(t, reopened.Close())

	t.Logf("%-22s %6d %6d %8d %6d %10d %9s %8s %10d B",
		name, blocks, reads, segments, files, diskBytes/1024, elapsed.Round(time.Millisecond),
		reopen.Round(time.Millisecond), heap)
}

// countSegmentFiles returns the number of litt segments (one metadata file each), segment files
// (metadata, keys and values) and the disk space they allocate under root.
func countSegmentFiles(t *testing.T, root string) (segments, files int, diskBytes int64) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		switch filepath.Ext(path) {
		case ".metadata":
			segments++
		case ".keys", ".values":
		default:
			return nil
		}
		files++
		info, err := d.Info()
		if err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			diskBytes += st.Blocks * 512
		}
		return nil
	}))
	return segments, files, diskBytes
}
