package giga

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	apb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

func TestValidatorAddrMsgConv_RoundTripsHelloAndAnnouncement(t *testing.T) {
	rng := utils.TestRng()
	node := addrNodeKey(rng)
	ann := types.ValidatorAddrAnnouncement{
		Version: 7,
		ChainID: types.TestChainID,
		ValidatorAddr: types.ValidatorAddr{
			NodeKey:  node.Public(),
			HostPort: tcp.HostPort{Hostname: "10.0.0.1", Port: 26656},
		},
	}
	for range 10 {
		epoch := types.EpochIndex(rng.Uint64())
		require.NoError(t, ValidatorAddrMsgConv.Test(ValidatorAddrMsg{Epoch: epoch}))
		require.NoError(t, ValidatorAddrMsgConv.Test(ValidatorAddrMsg{
			Epoch:        epoch,
			Announcement: utils.Some(types.GenSecretKey(rng).Sign(ann)),
		}))
	}
}

func TestValidatorAddrMsgConv_RejectsMissingEpoch(t *testing.T) {
	_, err := ValidatorAddrMsgConv.Decode(&pb.ValidatorAddrMsg{})
	require.Error(t, err)
}

func TestValidatorAddrMsgConv_RejectsUndecodableAnnouncement(t *testing.T) {
	_, err := ValidatorAddrMsgConv.Decode(&pb.ValidatorAddrMsg{
		Epoch:        new(uint64(0)),
		Announcement: &apb.SignedValidatorAddrAnnouncement{},
	})
	require.Error(t, err)
}

func TestConv(t *testing.T) {
	rng := utils.TestRng()
	for range 10 {
		require.NoError(t, firstErr(
			LaneVoteConv.Test(types.GenSigned(rng, types.GenLaneVote(rng))),
			LaneProposalConv.Test(types.GenSigned(rng, types.GenLaneProposal(rng))),
			AppVoteConv.Test(types.GenSigned(rng, types.GenAppVote(rng))),
			StreamLaneProposalsReqConv.Test(&StreamLaneProposalsReq{LaneID: types.GenLaneID(rng), FirstHeight: types.GenLaneHeight(rng)}),
			GetBlockReqConv.Test(&GetBlockReq{Pos: types.LaneBlockPos{Height: types.GenRoadHeight(rng), Offset: rng.Uint64()}}),
			GetBlockRespConv.Test(utils.None[*types.LaneBlock]()),
			GetBlockRespConv.Test(utils.Some(types.GenLaneBlock(rng))),
			StreamFullCommitQCsReqConv.Test(&StreamFullCommitQCsReq{NextBlock: types.GenRoadHeight(rng)}),
			StreamAppQCsReqConv.Test(&StreamAppQCsReq{NextBlock: types.GenRoadHeight(rng)}),
		))
	}
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// roadBlockDiff compares road headers and ordered lane blocks.
func roadBlockDiff(want, got *types.RoadBlock) error {
	// Nodes can certify the same header with different quorum signatures.
	return firstErr(
		utils.TestDiff(want.Header(), got.Header()),
		utils.TestDiff(want.LaneBlocks(), got.LaneBlocks()),
	)
}
