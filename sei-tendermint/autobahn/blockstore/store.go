// Package blockstore provides LittDB-backed storage for Autobahn consensus.
package blockstore

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	littdb "github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt/littbuilder"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/seilog"
)

// tableName is the single table holding every record kind, despite the name.
//
// It is persisted layout rather than just an identifier: littdb stores a table's data at
// <root>/<tableName>/segments, so changing it makes New open a fresh empty table and leaves
// data under the old name unreachable.
const tableName = "blocks"

var logger = seilog.NewLogger("tendermint", "autobahn", "blockstore")

// Store is the durable backing store for the consensus state machine. It persists complete
// CommitQC groups, indexed by RoadHeight and road block header hash, and execution records.
// All methods are safe for concurrent use.
//
// Writes are visible immediately. Flush makes all previously completed writes
// durable. A crash can lose an unflushed suffix, but surviving records have no
// gaps: a CommitQC and all its lane blocks survive together, and application
// records never survive without their preceding QC group and app records.
//
// Each write stream must advance by one RoadHeight. At each road, WriteBlock must
// precede WriteAppProposal, which must precede WriteAppQC. Rejected writes store
// nothing. Record reads below First and full-block reads below FirstBlock return
// ErrPruned; absent records at or above their floor return None. Hash lookups
// return None for unknown or pruned SuperBlocks.
type Store struct {
	status     utils.Watch[*storeStatus]
	first      atomic.Uint64
	firstBlock atomic.Uint64
	db         littdb.DB
	table      littdb.Table
}

// floors holds the recovered record and full-block retention floors.
type floors struct {
	records types.RoadHeight
	blocks  types.RoadHeight
}

// storeStatus is the store's write cursors and the road blocks they cover.
type storeStatus struct {
	suffix utils.Option[SuffixRange]
	// seed holds the CommitQC of a seeded road while suffix.First still sits at that road.
	seed utils.Option[*types.CommitQC]
	// blocks holds the road blocks of roads [max(suffix.First, firstBlock), suffix.NextBlock).
	blocks map[types.RoadHeight]*types.RoadBlock
	// nextDurable is the lowest road whose block or seed is not durable yet.
	nextDurable types.RoadHeight
	// blockDataLake is the data lake the store writes its block and AppQC records to.
	blockDataLake utils.Option[*blocklake.BlockDataLake]
}

// SuffixRange contains the road cursors restored by startup recovery.
// First <= NextAppQC <= NextAppProposal <= NextBlock.
type SuffixRange struct {
	// First is the latest AppQC's road, or the first retained QC's road if no AppQC exists.
	First types.RoadHeight
	// NextAppQC is the next road awaiting a persisted AppQC.
	NextAppQC types.RoadHeight
	// NextAppProposal is the next road awaiting a persisted AppProposal.
	NextAppProposal types.RoadHeight
	// NextBlock is the next road awaiting a persisted block.
	NextBlock types.RoadHeight
}

// Suffix is a recovery snapshot of retained blocks, application proposals, and application QCs.
type Suffix struct {
	// Ranges of elements in the suffix.
	// None if the BlockStore is empty.
	Status utils.Option[SuffixRange]
	// Seed holds the CommitQC of the road at Status.First when the store started from a
	// header-only seed and no later road has an AppQC yet.
	Seed utils.Option[*types.CommitQC]
	// Elements which constitute the suffix.
	Blocks       []*types.RoadBlock
	AppProposals []*types.AppProposal
	AppQCs       []*types.AppQC
}

