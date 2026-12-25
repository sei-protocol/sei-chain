package littidx

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	"golang.org/x/sync/errgroup"
)

// The tag index is the "littidx" filtering layer. litt holds the receipt
// bodies (point lookup by tx hash); this pebble index holds one empty-valued
// key per log tag so FilterLogs can locate matching receipts without scanning
// whole blocks:
//
//	't' + block (u64 BE) + kind (1B) + tag (20B addr / 32B topic)
//	    + txIndex (u32 BE) + firstLogIndex (u32 BE) + txHash (32B)  -> nil
//
// A query reads the (block, tag) entries it names, intersects candidates across
// the criteria dimensions, then point-reads only the matching receipts from litt
// by the tx hash carried in the key. The kind byte keeps the address and each
// topic position in disjoint keyspaces (criteria are positional).
// firstLogIndex is the receipt's block-wide first log index. Reads do not use
// it, since each receipt record carries its own; it stays in the key so
// existing indexes keep their layout. Pruning a block range is a single range
// tombstone (see deleteIndexRange).
const (
	littTagKeyPrefix = 't'

	tagKindAddress   byte = 0x00
	tagKindTopic0    byte = 0x01 // +p for topic position p
	maxIndexedTopics      = 4    // EVM LOG4 limit

	littTxIndexLen   = 4
	littLogIndexLen  = 4
	littAddrTagLen   = common.AddressLength // 20
	littTopicTagLen  = common.HashLength    // 32
	littTagSuffixLen = littTxIndexLen + littLogIndexLen + common.HashLength
	littTagKeyMaxLen = 1 + blockNumLen + 1 + littTopicTagLen + littTagSuffixLen
)

// littTagRef is what a tag scan recovers per candidate transaction: the tx
// hash to look it up in litt.
type littTagRef struct {
	// firstLogIndex is decoded from the key and not used by reads, which take
	// it from the receipt record. It stays in the key for compatibility with
	// existing indexes.
	firstLogIndex uint32
	txHash        common.Hash
}

// littTagBlockKey is the lower bound for every tag key of a block (also the
// exclusive upper bound for block-1's keys).
func littTagBlockKey(blockNumber uint64) []byte {
	key := make([]byte, 1+blockNumLen)
	key[0] = littTagKeyPrefix
	binary.BigEndian.PutUint64(key[1:], blockNumber)
	return key
}

// littTagTagKey is the scan prefix for one (block, kind+tag).
func littTagTagKey(blockNumber uint64, kindTag []byte) []byte {
	return append(littTagBlockKey(blockNumber), kindTag...)
}

// appendLittTagKey writes a full tag key into dst[:0], reusing its capacity so
// the write path allocates no per-key slice (pebble's batch.Set copies the key,
// so the buffer is free to reuse immediately after).
func appendLittTagKey(
	dst []byte,
	blockNumber uint64,
	kind byte,
	tag []byte,
	txIndex uint32,
	firstLogIndex uint32,
	txHash common.Hash,
) []byte {
	dst = append(dst, littTagKeyPrefix)
	dst = binary.BigEndian.AppendUint64(dst, blockNumber)
	dst = append(dst, kind)
	dst = append(dst, tag...)
	dst = binary.BigEndian.AppendUint32(dst, txIndex)
	dst = binary.BigEndian.AppendUint32(dst, firstLogIndex)
	return append(dst, txHash[:]...)
}

// scanMinTags is the number of tags above which a group is answered by scanning a block's keys of the
// group's kind, rather than by one seek per tag.
const scanMinTags = 32

// tagGroup is the tags one constrained dimension of a query accepts: a log matches the dimension
// when it carries any one of them.
type tagGroup struct {
	// kind is the kind byte of every tag in the group.
	kind byte
	// tags are the kind-prefixed tags of the group.
	tags [][]byte
	// members holds the tags without their kind byte. It is nil for a group answered by seeks.
	members map[string]struct{}
}

