package littidx

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	dbm "github.com/tendermint/tm-db"

	dbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

const (
	scanTestBlocks = 24
	// scanTestPresent is how many addresses, and topics per position, the stored logs draw from.
	scanTestPresent = 40
	// scanTestAbsentBase offsets the addresses and topics that no stored log carries.
	scanTestAbsentBase = 1_000_000
)

func scanTestAddress(i int) common.Address {
	var addr common.Address
	binary.BigEndian.PutUint64(addr[12:], uint64(i)+1) //nolint:gosec // small test values
	return addr
}

func scanTestTopic(position, i int) common.Hash {
	var topic common.Hash
	topic[0] = byte(position + 1) //nolint:gosec // position < maxIndexedTopics
	binary.BigEndian.PutUint64(topic[24:], uint64(i)+1)
	return topic
}

// scanTestRecord returns a receipt with a random number of logs, each with a random number of topics.
func scanTestRecord(rng *rand.Rand, block uint64, txIndex uint32) receipttypes.ReceiptRecord {
	var txHash common.Hash
	copy(txHash[:], fmt.Sprintf("scantx-%d-%d", block, txIndex))
	logs := make([]*types.Log, rng.Intn(4))
	for i := range logs {
		topics := make([]string, rng.Intn(maxIndexedTopics+1))
		for p := range topics {
			topics[p] = scanTestTopic(p, rng.Intn(scanTestPresent)).Hex()
		}
		logs[i] = &types.Log{
			Address: scanTestAddress(rng.Intn(scanTestPresent)).Hex(),
			Topics:  topics,
			Index:   uint32(i), //nolint:gosec // small test indices
		}
	}
	return receipttypes.ReceiptRecord{TxHash: txHash, Receipt: &types.Receipt{
		TxHashHex:        txHash.Hex(),
		BlockNumber:      block,
		TransactionIndex: txIndex,
		Logs:             logs,
	}}
}

// setupScanTestStore returns a store holding scanTestBlocks blocks of random receipts. Writes are
// synchronous, so no writer touches the store once it returns.
func setupScanTestStore(t *testing.T, rng *rand.Rand) *littReceiptStore {
	t.Helper()
	cfg := dbconfig.DefaultReceiptStoreConfig()
	cfg.DBDirectory = t.TempDir()
	cfg.KeepRecent = 0
	cfg.AsyncWriteBuffer = 0
	store, err := NewReceiptStore(cfg)
	require.NoError(t, err)
	s, ok := store.(*littReceiptStore)
	require.True(t, ok)
	t.Cleanup(func() { _ = s.Close() })

	for block := uint64(1); block <= scanTestBlocks; block++ {
		records := make([]receipttypes.ReceiptRecord, 1+rng.Intn(20))
		for i := range records {
			records[i] = scanTestRecord(rng, block, uint32(i)) //nolint:gosec // small test indices
		}
		require.NoError(t, s.SetReceipts(newTestCtxAtHeight(block), records))
	}
	require.NoError(t, s.Flush())
	requireReceiptVersion(t, s, scanTestBlocks)
	return s
}

// scanTestPick returns size values of pick, with repeats, drawn mostly from those a stored log carries.
func scanTestPick[T any](rng *rand.Rand, size int, pick func(i int) T) []T {
	out := make([]T, size)
	for i := range out {
		if rng.Intn(10) < 6 {
			out[i] = pick(rng.Intn(scanTestPresent))
		} else {
			out[i] = pick(scanTestAbsentBase + rng.Intn(100))
		}
	}
	return out
}

// scanTestCriteria returns random criteria whose lists straddle scanMinTags.
func scanTestCriteria(rng *rand.Rand) filters.FilterCriteria {
	sizes := []int{1, 3, 10, scanMinTags, scanMinTags + 1, 2 * scanMinTags}
	var crit filters.FilterCriteria
	if rng.Intn(4) != 0 {
		crit.Addresses = scanTestPick(rng, sizes[rng.Intn(len(sizes))], scanTestAddress)
	}
	crit.Topics = make([][]common.Hash, maxIndexedTopics)
	for p := range crit.Topics {
		if rng.Intn(3) == 0 {
			crit.Topics[p] = scanTestPick(rng, sizes[rng.Intn(len(sizes))], func(i int) common.Hash { return scanTestTopic(p, i) })
		}
	}
	return crit
}

