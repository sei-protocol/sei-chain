package gigasim

import (
	"context"
	"fmt"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	crand "github.com/sei-protocol/sei-chain/sei-db/common/rand"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	autobahn "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// blockStoreWriter persists each SuperBlock and its synthetic QC atomically.
type blockStoreWriter struct {
	store  *blockstore.Store
	config *GigasimConfig
	rng    tmutils.Rng

	// The single lane every simulated block belongs to. A real chain spreads blocks over one lane per
	// validator; the block store holds them the same way either way.
	lane autobahn.LaneID

	// The header hash of the last block written, which the next block names as its parent. Chaining
	// them keeps every block's hash distinct, which the store requires of the alias it indexes by.
	parentHash autobahn.LaneBlockHeaderHash

	pending []*autobahn.LaneBlock

	// Breaks the block store write into the records it writes. Owned by the generator, which closes it
	// once the flush behind them is done, so the phases subdivide its whole write_block phase.
	phases *metrics.PhaseTimer

	metrics *GigasimMetrics
}

// newBlockStoreWriter prepares to append to the block ledger, resuming after whatever it already holds.
func newBlockStoreWriter(
	store *blockstore.Store,
	config *GigasimConfig,
	gigasimMetrics *GigasimMetrics,
	phases *metrics.PhaseTimer,
) *blockStoreWriter {
	rng := tmutils.TestRngFromSeed(config.Seed)
	return &blockStoreWriter{
		store:   store,
		config:  config,
		rng:     rng,
		lane:    autobahn.GenLaneID(rng),
		phases:  phases,
		metrics: gigasimMetrics,
	}
}

// nextHeight returns the height the block store will accept next, reporting false for a store
// that holds nothing and so will accept any height as its first.
func (w *blockStoreWriter) nextHeight() (int64, bool) {
	status, ok := w.store.Status().Get()
	if !ok {
		return 0, false
	}
	return int64(status.NextBlock), true //nolint:gosec // block heights are bounded well below the conversion limit
}

// writeBlock persists a block with its QC after finalizing prior blocks.
func (w *blockStoreWriter) writeBlock(number int64, payload [][]byte) error {
	w.phases.SetPhase("encode_block")
	block, err := w.buildBlock(payload)
	if err != nil {
		return err
	}
	pending := append(w.pending, block)
	if len(pending) == w.config.LaneBlocksPerSuperblock {
		height := autobahn.RoadHeight((number-1)/int64(w.config.LaneBlocksPerSuperblock) + 1) //nolint:gosec // generated heights are positive
		if err := w.writeSuperBlock(height, pending); err != nil {
			return err
		}
		w.pending = pending[:0]
	} else {
		w.pending = pending
	}
	w.parentHash = block.Header().Hash()
	return nil
}

// writeSuperBlock persists a complete batch after finalizing prior roads.
func (w *blockStoreWriter) writeSuperBlock(height autobahn.RoadHeight, blocks []*autobahn.LaneBlock) error {
	if err := w.finalizeBlocksBelow(height); err != nil {
		return err
	}
	w.phases.SetPhase("write_block")
	qc := autobahn.GenFullCommitQCAt(w.rng, height, len(blocks))
	headers := make([]*autobahn.LaneBlockHeader, len(blocks))
	for i, block := range blocks {
		headers[i] = block.Header()
	}
	qc = autobahn.NewFullCommitQC(qc.QC(), headers)
	if err := w.store.WriteBlock(context.Background(), autobahn.NewRoadBlock(qc, blocks)); err != nil {
		return fmt.Errorf("failed to write SuperBlock %d: %w", height, err)
	}
	for _, block := range blocks {
		w.metrics.ReportStoreBytesWritten(storeBlockDB, payloadBytes(block.Payload().Txs()))
	}
	w.metrics.ReportQCWritten()
	return nil
}

// maxLedgerEntries is the most payload entries one ledger block holds.
const maxLedgerEntries = int(autobahn.MaxTxsPerLaneBlock)

// ledgerPayload draws the payload one block stores: TransactionsPerBlock transactions of
// BytesPerTransaction bytes each, packed into at most maxLedgerEntries entries so that a block may carry
// more transactions than a ledger block has entries. The total size is the same however they are packed.
func ledgerPayload(rand *crand.CannedRandom, config *GigasimConfig) [][]byte {
	transactions := config.TransactionsPerBlock
	entries := min(transactions, maxLedgerEntries)
	perEntry, remainder := transactions/entries, transactions%entries

	payload := make([][]byte, entries)
	for i := range payload {
		packed := perEntry
		if i < remainder {
			packed++
		}
		payload[i] = rand.Bytes(packed * config.BytesPerTransaction)
	}
	return payload
}

// payloadBytes is the size of the transactions a block carries into the ledger.
func payloadBytes(payload [][]byte) int64 {
	var total int64
	for _, tx := range payload {
		total += int64(len(tx))
	}
	return total
}

// finalizeBlocksBelow writes the AppProposal and the AppQC over it covering every block below next
// that no AppQC covers yet, which is the app-level finalization a real node's ledger carries.
//
// They are what bounds the block store's recovery scan: the scan walks back only as far as the newest
// AppQC, so a ledger holding none is read in full on every open. Both are synthetic, as the QCs are,
// since the store verifies no signatures on the write path.
//
// The frontier is read from the store rather than tracked here, so it cannot drift from the one the
// store enforces contiguity against.
func (w *blockStoreWriter) finalizeBlocksBelow(next autobahn.RoadHeight) error {
	status, ok := w.store.Status().Get()
	if !ok || next <= status.NextAppQC {
		// Nothing is finalizable before the first QC, and a frontier already at next covers everything.
		return nil
	}
	for height := status.NextAppQC; height < next; height++ {
		if err := w.finalizeBlock(height); err != nil {
			return err
		}
	}
	return nil
}

// finalizeBlock writes any missing AppProposal and the AppQC for a road.
func (w *blockStoreWriter) finalizeBlock(height autobahn.RoadHeight) error {
	w.phases.SetPhase("write_app_qc")
	var appProposal *autobahn.AppProposal
	if height < w.store.Status().OrPanic("finalizing a stored block").NextAppProposal {
		stored, err := w.store.ReadAppProposal(height)
		if err != nil {
			return fmt.Errorf("failed to read AppProposal %d: %w", height, err)
		}
		appProposal = stored.OrPanic("stored AppProposal missing")
	} else {
		appProposal = autobahn.GenAppProposalAt(w.rng, height)
		if err := w.store.WriteAppProposal(appProposal); err != nil {
			return fmt.Errorf("failed to write AppProposal %d: %w", height, err)
		}
	}
	if err := w.store.WriteAppQC(context.Background(), autobahn.GenAppQCFor(w.rng, appProposal)); err != nil {
		return fmt.Errorf("failed to write AppQC %d: %w", height, err)
	}
	return nil
}

// buildBlock wraps a payload as the block the store persists, chained onto the previous one. Every block,
// setup's included, carries TransactionsPerBlock transactions, however its payload packs them.
func (w *blockStoreWriter) buildBlock(payload [][]byte) (*autobahn.LaneBlock, error) {
	gas := uint64(w.config.gasUsedBy(w.config.TransactionsPerBlock)) //nolint:gosec // validation keeps the gas positive
	built, err := autobahn.PayloadBuilder{
		CreatedAt:         time.Now(),
		TotalGasWanted:    gas,
		TotalGasEstimated: gas,
		Txs:               payload,
	}.Build()
	if err != nil {
		return nil, fmt.Errorf("failed to build the block payload: %w", err)
	}
	height := autobahn.LaneHeight(len(w.pending)) //nolint:gosec // pending length is nonnegative
	if status, ok := w.store.Status().Get(); ok {
		height += autobahn.LaneHeight(status.NextBlock-1) * autobahn.LaneHeight(w.config.LaneBlocksPerSuperblock) //nolint:gosec // config validation keeps the lane block count positive
	}
	return autobahn.NewLaneBlock(abevm.ChainID(gigasimChainID), w.lane, height, w.parentHash, built), nil
}

// Flush pushes the block ledger's buffered writes to disk.
func (w *blockStoreWriter) Flush() error {
	if err := w.store.Flush(); err != nil {
		return fmt.Errorf("failed to flush the block store: %w", err)
	}
	return nil
}