// newTagGroup returns the group of the kind-prefixed tags, all of the given kind.
func newTagGroup(kind byte, tags [][]byte) tagGroup {
	group := tagGroup{kind: kind, tags: tags}
	// A seek per tag opens an iterator per tag, so its cost grows with the tag count. A scan visits
	// the block's keys of the kind, so its cost grows with the block's logs and not with the tag count.
	// At scanMinTags tags the seeks cost about what a scan of a 5,000-log block does. Beyond that the
	// scan is the cheaper path for any block that size or smaller, and for a denser block its cost is
	// still capped by the block's logs where the seeks' is not.
	if len(tags) > scanMinTags {
		group.members = tagMembers(tags)
	}
	return group
}

// tagMembers returns the set of the kind-prefixed tags with their kind bytes removed.
func tagMembers(tags [][]byte) map[string]struct{} {
	members := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		members[string(tag[1:])] = struct{}{}
	}
	return members
}

// topicTag returns the kind-prefixed tag of a topic at the given position.
func topicTag(position int, topic common.Hash) []byte {
	return append([]byte{tagKindTopic0 + byte(position)}, topic[:]...) //nolint:gosec // position < maxIndexedTopics
}

// criteriaTagGroups returns one tag group per constrained dimension of crit: the address list, then
// each non-empty topic position. A log matches crit when it matches every group (logfilter.MatchLog).
func criteriaTagGroups(crit filters.FilterCriteria) []tagGroup {
	var groups []tagGroup
	if len(crit.Addresses) > 0 {
		tags := make([][]byte, 0, len(crit.Addresses))
		for _, addr := range crit.Addresses {
			tags = append(tags, append([]byte{tagKindAddress}, addr[:]...))
		}
		groups = append(groups, newTagGroup(tagKindAddress, tags))
	}
	for p, topicList := range crit.Topics {
		if p >= maxIndexedTopics || len(topicList) == 0 {
			continue
		}
		tags := make([][]byte, 0, len(topicList))
		for _, topic := range topicList {
			tags = append(tags, topicTag(p, topic))
		}
		groups = append(groups, newTagGroup(tagKindTopic0+byte(p), tags)) //nolint:gosec // p < maxIndexedTopics
	}
	return groups
}

// tagWidth returns the byte width of a tag of the given kind.
func tagWidth(kind byte) int {
	if kind == tagKindAddress {
		return littAddrTagLen
	}
	return littTopicTagLen
}

// parseLittTagKey extracts the transaction index and ref (first log index + tx
// hash) from a tag key's trailing suffix. The kind byte fixes the tag width.
func parseLittTagKey(key []byte) (txIndex uint32, ref littTagRef, err error) {
	if len(key) < 1+blockNumLen+1 {
		return 0, littTagRef{}, fmt.Errorf("corrupt receipt tag key %x", key)
	}
	suffixStart := 1 + blockNumLen + 1 + tagWidth(key[1+blockNumLen])
	if len(key) != suffixStart+littTagSuffixLen {
		return 0, littTagRef{}, fmt.Errorf("corrupt receipt tag key %x", key)
	}
	suffix := key[suffixStart:]
	ref.firstLogIndex = binary.BigEndian.Uint32(suffix[littTxIndexLen:])
	copy(ref.txHash[:], suffix[littTxIndexLen+littLogIndexLen:])
	return binary.BigEndian.Uint32(suffix), ref, nil
}

// prefixSuccessor returns the smallest key strictly greater than every key
// beginning with prefix. Tag prefixes start with the 't' marker, so a non-0xff
// byte always exists and the nil (all-0xff) case can't arise here.
func prefixSuccessor(prefix []byte) []byte {
	out := make([]byte, len(prefix))
	copy(out, prefix)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i] != 0xff {
			out[i]++
			return out[:i+1]
		}
	}
	return nil
}