// New opens a consensus block store, restores its retention floor and write cursors, and writes
// config.Seed when it is set.
func New(config *Config) (*Store, error) {
	start := time.Now()
	logger.Info("Opening the block store")
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("config.Validate(): %w", err)
	}
	db, err := littbuilder.NewDB(config.Litt)
	if err != nil {
		return nil, fmt.Errorf("littbuilder.NewDB(): %w", err)
	}

	s := &Store{db: db, status: utils.NewWatch(&storeStatus{blocks: map[types.RoadHeight]*types.RoadBlock{}})}
	Global.pruneWatermarkAt().Set(0)

	// Every record kind lives in one table with a single write shard. The store
	// relies on LittDB's single-shard in-write-order crash atomicity (after a
	// crash the surviving writes form a contiguous prefix of the write order,
	// never a gapped subset), which is the durability guarantee the
	// Store contract promises its caller. It also backs
	// write-order recovery scans. ShardingFactor > 1, or splitting the kinds
	// across several tables, would void this.
	tableConfig := littdb.DefaultTableConfig(tableName)
	tableConfig.TTL = config.RetentionTime
	tableConfig.WriteCacheSize = config.WriteCacheSize
	tableConfig.GCFilter = s.gcFilter
	tableConfig.ShardingFactor = 1 // DO NOT CHANGE!!
	table, err := db.BuildTable(tableConfig)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("db.BuildTable(): %w", err)
	}
	s.table = table
	recovered, err := s.recoverWatermark()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("s.recoverWatermark(): %w", err)
	}
	suffix, err := s.readSuffix()
	if err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("s.readSuffix(): %w", err)
	}
	if err := s.restore(recovered, suffix); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("s.restore(%+v): %w", recovered, err)
	}
	if seed, ok := config.Seed.Get(); ok {
		if err := s.seed(seed); err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("s.seed(): %w", err)
		}
	}
	logger.Info("Opened the block store", "elapsed", time.Since(start))
	return s, nil
}

// recoverWatermark restores the record and full-block floors from the oldest surviving SuperBlock
// or seeded CommitQC. A non-empty store without either cannot supply a recovery anchor.
func (s *Store) recoverWatermark() (floors, error) {
	it, err := s.table.Iterator(false)
	if err != nil {
		return floors{}, fmt.Errorf("s.table.Iterator(false): %w", err)
	}
	defer func() { _ = it.Close() }()
	empty := true
	for {
		ok, err := it.Next()
		if err != nil {
			return floors{}, fmt.Errorf("it.Next(): %w", err)
		}
		if !ok {
			break
		}
		key, isPrimary, err := it.GetKey()
		if err != nil {
			return floors{}, fmt.Errorf("it.GetKey(): %w", err)
		}
		if !isPrimary {
			continue
		}
		recordKey, err := decodeLedgerKey(key)
		if err != nil {
			return floors{}, fmt.Errorf("decodeLedgerKey(): %w", err)
		}
		empty = false
		switch recordKey.kind {
		case kindBlock:
			key, err := recordKey.decodeBlock()
			if err != nil {
				return floors{}, fmt.Errorf("recordKey.decodeBlock(): %w", err)
			}
			return floors{records: key.Height, blocks: key.Height}, nil
		case kindCommitQC:
			key, err := recordKey.decodeCommitQC()
			if err != nil {
				return floors{}, fmt.Errorf("recordKey.decodeCommitQC(): %w", err)
			}
			return floors{records: key.Height, blocks: key.Height + 1}, nil
		case kindAppQC:
			if _, err := recordKey.decodeAppQC(); err != nil {
				return floors{}, fmt.Errorf("recordKey.decodeAppQC(): %w", err)
			}
		case kindAppProp:
			if _, err := recordKey.decodeAppProposal(); err != nil {
				return floors{}, fmt.Errorf("recordKey.decodeAppProposal(): %w", err)
			}
		default:
			return floors{}, fmt.Errorf("invalid primary ledger key %x", key)
		}
	}
	if !empty {
		return floors{}, fmt.Errorf("corrupt store: no SuperBlock or seed CommitQC in non-empty store")
	}
	return floors{}, nil
}

// getRecord reads the serialized payload at key.
func (s *Store) getRecord(key ledgerKey) ([]byte, bool, error) {
	value, exists, err := s.table.Get(key.bytes())
	if err != nil {
		return nil, false, fmt.Errorf("s.table.Get(%x): %w", key.bytes(), err)
	}
	return value, exists, nil
}

