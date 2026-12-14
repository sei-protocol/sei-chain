package giga

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

type StreamLaneProposalsReq struct {
	LaneID      types.LaneID
	FirstHeight types.LaneHeight
}

type StreamAppQCsResp struct {
	AppQC    *types.AppQC
	CommitQC *types.CommitQC
}

type GetBlockReq struct {
	Pos types.LaneBlockPos
}

type StreamFullCommitQCsReq struct {
	NextBlock types.RoadHeight
}

type StreamAppQCsReq struct {
	NextBlock types.RoadHeight
}

// ValidatorAddrMsg is one message on a validator address stream. Announcement is absent only in the
// hello that opens the stream.
type ValidatorAddrMsg struct {
	Epoch        types.EpochIndex
	Announcement utils.Option[*types.Signed[types.ValidatorAddrAnnouncement]]
}

// ValidatorAddrMsgConv is a protobuf converter for ValidatorAddrMsg.
var ValidatorAddrMsgConv = protoutils.Conv[ValidatorAddrMsg, *pb.ValidatorAddrMsg]{
	Encode: func(m ValidatorAddrMsg) *pb.ValidatorAddrMsg {
		return &pb.ValidatorAddrMsg{
			Epoch:        new(uint64(m.Epoch)),
			Announcement: types.SignedValidatorAddrAnnouncementConv.EncodeOpt(m.Announcement),
		}
	},
	Decode: func(m *pb.ValidatorAddrMsg) (ValidatorAddrMsg, error) {
		if m.Epoch == nil {
			return ValidatorAddrMsg{}, fmt.Errorf("epoch: missing")
		}
		ann, err := types.SignedValidatorAddrAnnouncementConv.DecodeOpt(m.Announcement)
		if err != nil {
			return ValidatorAddrMsg{}, fmt.Errorf("announcement: %w", err)
		}
		return ValidatorAddrMsg{Epoch: types.EpochIndex(*m.Epoch), Announcement: ann}, nil
	},
}

var LaneVoteConv = protoutils.Conv[*types.Signed[*types.LaneVote], *pb.LaneVote]{
	Encode: func(m *types.Signed[*types.LaneVote]) *pb.LaneVote {
		return &pb.LaneVote{
			LaneVoteV4: types.SignedLaneVoteConv.Encode(m),
		}
	},
	Decode: func(m *pb.LaneVote) (*types.Signed[*types.LaneVote], error) {
		laneVote, err := types.SignedLaneVoteConv.DecodeReq(m.LaneVoteV4)
		if err != nil {
			return nil, fmt.Errorf("lane_vote_v4: %w", err)
		}
		return laneVote, nil
	},
}

var LaneProposalConv = protoutils.Conv[*types.Signed[*types.LaneProposal], *pb.LaneProposal]{
	Encode: func(m *types.Signed[*types.LaneProposal]) *pb.LaneProposal {
		return &pb.LaneProposal{
			LaneProposalV3: types.SignedLaneProposalConv.Encode(m),
		}
	},
	Decode: func(m *pb.LaneProposal) (*types.Signed[*types.LaneProposal], error) {
		laneProposal, err := types.SignedLaneProposalConv.DecodeReq(m.LaneProposalV3)
		if err != nil {
			return nil, fmt.Errorf("lane_proposal_v3: %w", err)
		}
		return laneProposal, nil
	},
}

var AppVoteConv = protoutils.Conv[*types.Signed[*types.AppVote], *pb.AppVote]{
	Encode: func(m *types.Signed[*types.AppVote]) *pb.AppVote {
		return &pb.AppVote{
			AppVoteV2: types.SignedAppVoteConv.Encode(m),
		}
	},
	Decode: func(m *pb.AppVote) (*types.Signed[*types.AppVote], error) {
		appVote, err := types.SignedAppVoteConv.DecodeReq(m.AppVoteV2)
		if err != nil {
			return nil, fmt.Errorf("app_vote_v2: %w", err)
		}
		return appVote, nil
	},
}

var StreamLaneProposalsReqConv = protoutils.Conv[*StreamLaneProposalsReq, *pb.StreamLaneProposalsReq]{
	Encode: func(m *StreamLaneProposalsReq) *pb.StreamLaneProposalsReq {
		return &pb.StreamLaneProposalsReq{
			LaneId:      types.LaneIDConv.Encode(m.LaneID),
			FirstHeight: uint64(m.FirstHeight),
		}
	},
	Decode: func(m *pb.StreamLaneProposalsReq) (*StreamLaneProposalsReq, error) {
		lane, err := types.LaneIDConv.DecodeReq(m.LaneId)
		if err != nil {
			return nil, fmt.Errorf("lane_id: %w", err)
		}
		return &StreamLaneProposalsReq{
			LaneID:      lane,
			FirstHeight: types.LaneHeight(m.FirstHeight),
		}, nil
	},
}

var GetBlockReqConv = protoutils.Conv[*GetBlockReq, *pb.GetBlockReq]{
	Encode: func(m *GetBlockReq) *pb.GetBlockReq {
		return &pb.GetBlockReq{Pos: types.LaneBlockPosConv.Encode(m.Pos)}
	},
	Decode: func(m *pb.GetBlockReq) (*GetBlockReq, error) {
		pos, err := types.LaneBlockPosConv.DecodeReq(m.Pos)
		if err != nil {
			return nil, fmt.Errorf("pos: %w", err)
		}
		return &GetBlockReq{Pos: pos}, nil
	},
}

var GetBlockRespConv = protoutils.Conv[utils.Option[*types.LaneBlock], *pb.GetBlockResp]{
	Encode: func(m utils.Option[*types.LaneBlock]) *pb.GetBlockResp {
		return &pb.GetBlockResp{BlockV2: types.LaneBlockConv.EncodeOpt(m)}
	},
	Decode: func(m *pb.GetBlockResp) (utils.Option[*types.LaneBlock], error) {
		block, err := types.LaneBlockConv.DecodeOpt(m.BlockV2)
		if err != nil {
			return utils.None[*types.LaneBlock](), fmt.Errorf("block_v2: %w", err)
		}
		return block, nil
	},
}

var StreamFullCommitQCsReqConv = protoutils.Conv[*StreamFullCommitQCsReq, *pb.StreamFullCommitQCsReq]{
	Encode: func(m *StreamFullCommitQCsReq) *pb.StreamFullCommitQCsReq {
		return &pb.StreamFullCommitQCsReq{NextBlock: uint64(m.NextBlock)}
	},
	Decode: func(m *pb.StreamFullCommitQCsReq) (*StreamFullCommitQCsReq, error) {
		return &StreamFullCommitQCsReq{NextBlock: types.RoadHeight(m.NextBlock)}, nil
	},
}

var StreamAppQCsReqConv = protoutils.Conv[*StreamAppQCsReq, *pb.StreamAppQCsReq]{
	Encode: func(m *StreamAppQCsReq) *pb.StreamAppQCsReq {
		return &pb.StreamAppQCsReq{NextBlock: uint64(m.NextBlock)}
	},
	Decode: func(m *pb.StreamAppQCsReq) (*StreamAppQCsReq, error) {
		return &StreamAppQCsReq{NextBlock: types.RoadHeight(m.NextBlock)}, nil
	},
}
