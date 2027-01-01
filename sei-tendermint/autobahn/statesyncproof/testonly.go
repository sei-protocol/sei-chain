package statesyncproof

import (
	"github.com/sei-protocol/sei-chain/giga/apphash"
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
	encoded, _, err := EncodeWithKeysForTesting(rng, epoch, keys)
	return encoded, err
}

// EncodeWithKeysForTesting returns a state sync proof file of the first road of ep and its app
// hash record. keys are the keys of the committee of ep, so the proof verifies against ep.
// Intended for use in tests only.
func EncodeWithKeysForTesting(rng utils.Rng, ep *types.Epoch, keys []types.SecretKey) ([]byte, *apphash.AppHashData, error) {
	qc, _ := data.TestCommitQC(rng, ep, keys, utils.None[*types.CommitQC]())
	record := genAppHashDataOnChain(rng, ep.Committee().ChainID(), qc.Height(), [32]byte(qc.Header().Hash()))
	appHash := record.AppHash()
	proposal := types.NewAppProposal(ep.Committee().ChainID(), qc.QC().View(), appHash[:])
	encoded, err := Encode(qc.QC(), data.TestAppQC(keys, proposal), record)
	return encoded, record, err
}

// genAppHashData returns an app hash record of road height with blockHash on the test chain and
// random remaining hashes.
func genAppHashData(rng utils.Rng, height types.RoadHeight, blockHash [32]byte) *apphash.AppHashData {
	return genAppHashDataOnChain(rng, types.TestChainID, height, blockHash)
}

// genAppHashDataOnChain returns an app hash record of road height with blockHash on chainID.
func genAppHashDataOnChain(rng utils.Rng, chainID types.ChainID, height types.RoadHeight, blockHash [32]byte) *apphash.AppHashData {
	hash := func() [32]byte { return [32]byte(utils.GenBytes(rng, 32)) }
	return apphash.NewAppHashData(uint64(chainID), uint64(height), blockHash, hash(), hash(), hash(), hash())
}