// readSuffix reads complete primary records from the latest AppQC onward.
func (s *Store) readSuffix() (Suffix, error) {
	it, err := s.table.Iterator(true)
	if err != nil {
		return Suffix{}, fmt.Errorf("s.table.Iterator(true): %w", err)
	}
	defer func() { _ = it.Close() }()
	var suffix Suffix

	var first types.RoadHeight
	gotAppQC := false
	for {
		ok, err := it.Next()
		if err != nil {
			return Suffix{}, fmt.Errorf("it.Next(): %w", err)
		}
		if !ok {
			break
		}
		rawKey, isPrimary, err := it.GetKey()
		if err != nil {
			return Suffix{}, fmt.Errorf("it.GetKey(): %w", err)
		}
		if !isPrimary {
			continue
		}
		key, err := decodeLedgerKey(rawKey)
		if err != nil {
			return Suffix{}, fmt.Errorf("decodeLedgerKey(): %w", err)
		}
		var height types.RoadHeight
		switch key.kind {
		case kindBlock:
			key, err := key.decodeBlock()
			if err != nil {
				return Suffix{}, fmt.Errorf("key.decodeBlock(): %w", err)
			}
			height = key.Height
		case kindCommitQC:
			key, err := key.decodeCommitQC()
			if err != nil {
				return Suffix{}, fmt.Errorf("key.decodeCommitQC(): %w", err)
			}
			height = key.Height
		case kindAppQC:
			key, err := key.decodeAppQC()
			if err != nil {
				return Suffix{}, fmt.Errorf("key.decodeAppQC(): %w", err)
			}
			height = key.Height
			if !gotAppQC {
				first = height
				gotAppQC = true
			}
		case kindAppProp:
			key, err := key.decodeAppProposal()
			if err != nil {
				return Suffix{}, fmt.Errorf("key.decodeAppProposal(): %w", err)
			}
			height = key.Height
		default:
			return Suffix{}, fmt.Errorf("invalid primary ledger key %x", key)
		}
		if !gotAppQC || height >= first {
			value, err := it.GetValue()
			if err != nil {
				return Suffix{}, fmt.Errorf("it.GetValue(): %w", err)
			}
			switch key.kind {
			case kindBlock:
				block, err := DecodeBlock(value)
				if err != nil {
					return Suffix{}, fmt.Errorf("DecodeBlock(): %w", err)
				}
				suffix.Blocks = append(suffix.Blocks, block)
			case kindCommitQC:
				qc, err := types.CommitQCConv.Unmarshal(value)
				if err != nil {
					return Suffix{}, fmt.Errorf("types.CommitQCConv.Unmarshal(): %w", err)
				}
				if qc.Height() != height {
					return Suffix{}, types.ErrUnexpectedHeight
				}
				if suffix.Seed.IsPresent() {
					return Suffix{}, fmt.Errorf("multiple seed CommitQCs in suffix")
				}
				suffix.Seed = utils.Some(qc)
			case kindAppQC:
				qc, err := types.AppQCConv.Unmarshal(value)
				if err != nil {
					return Suffix{}, fmt.Errorf("types.AppQCConv.Unmarshal(): %w", err)
				}
				if qc.Proposal().Height() != height {
					return Suffix{}, types.ErrUnexpectedHeight
				}
				suffix.AppQCs = append(suffix.AppQCs, qc)
			case kindAppProp:
				proposal, err := types.AppProposalConv.Unmarshal(value)
				if err != nil {
					return Suffix{}, fmt.Errorf("types.AppProposalConv.Unmarshal(): %w", err)
				}
				if proposal.Height() != height {
					return Suffix{}, types.ErrUnexpectedHeight
				}
				suffix.AppProposals = append(suffix.AppProposals, proposal)
			}
		}
		if gotAppQC && (key.kind == kindBlock || key.kind == kindCommitQC) && height <= first {
			break
		}
	}
	if seed, ok := suffix.Seed.Get(); ok && gotAppQC && seed.Height() < first {
		suffix.Seed = utils.None[*types.CommitQC]()
	}
	suffix.Blocks = slices.DeleteFunc(suffix.Blocks, func(block *types.RoadBlock) bool { return gotAppQC && block.QC().Height() < first })
	suffix.AppQCs = slices.DeleteFunc(suffix.AppQCs, func(qc *types.AppQC) bool { return gotAppQC && qc.Proposal().Height() < first })
	suffix.AppProposals = slices.DeleteFunc(suffix.AppProposals, func(proposal *types.AppProposal) bool { return gotAppQC && proposal.Height() < first })
	slices.Reverse(suffix.Blocks)
	slices.Reverse(suffix.AppQCs)
	slices.Reverse(suffix.AppProposals)
	return suffix, nil
}

