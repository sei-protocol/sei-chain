package statesyncproof

import (
	"github.com/sei-protocol/sei-chain/giga/apphash"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// EncodeForTesting returns a state sync proof file of road height, signed by a random committee
// that rng generates.
// Intended for use in tests only.
func EncodeForTesting(rng utils.Rng, height types.RoadHeight) ([]byte, error) {
	committee, keys := types.GenCommittee(rng, 4)
	epoch := types.NewEpoch(types.GenEpochIndex(rng), height, committee, types.TestEpochParams(10))
	return EncodeWithKeysForTesting(rng, epoch, keys, genAppHashData(rng, height))
}

// EncodeWithKeysForTesting returns a state sync proof file of the first road of ep whose AppQC
// signs the app hash of record, the app hash record of that road. keys are the keys of the
// committee of ep, so the proof verifies against ep.
// Intended for use in tests only.
func EncodeWithKeysForTesting(rng utils.Rng, ep *types.Epoch, keys []types.SecretKey, record *apphash.AppHashData) ([]byte, error) {
	qc, blocks := data.TestCommitQC(rng, ep, keys, utils.None[*types.CommitQC]())
	appHash := record.AppHash()
	proposal := types.NewAppProposal(ep.Committee().ChainID(), qc.QC().View(), appHash[:])
	return Encode(types.NewRoadBlock(qc, blocks), data.TestAppQC(keys, proposal), record)
}

// genAppHashData returns an app hash record of road height on the test chain with random hashes.
func genAppHashData(rng utils.Rng, height types.RoadHeight) *apphash.AppHashData {
	return genAppHashDataOnChain(rng, types.TestChainID, height)
}

// genAppHashDataOnChain returns a random app hash record of road height on chainID.
func genAppHashDataOnChain(rng utils.Rng, chainID abevm.ChainID, height types.RoadHeight) *apphash.AppHashData {
	hash := func() [32]byte { return [32]byte(utils.GenBytes(rng, 32)) }
	return apphash.NewAppHashData(uint64(chainID), uint64(height), hash(), hash(), hash(), hash(), hash())
}