// withSeeks returns groups answered by one seek per tag.
func withSeeks(groups []tagGroup) []tagGroup {
	out := slices.Clone(groups)
	for i := range out {
		out[i].members = nil
	}
	return out
}

// withScans returns groups answered by scanning the block's keys of each group's kind.
func withScans(groups []tagGroup) []tagGroup {
	out := slices.Clone(groups)
	for i := range out {
		out[i].members = tagMembers(out[i].tags)
	}
	return out
}

// describeCriteria summarizes crit's list sizes, which is what decides the path a query takes.
func describeCriteria(crit filters.FilterCriteria) string {
	sizes := make([]int, len(crit.Topics))
	for i, topics := range crit.Topics {
		sizes[i] = len(topics)
	}
	return fmt.Sprintf("%d addresses, topic list sizes %v", len(crit.Addresses), sizes)
}

func logKeys(logs []*ethtypes.Log) []string {
	keys := make([]string, len(logs))
	for i, lg := range logs {
		keys[i] = fmt.Sprintf("%d/%d/%d/%s", lg.BlockNumber, lg.TxIndex, lg.Index, lg.TxHash)
	}
	return keys
}

func TestNewTagGroupScansOnlyAboveScanMinTags(t *testing.T) {
	tags := func(n int) [][]byte {
		out := make([][]byte, n)
		for i := range out {
			addr := scanTestAddress(i)
			out[i] = append([]byte{tagKindAddress}, addr[:]...)
		}
		return out
	}

	atLimit := newTagGroup(tagKindAddress, tags(scanMinTags))
	require.Nil(t, atLimit.members, "a group of scanMinTags tags is answered by seeks")

	above := newTagGroup(tagKindAddress, tags(scanMinTags+1))
	require.Len(t, above.members, scanMinTags+1)
	addr := scanTestAddress(0)
	require.Contains(t, above.members, string(addr[:]), "members are keyed without the kind byte")
}

// TestScanAndSeekFindTheSameCandidates pins that answering a group by scanning a block's keys and
// answering it by one seek per tag select the same transactions, and that a query returns what
// matching every stored log against the criteria returns.
func TestScanAndSeekFindTheSameCandidates(t *testing.T) {
	rng := rand.New(rand.NewSource(7)) //nolint:gosec // deterministic test data
	s := setupScanTestStore(t, rng)
	ctx := newTestCtxAtHeight(1)

	all, err := s.FilterLogs(ctx, 1, scanTestBlocks, filters.FilterCriteria{}, nil)
	require.NoError(t, err)
	require.NotEmpty(t, all)

	nonEmpty, largeGroups := 0, 0
	for range 300 {
		crit := scanTestCriteria(rng)
		groups := criteriaTagGroups(crit)
		for _, group := range groups {
			if group.members != nil {
				largeGroups++
			}
		}

		if len(groups) > 0 {
			for block := uint64(1); block <= scanTestBlocks; block++ {
				bySeek, err := s.blockTagCandidates(block, withSeeks(groups))
				require.NoError(t, err)
				byScan, err := s.blockTagCandidates(block, withScans(groups))
				require.NoError(t, err)
				require.Equal(t, bySeek, byScan, "block %d, %s", block, describeCriteria(crit))
			}
		}

		var want []*ethtypes.Log
		for _, lg := range all {
			if logfilter.MatchLog(lg, crit) {
				want = append(want, lg)
			}
		}
		got, err := s.FilterLogs(ctx, 1, scanTestBlocks, crit, nil)
		require.NoError(t, err)
		require.Equal(t, logKeys(want), logKeys(got), describeCriteria(crit))
		if len(got) > 0 {
			nonEmpty++
		}
	}
	// The comparison is only worth something if it covered both paths and non-trivial answers.
	require.Greater(t, largeGroups, 100, "too few groups took the scan path")
	require.Greater(t, nonEmpty, 40, "too few queries matched any log")
}