// Flush makes all previously returned writes durable.
func (s *Store) Flush() error {
	// Every block below next was written before the flush, so the flush covers it.
	next := s.nextBlock()
	if err := s.table.Flush(); err != nil {
		return fmt.Errorf("s.table.Flush(): %w", err)
	}
	for status, ctrl := range s.status.Lock() {
		status.nextDurable = max(status.nextDurable, next)
		ctrl.Updated()
	}
	return nil
}

// Close releases the underlying LittDB.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("s.db.Close(): %w", err)
	}
	return nil
}

// WriteBlock writes block, the next block of the store. With a data lake set, it then writes the record to the data
// lake, waiting while the data lake is behind until ctx is done.
func (s *Store) WriteBlock(ctx context.Context, block *types.RoadBlock) error {
	height := block.QC().Height()
	var lake utils.Option[*blocklake.BlockDataLake]
	var written []byte

	for status := range s.status.Lock() {
		current, ok := status.suffix.Get()
		if !ok {
			current = SuffixRange{
				First:           height,
				NextBlock:       height,
				NextAppQC:       height,
				NextAppProposal: height,
			}
		}
		if current.NextBlock != height {
			return fmt.Errorf("block height %d, expected %d: %w", height, current.NextBlock, types.ErrUnexpectedHeight)
		}
		record := encodeBlock(block)
		if err := s.table.Put(record.Key.bytes(), record.Value, record.Aliases...); err != nil {
			return fmt.Errorf("s.table.Put(%x): %w", record.Key.bytes(), err)
		}
		if !ok {
			// Reads below the first QC must return ErrPruned before and after reopening.
			s.setPruneWatermark(height)
		}
		current.NextBlock = height + 1
		status.suffix = utils.Some(current)
		status.blocks[height] = block
		lake, written = status.blockDataLake, record.Value
	}
	// Written with the lock released, since the data lake makes the write wait while it is behind.
	if target, ok := lake.Get(); ok {
		if err := target.WriteBlock(ctx, height, written); err != nil {
			return fmt.Errorf("write block %d to the data lake: %w", height, err)
		}
	}
	return nil
}

// WriteAppQC writes appQC, the next AppQC of the store. With a data lake set, it then writes the record to the data
// lake, waiting while the data lake is behind until ctx is done.
func (s *Store) WriteAppQC(ctx context.Context, appQC *types.AppQC) error {
	height := appQC.Proposal().Height()
	var lake utils.Option[*blocklake.BlockDataLake]
	var written []byte
	for status := range s.status.Lock() {
		current, ok := status.suffix.Get()
		if !ok || current.NextAppProposal <= height {
			return fmt.Errorf("AppQC %d: %w", height, types.ErrMissingAppProposal)
		}
		if current.NextAppQC != height {
			return fmt.Errorf("AppQC.Index() = %d, want %d: %w",
				height, current.NextAppQC, types.ErrUnexpectedHeight)
		}

		record := encodeAppQC(appQC)
		if err := s.table.Put(record.Key.bytes(), record.Value, record.Aliases...); err != nil {
			return fmt.Errorf("s.table.Put(%x): %w", record.Key.bytes(), err)
		}
		// An AppQC follows the local AppProposal, which follows local execution,
		// so execution needs no block below it.
		for n := current.First; n < height; n++ {
			delete(status.blocks, n)
		}
		if seed, ok := status.seed.Get(); ok && seed.Height() < height {
			status.seed = utils.None[*types.CommitQC]()
		}
		current.First = height
		current.NextAppQC = height + 1
		status.suffix = utils.Some(current)
		lake, written = status.blockDataLake, record.Value
	}
	// Written with the lock released, since the data lake makes the write wait while it is behind.
	if target, ok := lake.Get(); ok {
		if err := target.WriteAppQC(ctx, height, written); err != nil {
			return fmt.Errorf("write AppQC %d to the data lake: %w", height, err)
		}
	}
	return nil
}