// stageTagKeys writes the tag keys for every log of a block's receipts, in block order, onto the index batch.
// Values are nil — all information is in the key — so re-staging the same data (crash replay) is idempotent.
func (s *littReceiptStore) stageTagKeys(batch dbtypes.Batch, receipts []receipthash.IndexedReceipt) error {
	scratch := make([]byte, 0, littTagKeyMaxLen)
	for i := range receipts {
		receipt := &receipts[i]
		txHash := receipt.Receipt.TxHash()
		for _, lg := range receipt.Receipt.Logs() {
			address := lg.Address()
			scratch = appendLittTagKey(scratch[:0], receipt.BlockNumber, tagKindAddress, address[:],
				receipt.TransactionIndex, receipt.FirstLogIndex, txHash)
			if err := batch.Set(scratch, nil); err != nil {
				return fmt.Errorf("stage an address tag key: %w", err)
			}
			for p, topic := range lg.Topics() {
				//nolint:gosec // NewHashableLog() bounds p below maxIndexedTopics
				kind := tagKindTopic0 + byte(p)
				scratch = appendLittTagKey(scratch[:0], receipt.BlockNumber, kind, topic[:],
					receipt.TransactionIndex, receipt.FirstLogIndex, txHash)
				if err := batch.Set(scratch, nil); err != nil {
					return fmt.Errorf("stage a topic tag key: %w", err)
				}
			}
		}
	}
	return nil
}