// TestScanAndSeekTreatMalformedKeysAlike pins that a malformed key fails a query only when it sits
// under a tag the query names, whichever path answers the group, and never panics the scan.
func TestScanAndSeekTreatMalformedKeysAlike(t *testing.T) {
	const block = 5
	named := scanTestAddress(scanTestAbsentBase)
	unnamed := scanTestAddress(scanTestAbsentBase + 1)
	addressTag := func(addr common.Address) []byte { return append([]byte{tagKindAddress}, addr[:]...) }

	for _, tc := range []struct {
		name string
		// key is the malformed key stored in block, built from the tag's kind byte and bytes.
		key     func() []byte
		wantErr bool
	}{
		{
			name:    "under a named tag",
			key:     func() []byte { return littTagTagKey(block, append(addressTag(named), make([]byte, 5)...)) },
			wantErr: true,
		},
		{
			name: "under a tag the query does not name",
			key:  func() []byte { return littTagTagKey(block, append(addressTag(unnamed), make([]byte, 5)...)) },
		},
		{
			name: "too short to hold a tag",
			key:  func() []byte { return littTagTagKey(block, []byte{tagKindAddress, 0x01, 0x02, 0x03}) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := setupScanTestStore(t, rand.New(rand.NewSource(3))) //nolint:gosec // deterministic test data
			require.NoError(t, s.index.Set(tc.key(), nil, dbtypes.WriteOptions{Sync: true}))

			group := newTagGroup(tagKindAddress, [][]byte{addressTag(named), addressTag(scanTestAddress(0))})
			bySeek, seekErr := s.groupCandidates(block, withSeeks([]tagGroup{group})[0])
			byScan, scanErr := s.groupCandidates(block, withScans([]tagGroup{group})[0])

			if tc.wantErr {
				require.ErrorContains(t, seekErr, "corrupt receipt tag key")
				require.ErrorContains(t, scanErr, "corrupt receipt tag key")
				return
			}
			require.NoError(t, seekErr)
			require.NoError(t, scanErr)
			require.Equal(t, bySeek, byScan)
		})
	}
}

// iterCountingIndex counts the iterators opened on the index it wraps.
type iterCountingIndex struct {
	dbtypes.KeyValueDB
	iterators atomic.Int64
}

func (c *iterCountingIndex) NewIter(opts *dbtypes.IterOptions) (dbm.Iterator, error) {
	c.iterators.Add(1)
	return c.KeyValueDB.NewIter(opts)
}

// TestLargeGroupOpensOneIteratorPerBlock pins that the number of iterators a query opens does not
// grow with the number of tags above scanMinTags.
func TestLargeGroupOpensOneIteratorPerBlock(t *testing.T) {
	s := setupScanTestStore(t, rand.New(rand.NewSource(5))) //nolint:gosec // deterministic test data
	counter := &iterCountingIndex{KeyValueDB: s.index}
	s.index = counter
	ctx := newTestCtxAtHeight(1)

	absent := func(n int) []common.Address {
		out := make([]common.Address, n)
		for i := range out {
			out[i] = scanTestAddress(scanTestAbsentBase + i)
		}
		return out
	}

	_, err := s.FilterLogs(ctx, 1, scanTestBlocks, filters.FilterCriteria{Addresses: absent(scanMinTags)}, nil)
	require.NoError(t, err)
	require.EqualValues(t, scanTestBlocks*scanMinTags, counter.iterators.Load(),
		"a group of scanMinTags tags opens one iterator per tag per block")

	for _, n := range []int{scanMinTags + 1, 10 * scanMinTags} {
		counter.iterators.Store(0)
		_, err = s.FilterLogs(ctx, 1, scanTestBlocks, filters.FilterCriteria{Addresses: absent(n)}, nil)
		require.NoError(t, err)
		require.EqualValues(t, scanTestBlocks, counter.iterators.Load(),
			"a group of %d tags opens one iterator per block", n)
	}
}