// SetBlockDataLake makes the store write each block and AppQC record it writes from now on to lake, and keep every
// record lake has not made crash durable when pruning. From then on the store's writes must come from one goroutine
// at a time, since the data lake takes each kind of record in road order. A write the data lake fails returns its
// error, after the record is in the store.
func (s *Store) SetBlockDataLake(lake *blocklake.BlockDataLake) {
	for status := range s.status.Lock() {
		status.blockDataLake = utils.Some(lake)
	}
}

func (s *Store) WriteAppProposal(appProposal *types.AppProposal) error {
	height := appProposal.Height()
	if height == utils.Max[types.RoadHeight]() {
		return fmt.Errorf("road height cannot advance: %w", types.ErrUnexpectedHeight)
	}
	for status := range s.status.Lock() {
		current, ok := status.suffix.Get()
		if !ok || current.NextBlock <= height {
			return fmt.Errorf("AppProposal %d: %w", height, types.ErrMissingQC)
		}
		if current.NextAppProposal != height {
			return fmt.Errorf("AppProposal.Index() = %v, want %v: %w",
				height, current.NextAppProposal, types.ErrUnexpectedHeight)
		}

		record := encodeAppProposal(appProposal)
		if err := s.table.Put(record.Key.bytes(), record.Value, record.Aliases...); err != nil {
			return fmt.Errorf("s.table.Put(%x): %w", record.Key.bytes(), err)
		}
		current.NextAppProposal = height + 1
		status.suffix = utils.Some(current)
		return nil
	}
	panic("unreachable")
}

// ReadSuffix returns a validated recovery snapshot.
func (s *Store) ReadSuffix() (Suffix, error) {
	// Exclude writes and pruning until the snapshot is validated.
	for range s.status.Lock() {
		suffix, err := s.readSuffix()
		if err != nil {
			return Suffix{}, fmt.Errorf("s.readSuffix(): %w", err)
		}
		return validateSuffix(suffix)
	}
	panic("unreachable")
}

// writeSeedCommitQC writes commitQC as the header-only seed of an empty store.
func (s *Store) writeSeedCommitQC(commitQC *types.CommitQC) error {
	height := commitQC.Height()
	if height == utils.Max[types.RoadHeight]() {
		return fmt.Errorf("road height cannot advance: %w", types.ErrUnexpectedHeight)
	}
	for status := range s.status.Lock() {
		if status.suffix.IsPresent() {
			return fmt.Errorf("cannot seed non-empty store: %w", types.ErrUnexpectedHeight)
		}
		record := encodeCommitQC(commitQC)
		if err := s.table.Put(record.Key.bytes(), record.Value, record.Aliases...); err != nil {
			return fmt.Errorf("s.table.Put(%x): %w", record.Key.bytes(), err)
		}
		// Reads below the seed return ErrPruned; full block reads start at height+1.
		s.setSeedWatermarks(height)
		status.suffix = utils.Some(SuffixRange{
			First:           height,
			NextBlock:       height + 1,
			NextAppProposal: height,
			NextAppQC:       height,
		})
		status.seed = utils.Some(commitQC)
		return nil
	}
	panic("unreachable")
}

func (s *Store) ReadLaneBlock(pos types.LaneBlockPos) (utils.Option[*types.LaneBlock], error) {
	if pos.Height < s.FirstBlock() {
		return utils.None[*types.LaneBlock](), types.ErrPruned
	}
	value, exists, err := s.getRecord((laneBlockKey{Height: pos.Height, Offset: pos.Offset}).encode())
	if err != nil {
		return utils.None[*types.LaneBlock](), fmt.Errorf("s.getRecord(): %w", err)
	}
	if !exists {
		return utils.None[*types.LaneBlock](), nil
	}
	block, err := types.LaneBlockConv.Unmarshal(value)
	if err != nil {
		return utils.None[*types.LaneBlock](), fmt.Errorf("types.LaneBlockConv.Unmarshal(): %w", err)
	}
	return utils.Some(block), nil
}

