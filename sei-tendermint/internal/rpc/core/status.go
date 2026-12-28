package core

import (
	"bytes"
	"context"
	"fmt"
	"time"

	sm "github.com/sei-protocol/sei-chain/sei-tendermint/internal/state"
	tmbytes "github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// Status returns Tendermint status including node info, pubkey, latest block
// hash, app hash, block height, current max peer block height, and time.
// More: https://docs.tendermint.com/master/rpc/#/Info/status
//
// TODO(autobahn): several SyncInfo fields remain unpopulated under Autobahn
// because the CometBFT BlockStore / ConsensusReactor are not fed. Not
// blocking integration-test CI today (no reader), but external tooling will
// want them:
//
//   - LatestBlockHash / LatestBlockTime: need Autobahn block-header lookup
//     for the latest global block.
//   - EarliestBlockHash / EarliestAppHash / EarliestBlockHeight /
//     EarliestBlockTime: need Autobahn's pruning-boundary metadata
//     (FirstCommitQC or equivalent).
//   - CatchingUp: currently hardcoded `true` under Autobahn because
//     ConsensusReactor is nil. Needs a sync-state signal from Autobahn.
//   - MaxPeerBlockHeight / TotalSyncedTime / RemainingTime: require an
//     Autobahn equivalent of BlockSyncReactor.
//
// Separately, every RPC handler that uses env.getHeight(env.BlockStore.Height(), …)
// still rejects queries under Autobahn because BlockStore.Height()==0. This
// breaks /block, /block_results, /commit, and the evmrpc endpoints that walk
// through them (eth_getBlockByNumber, eth_gasPrice, etc.). A separate PR
// needs to either route block-data reads through an Autobahn-aware path or
// have Autobahn expose enough block metadata to satisfy the CometBFT Block
// RPC surface.
func (env *Environment) Status(ctx context.Context) (*coretypes.ResultStatus, error) {
	var (
		earliestBlockHeight   int64
		earliestBlockHash     tmbytes.HexBytes
		earliestAppHash       tmbytes.HexBytes
		earliestBlockTimeNano int64
	)

	if earliestBlockMeta := env.BlockStore.LoadBaseMeta(); earliestBlockMeta != nil {
		earliestBlockHeight = earliestBlockMeta.Header.Height
		earliestAppHash = earliestBlockMeta.Header.AppHash
		earliestBlockHash = earliestBlockMeta.BlockID.Hash
		earliestBlockTimeNano = earliestBlockMeta.Header.Time.UnixNano()
	}

	var (
		latestBlockHash     tmbytes.HexBytes
		latestAppHash       tmbytes.HexBytes
		latestBlockTimeNano int64

		latestHeight = env.BlockStore.Height()
	)

	if latestHeight != 0 {
		if latestBlockMeta := env.BlockStore.LoadBlockMeta(latestHeight); latestBlockMeta != nil {
			latestBlockHash = latestBlockMeta.BlockID.Hash
			latestAppHash = latestBlockMeta.Header.AppHash
			latestBlockTimeNano = latestBlockMeta.Header.Time.UnixNano()
		}
	}

	// Under Autobahn the CometBFT block store isn't populated, so the height
	// above is stuck at 0. Pull the live height and app hash from the app —
	// ABCIInfo reports both the last height the app committed in FinalizeBlock
	// and the matching app hash. Block hash and block time stay empty; see
	// the TODO on Status for what's left.
	//
	// LastCommittedBlockHeight reports the last block consensus has finalized.
	// Under CometBFT commit == app-apply in one step, so latestHeight IS the
	// committed height. Under Autobahn they can briefly differ; pull the
	// consensus-committed number from the GigaRouter's cached CommitQC watch
	// (lock-free per-call atomic load).
	lastCommittedBlockHeight := latestHeight
	if giga, ok := env.gigaRouter().Get(); ok {
		if abciInfo, err := env.ABCIInfo(ctx); err == nil {
			latestHeight = abciInfo.Response.LastBlockHeight
			latestAppHash = abciInfo.Response.LastBlockAppHash
		}
		lastCommittedBlockHeight = giga.LastCommittedBlockNumber()
		// Invariant: under Autobahn, consensus finalizes before the app
		// executes, so the committed height leads (or equals) the executed
		// height. Committed=0 is a legitimate startup window before the first
		// CommitQC is loaded; skip the log there.
		if lastCommittedBlockHeight > 0 && lastCommittedBlockHeight < latestHeight {
			logger.Error("autobahn /status invariant violated: LastCommittedBlockHeight < LatestBlockHeight",
				"committed", lastCommittedBlockHeight,
				"executed", latestHeight)
		}
	}

	// Return the very last voting power, not the voting power of this validator
	// during the last block.
	validatorInfo := coretypes.ValidatorInfo{PubKey: env.PubKey}
	if val, ok := env.validatorAtHeight(env.latestUncommittedHeight()).Get(); ok {
		validatorInfo.PubKey = utils.Some(val.PubKey)
		validatorInfo.VotingPower = val.VotingPower
	}
	var applicationInfo coretypes.ApplicationInfo
	if abciInfo, err := env.ABCIInfo(ctx); err == nil {
		applicationInfo.Version = fmt.Sprint(abciInfo.Response.AppVersion)
	}

	freezeHeight, frozen := env.freezeState()

	result := &coretypes.ResultStatus{
		NodeInfo:        env.NodeInfo,
		ApplicationInfo: applicationInfo,
		SyncInfo: coretypes.SyncInfo{
			LatestBlockHash:          latestBlockHash,
			LatestAppHash:            latestAppHash,
			LatestBlockHeight:        latestHeight,
			LatestBlockTime:          time.Unix(0, latestBlockTimeNano),
			LastCommittedBlockHeight: lastCommittedBlockHeight,
			EarliestBlockHash:        earliestBlockHash,
			EarliestAppHash:          earliestAppHash,
			EarliestBlockHeight:      earliestBlockHeight,
			EarliestBlockTime:        time.Unix(0, earliestBlockTimeNano),
			FreezeHeight:             freezeHeight,
			Frozen:                   frozen,
			// this should start as true, if consensus
			// hasn't started yet, and then flip to false
			// (or true,) depending on what's actually
			// happening.
			CatchingUp: true,
		},
		ValidatorInfo: validatorInfo,
	}

	if reactor, ok := env.ConsensusReactor.Get(); ok {
		result.SyncInfo.CatchingUp = reactor.WaitSync()
	}

	if reactor, ok := env.BlockSyncReactor.Get(); ok {
		result.SyncInfo.MaxPeerBlockHeight = reactor.GetMaxPeerBlockHeight()
		result.SyncInfo.TotalSyncedTime = reactor.GetTotalSyncedTime()
		result.SyncInfo.RemainingTime = reactor.GetRemainingSyncTime()
	}

	if reactor, ok := env.StateSyncReactor.Get(); ok {
		result.SyncInfo.TotalSnapshots = reactor.TotalSnapshots()
		result.SyncInfo.ChunkProcessAvgTime = reactor.ChunkProcessAvgTime()
		result.SyncInfo.SnapshotHeight = reactor.SnapshotHeight()
		result.SyncInfo.SnapshotChunksCount = reactor.SnapshotChunksCount()
		result.SyncInfo.SnapshotChunksTotal = reactor.SnapshotChunksTotal()
		result.SyncInfo.BackFilledBlocks = reactor.BackFilledBlocks()
		result.SyncInfo.BackFillBlocksTotal = reactor.BackFillBlocksTotal()
	}

	return result, nil
}

// freezeState returns the configured freeze height and whether this node has stopped
// at it. It returns (0, false) when freeze mode is off.
func (env *Environment) freezeState() (int64, bool) {
	if env.FreezeHeight == 0 {
		return 0, false
	}
	freezeHeight := int64(env.FreezeHeight) //nolint:gosec // freeze-height is validated to fit in int64 at startup.
	// Read the executed state, not the block store: consensus saves a block before executing it.
	state, err := env.StateStore.Load()
	if err != nil || state.IsEmpty() {
		return freezeHeight, false
	}
	return freezeHeight, nextHeightToExecute(state) >= freezeHeight
}

// nextHeightToExecute returns the height of the next block after state, which is the
// genesis initial height when no block has been executed.
func nextHeightToExecute(state sm.State) int64 {
	// Must match consensus nextHeightForState and blocksync startHeightForState, which gate freezing.
	height := state.LastBlockHeight + 1
	if height == 1 {
		height = state.InitialHeight
	}
	return height
}

// validatorAtHeight returns the validator at height h that signs with one of
// the node's validator keys.
func (env *Environment) validatorAtHeight(h int64) utils.Option[*types.Validator] {
	none := utils.None[*types.Validator]()
	if len(env.ValidatorKeys) == 0 {
		return none
	}
	valsWithH, err := env.StateStore.LoadValidators(h)
	if err != nil {
		return none
	}

	// Skip the in-memory consensus-state lookup under Autobahn: the CometBFT
	// consensus State is never advanced, so GetValidators would nil-deref
	// on an unpopulated validator set. The state-store lookup below is kept
	// in sync under both engines.
	var current []*types.Validator
	if consensusState, ok := env.ConsensusState.Get(); ok && !env.gigaRouter().IsPresent() {
		if lastBlockHeight, vals := consensusState.GetValidators(); lastBlockHeight == h {
			current = vals
		}
	}

	for _, k := range env.ValidatorKeys {
		addr := k.Address()
		for _, val := range current {
			if bytes.Equal(val.Address, addr) {
				return utils.Some(val)
			}
		}
		if _, val, ok := valsWithH.GetByAddress(addr); ok {
			return utils.Some(val)
		}
	}
	return none
}