// filterLogsByTags answers a getLogs query from the tag index. Each block is
// independent — its candidate intersection and the point-reads of the surviving
// receipts touch only that block's keys — so a range is fanned across a bounded
// worker pool (logFilterParallelism) instead of walked one block at a time.
// This parallelizes both the per-block index scans and the litt body reads,
// which dominate wide-range latency. Results are exact (logfilter.MatchLogForQuery re-verifies
// after decode) and stay in (block, txIndex) order via the indexed buffer.
func (s *littReceiptStore) filterLogsByTags(
	ctx context.Context,
	fromBlock uint64,
	toBlock uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	toBlock = min(toBlock, s.latestVersion.Load())
	fromBlock = max(fromBlock, s.earliestVersion.Load())
	if fromBlock > toBlock {
		return nil, nil
	}

	groups := criteriaTagGroups(crit)
	nBlocks := int(toBlock - fromBlock + 1) //nolint:gosec // bounded by the caller's range cap

	// One result slot per block, written by exactly one worker, so the merged
	// output keeps block order regardless of completion order. errgroup caps
	// concurrency at the configured limit and hands the next block to whichever
	// worker frees up, load-balancing across the skewed per-block cost.
	//
	// budget.Reserve aborts the fan-out once matched logs exceed its cap: the
	// tripping worker returns the budget's error, which cancels the group so
	// already-scheduled blocks bail before reading, and the loop stops queueing
	// new blocks.
	// egCtx derives from the caller's request context, so a client disconnect
	// cancels the group the same way a budget trip does.
	results := make([][]*ethtypes.Log, nBlocks)
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(s.logFilterParallelism)
	for i := 0; i < nBlocks; i++ {
		if egCtx.Err() != nil {
			break
		}
		eg.Go(func() error {
			if egCtx.Err() != nil {
				return nil // group already cancelled; skip without overwriting the cause
			}
			block := fromBlock + uint64(i) //nolint:gosec // i < nBlocks
			blockLogs, err := s.blockLogs(egCtx, block, groups, crit, budget)
			if err != nil {
				return err
			}
			results[i] = blockLogs
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	logs := make([]*ethtypes.Log, 0, budget.UsedCount())
	for _, blockLogs := range results {
		logs = append(logs, blockLogs...)
	}
	return logs, nil
}

// blockLogs answers the query for one block: intersect the tag candidates, then
// point-read and match the surviving receipts. Returns nil when nothing matches.
func (s *littReceiptStore) blockLogs(
	ctx context.Context,
	block uint64,
	groups []tagGroup,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		// No address or topic narrows the candidates, so every log-bearing receipt would be one. One read
		// of the block's value replaces a point read per transaction.
		return s.wholeBlockLogs(ctx, block, crit, budget)
	}
	candidates, err := s.blockTagCandidates(block, groups)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	return s.candidateBlockLogs(ctx, candidates, crit, budget)
}

// blockTagCandidates returns the block's transactions that some tag of every group names. groups must not be empty.
func (s *littReceiptStore) blockTagCandidates(blockNumber uint64, groups []tagGroup) (map[uint32]littTagRef, error) {
	groupSets := make([]map[uint32]littTagRef, len(groups))
	for gi, group := range groups {
		set, err := s.groupCandidates(blockNumber, group)
		if err != nil {
			return nil, err
		}
		if len(set) == 0 {
			return nil, nil // this dimension matched nothing; intersection empty
		}
		groupSets[gi] = set
	}

	// Intersect, seeding from the smallest set to minimize membership checks.
	result := groupSets[0]
	for _, gs := range groupSets[1:] {
		if len(gs) < len(result) {
			result, gs = gs, result
		}
		for txIndex := range result {
			if _, ok := gs[txIndex]; !ok {
				delete(result, txIndex)
			}
		}
		if len(result) == 0 {
			return nil, nil
		}
	}
	return result, nil
}

// groupCandidates returns the block's transactions that some tag of group names.
func (s *littReceiptStore) groupCandidates(blockNumber uint64, group tagGroup) (map[uint32]littTagRef, error) {
	set := make(map[uint32]littTagRef)
	if group.members != nil {
		if err := s.scanKindRange(blockNumber, group, set); err != nil {
			return nil, err
		}
		return set, nil
	}
	for _, tag := range group.tags {
		// The index iterator has no SeekGE, so a scan bounded to the tag's prefix stands in for a seek.
		prefix := littTagTagKey(blockNumber, tag)
		if err := s.scanTagRange(prefix, prefixSuccessor(prefix), set); err != nil {
			return nil, err
		}
	}
	return set, nil
}

// scanKindRange walks the block's keys of group's kind, adding the txIndex -> ref of every entry whose
// tag is one of group's members into dst.
func (s *littReceiptStore) scanKindRange(blockNumber uint64, group tagGroup, dst map[uint32]littTagRef) error {
	prefix := littTagTagKey(blockNumber, []byte{group.kind})
	iter, err := s.index.NewIter(&dbtypes.IterOptions{LowerBound: prefix, UpperBound: prefixSuccessor(prefix)})
	if err != nil {
		return err
	}
	defer func() { _ = iter.Close() }()

	tagStart := len(prefix)
	tagEnd := tagStart + tagWidth(group.kind)
	for ; iter.Valid(); iter.Next() {
		key := iter.Key()
		// Only a key under a member tag is parsed, as when each tag is seeked: a malformed key under
		// any other tag, or too short to hold one, is not this query's to report.
		if len(key) < tagEnd {
			continue
		}
		// The conversion in a map index does not allocate.
		if _, ok := group.members[string(key[tagStart:tagEnd])]; !ok {
			continue
		}
		txIndex, ref, err := parseLittTagKey(key)
		if err != nil {
			return err
		}
		dst[txIndex] = ref
	}
	return iter.Error()
}

// scanTagRange walks [lower, upper) of the tag keyspace, adding every entry's
// txIndex -> ref into dst.
func (s *littReceiptStore) scanTagRange(lower, upper []byte, dst map[uint32]littTagRef) error {
	iter, err := s.index.NewIter(&dbtypes.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return err
	}
	defer func() { _ = iter.Close() }()

	for ; iter.Valid(); iter.Next() {
		txIndex, ref, err := parseLittTagKey(iter.Key())
		if err != nil {
			return err
		}
		dst[txIndex] = ref
	}
	return iter.Error()
}

// candidateBlockLogs point-reads the candidate receipts from litt by tx hash,
// in transaction-index order, and applies the exact logfilter.MatchLogForQuery predicate. A
// missing receipt is skipped, not an error: litt TTL GC can reclaim a body
// between the index scan and the read.
func (s *littReceiptStore) candidateBlockLogs(
	ctx context.Context,
	candidates map[uint32]littTagRef,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	txIndexes := make([]uint32, 0, len(candidates))
	for txIndex := range candidates {
		txIndexes = append(txIndexes, txIndex)
	}
	sort.Slice(txIndexes, func(i, j int) bool { return txIndexes[i] < txIndexes[j] })

	var logs []*ethtypes.Log
	for _, txIndex := range txIndexes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if budget.Tripped() {
			return nil, budget.Err()
		}

		ref := candidates[txIndex]
		bz, exists, err := s.receipts.Get(ref.txHash[:])
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		receipt, hasLogs, err := decodeScannedReceipt(ref.txHash, bz, budget)
		if err != nil {
			return nil, err
		}
		if !hasLogs {
			continue
		}
		logs, err = appendReceiptLogs(ctx, logs, &receipt, crit, budget)
		if err != nil {
			return nil, err
		}
	}
	return logs, nil
}

// wholeBlockLogs reads every receipt of the block from its block value, in execution order, and applies the exact
// logfilter.MatchLogForQuery predicate. A block whose value litt TTL GC has reclaimed has no logs.
func (s *littReceiptStore) wholeBlockLogs(
	ctx context.Context,
	block uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if budget.Tripped() {
		return nil, budget.Err()
	}
	value, exists, err := s.receipts.Get(littBlockKey(block))
	if err != nil {
		return nil, fmt.Errorf("read receipts for block %d: %w", block, err)
	}
	if !exists {
		return nil, nil
	}
	entries, err := deserializeBlockValue(value)
	if err != nil {
		return nil, fmt.Errorf("decode receipts for block %d: %w", block, err)
	}

	var logs []*ethtypes.Log
	for _, entry := range entries {
		receipt, hasLogs, err := decodeScannedReceipt(entry.txHash, entry.record, budget)
		if err != nil {
			return nil, err
		}
		if !hasLogs {
			continue
		}
		logs, err = appendReceiptLogs(ctx, logs, &receipt, crit, budget)
		if err != nil {
			return nil, err
		}
	}
	return logs, nil
}

// decodeScannedReceipt charges record's stored length to budget and decodes it. hasLogs is false
// when record holds no logs, in which case record is neither charged nor decoded. It returns the
// budget's error unwrapped, which the RPC layer shows to the caller.
func decodeScannedReceipt(txHash common.Hash, record []byte, budget *logfilter.LogBudget) (receipt receipthash.IndexedReceipt, hasLogs bool, err error) {
	if receiptRecordHasNoLogs(record) {
		return receipthash.IndexedReceipt{}, false, nil
	}
	if err := budget.ReserveScan(int64(len(record))); err != nil {
		return receipthash.IndexedReceipt{}, false, err
	}
	receipt, err = decodeReceiptRecord(record)
	if err != nil {
		return receipthash.IndexedReceipt{}, false, fmt.Errorf("decode receipt %s: %w", txHash, err)
	}
	return receipt, true, nil
}

// receiptRecordHasNoLogs reports whether record is a version 2 record whose logs bloom is empty.
func receiptRecordHasNoLogs(record []byte) bool {
	if len(record) < receiptRecordV2HeaderLen || record[0] != receiptRecordV2 {
		return false
	}
	bloom := record[receiptRecordV2HeaderLen-logsBloomLen : receiptRecordV2HeaderLen]
	return bytes.Equal(bloom, emptyLogsBloom[:])
}

var emptyLogsBloom [logsBloomLen]byte

// appendReceiptLogs appends the logs of receipt that crit matches to logs, charging each to budget. Its only errors
// are ctx's and the budget's, returned as they are: the RPC layer shows the budget's message to the caller.
func appendReceiptLogs(
	ctx context.Context,
	logs []*ethtypes.Log,
	receipt *receipthash.IndexedReceipt,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	for _, lg := range receipthash.ConvertToEthLogs(receipt) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if budget.Tripped() {
			return nil, budget.Err()
		}
		if !logfilter.MatchLogForQuery(ctx, lg, crit) {
			continue
		}
		if err := budget.Reserve(lg); err != nil {
			return nil, err
		}
		logs = append(logs, lg)
	}
	return logs, nil
}