func (s *Store) ReadBlock(n types.RoadHeight) (utils.Option[*types.RoadBlock], error) {
	if n < s.FirstBlock() {
		return utils.None[*types.RoadBlock](), types.ErrPruned
	}
	value, exists, err := s.getRecord((blockKey{Height: n}).encode())
	if err != nil {
		return utils.None[*types.RoadBlock](), fmt.Errorf("s.getRecord(): %w", err)
	}
	if !exists {
		return utils.None[*types.RoadBlock](), nil
	}
	block, err := DecodeBlock(value)
	if err != nil {
		return utils.None[*types.RoadBlock](), fmt.Errorf("DecodeBlock(): %w", err)
	}
	return utils.Some(block), nil
}

func (s *Store) ReadBlockByHash(hash types.RoadBlockHeaderHash) (utils.Option[*types.RoadBlock], error) {
	value, exists, err := s.getRecord((blockHashKey{Hash: hash}).encode())
	if err != nil {
		return utils.None[*types.RoadBlock](), fmt.Errorf("s.getRecord(): %w", err)
	}
	if !exists {
		return utils.None[*types.RoadBlock](), nil
	}
	// Pruned hash lookups do not decode values that are no longer served.
	if len(value) >= 8 && types.RoadHeight(binary.BigEndian.Uint64(value)) < s.FirstBlock() {
		return utils.None[*types.RoadBlock](), nil
	}
	block, err := DecodeBlock(value)
	if err != nil {
		return utils.None[*types.RoadBlock](), fmt.Errorf("DecodeBlock(): %w", err)
	}
	if block.QC().Height() < s.FirstBlock() {
		return utils.None[*types.RoadBlock](), nil
	}
	if block.Header().Hash() != hash {
		return utils.None[*types.RoadBlock](), types.ErrQCBlocksMismatch
	}
	return utils.Some(block), nil
}

func (s *Store) ReadQC(n types.RoadHeight) (utils.Option[*types.FullCommitQC], error) {
	// Below-watermark blocks are not served, so neither is their covering QC.
	if n < s.FirstBlock() {
		return utils.None[*types.FullCommitQC](), types.ErrPruned
	}
	value, exists, err := s.getRecord((qcKey{Height: n}).encode())
	if err != nil {
		return utils.None[*types.FullCommitQC](), fmt.Errorf("s.getRecord(): %w", err)
	}
	if !exists {
		return utils.None[*types.FullCommitQC](), nil
	}
	qc, err := types.FullCommitQCConv.Unmarshal(value)
	if err != nil {
		return utils.None[*types.FullCommitQC](), fmt.Errorf("types.FullCommitQCConv.Unmarshal(): %w", err)
	}
	return utils.Some(qc), nil
}

// ReadCommitQC returns the CommitQC of road n. Reads below First return ErrPruned.
func (s *Store) ReadCommitQC(n types.RoadHeight) (utils.Option[*types.CommitQC], error) {
	if n < s.First() {
		return utils.None[*types.CommitQC](), types.ErrPruned
	}
	value, exists, err := s.getRecord((qcKey{Height: n}).encode())
	if err != nil {
		return utils.None[*types.CommitQC](), fmt.Errorf("s.getRecord(): %w", err)
	}
	if exists {
		qc, err := types.FullCommitQCConv.Unmarshal(value)
		if err != nil {
			return utils.None[*types.CommitQC](), fmt.Errorf("types.FullCommitQCConv.Unmarshal(): %w", err)
		}
		return utils.Some(qc.QC()), nil
	}
	value, exists, err = s.getRecord((commitQCKey{Height: n}).encode())
	if err != nil {
		return utils.None[*types.CommitQC](), fmt.Errorf("s.getRecord(): %w", err)
	}
	if !exists {
		return utils.None[*types.CommitQC](), nil
	}
	qc, err := types.CommitQCConv.Unmarshal(value)
	if err != nil {
		return utils.None[*types.CommitQC](), fmt.Errorf("types.CommitQCConv.Unmarshal(): %w", err)
	}
	return utils.Some(qc), nil
}

func (s *Store) ReadAppProposal(n types.RoadHeight) (utils.Option[*types.AppProposal], error) {
	if n < s.First() {
		return utils.None[*types.AppProposal](), types.ErrPruned
	}
	value, exists, err := s.getRecord((appProposalKey{Height: n}).encode())
	if err != nil {
		return utils.None[*types.AppProposal](), fmt.Errorf("s.getRecord(): %w", err)
	}
	if !exists {
		return utils.None[*types.AppProposal](), nil
	}
	appProposal, err := types.AppProposalConv.Unmarshal(value)
	if err != nil {
		return utils.None[*types.AppProposal](), fmt.Errorf("types.AppProposalConv.Unmarshal(): %w", err)
	}
	return utils.Some(appProposal), nil
}

func (s *Store) ReadAppQC(n types.RoadHeight) (utils.Option[*types.AppQC], error) {
	if n < s.First() {
		return utils.None[*types.AppQC](), types.ErrPruned
	}
	value, exists, err := s.getRecord((appQCKey{Height: n}).encode())
	if err != nil {
		return utils.None[*types.AppQC](), fmt.Errorf("s.getRecord(): %w", err)
	}
	if !exists {
		return utils.None[*types.AppQC](), nil
	}
	appQC, err := types.AppQCConv.Unmarshal(value)
	if err != nil {
		return utils.None[*types.AppQC](), fmt.Errorf("types.AppQCConv.Unmarshal(): %w", err)
	}
	return utils.Some(appQC), nil
}

// ReadBlockRecord returns the bytes the store keeps for the block of road n. Reads below FirstBlock return ErrPruned.
func (s *Store) ReadBlockRecord(n types.RoadHeight) (utils.Option[[]byte], error) {
	return s.readRecord(n, s.FirstBlock(), (blockKey{Height: n}).encode())
}

// ReadAppQCRecord returns the bytes the store keeps for the AppQC of road n, which types.AppQCConv decodes. Reads
// below First return ErrPruned.
func (s *Store) ReadAppQCRecord(n types.RoadHeight) (utils.Option[[]byte], error) {
	return s.readRecord(n, s.First(), (appQCKey{Height: n}).encode())
}

// readRecord returns the bytes stored at key, the record of road n.
func (s *Store) readRecord(n, floor types.RoadHeight, key ledgerKey) (utils.Option[[]byte], error) {
	if n < floor {
		return utils.None[[]byte](), types.ErrPruned
	}
	value, exists, err := s.getRecord(key)
	if err != nil {
		return utils.None[[]byte](), fmt.Errorf("s.getRecord(): %w", err)
	}
	if !exists {
		return utils.None[[]byte](), nil
	}
	return utils.Some(value), nil
}

// nextBlock returns the road of the next block to write, or 0 when the store is empty.
func (s *Store) nextBlock() types.RoadHeight {
	if current, ok := s.Status().Get(); ok {
		return current.NextBlock
	}
	return 0
}

// WaitForBlock returns the block of road n, waiting until a Flush has made it
// durable. It returns ErrPruned when n is below FirstBlock.
func (s *Store) WaitForBlock(ctx context.Context, n types.RoadHeight) (*types.RoadBlock, error) {
	for status, ctrl := range s.status.Lock() {
		if err := ctrl.WaitUntil(ctx, func() bool { return n < status.nextDurable }); err != nil {
			return nil, err
		}
		if n < s.FirstBlock() {
			return nil, types.ErrPruned
		}
		if block, ok := status.blocks[n]; ok {
			return block, nil
		}
	}
	stored, err := s.ReadBlock(n)
	if err != nil {
		return nil, fmt.Errorf("ReadBlock(%d): %w", n, err)
	}
	block, ok := stored.Get()
	if !ok {
		return nil, fmt.Errorf("block %d: %w", n, types.ErrNotFound)
	}
	return block, nil
}

// WaitForHeader returns the road block header of road n, waiting until a Flush has made it
// durable. It serves both full road blocks and seeded roads, returning ErrPruned below First.
func (s *Store) WaitForHeader(ctx context.Context, n types.RoadHeight) (*types.RoadBlockHeader, error) {
	for status, ctrl := range s.status.Lock() {
		if err := ctrl.WaitUntil(ctx, func() bool { return n < status.nextDurable }); err != nil {
			return nil, err
		}
		if n < s.First() {
			return nil, types.ErrPruned
		}
		if block, ok := status.blocks[n]; ok {
			return block.Header(), nil
		}
		if seed, ok := status.seed.Get(); ok && seed.Height() == n {
			return seed.Header(), nil
		}
	}
	stored, err := s.ReadCommitQC(n)
	if err != nil {
		return nil, fmt.Errorf("ReadCommitQC(%d): %w", n, err)
	}
	qc, ok := stored.Get()
	if !ok {
		return nil, fmt.Errorf("header %d: %w", n, types.ErrNotFound)
	}
	return qc.Header(), nil
}

func (s *Store) Status() utils.Option[SuffixRange] {
	for status := range s.status.Lock() {
		return status.suffix
	}
	panic("unreachable")
}

// restore initializes the cursors and floors from retained records.
func (s *Store) restore(recovered floors, suffix Suffix) error {
	suffix, err := validateSuffix(suffix)
	if err != nil {
		return err
	}
	for status := range s.status.Lock() {
		status.suffix = suffix.Status
		status.seed = suffix.Seed
		for _, block := range suffix.Blocks {
			status.blocks[block.QC().Height()] = block
		}
		if current, ok := suffix.Status.Get(); ok {
			status.nextDurable = current.NextBlock
		}
		s.first.Store(uint64(recovered.records))
		s.firstBlock.Store(uint64(recovered.blocks))
		Global.pruneWatermarkAt().Set(utils.Clamp[int64](recovered.records))
	}
	return nil
}

// validateSuffix checks that recovery streams are contiguous and have their prerequisites.
func validateSuffix(suffix Suffix) (Suffix, error) {
	if len(suffix.AppQCs) > 1 {
		return Suffix{}, fmt.Errorf("too large suffix")
	}
	seed, hasSeed := suffix.Seed.Get()
	if !hasSeed && len(suffix.Blocks) == 0 {
		if len(suffix.AppQCs) > 0 || len(suffix.AppProposals) > 0 {
			return Suffix{}, types.ErrMissingQC
		}
		suffix.Status = utils.None[SuffixRange]()
		return suffix, nil
	}
	var status SuffixRange
	if hasSeed {
		first := seed.Height()
		status = SuffixRange{First: first, NextBlock: first + 1, NextAppProposal: first, NextAppQC: first}
	} else {
		first := suffix.Blocks[0].QC().Height()
		status = SuffixRange{First: first, NextBlock: first, NextAppProposal: first, NextAppQC: first}
	}
	for _, block := range suffix.Blocks {
		if block.QC().Height() != status.NextBlock {
			return Suffix{}, types.ErrUnexpectedHeight
		}
		status.NextBlock++
	}
	for _, proposal := range suffix.AppProposals {
		if proposal.Height() >= status.NextBlock {
			return Suffix{}, types.ErrMissingQC
		}
		if proposal.Height() != status.NextAppProposal {
			return Suffix{}, types.ErrUnexpectedHeight
		}
		status.NextAppProposal++
	}
	for _, qc := range suffix.AppQCs {
		height := qc.Proposal().Height()
		if height >= status.NextAppProposal {
			return Suffix{}, types.ErrMissingAppProposal
		}
		if height != status.NextAppQC {
			return Suffix{}, types.ErrUnexpectedHeight
		}
		status.First = height
		status.NextAppQC++
	}
	suffix.Status = utils.Some(status)
	return suffix, nil
}
