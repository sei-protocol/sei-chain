package giga

import (
	"time"

	"golang.org/x/time/rate"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	apb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	pb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/rpc"
)

const kB rpc.InBytes = 1024
const MB rpc.InBytes = 1024 * kB

type API struct{}

var Ping = rpc.Register[API](0, "ping",
	rpc.Limit{Rate: 1, Concurrent: 2},
	rpc.Msg[*pb.PingReq]{MsgSize: kB, Window: 1},
	rpc.Msg[*pb.PingResp]{MsgSize: kB, Window: 1},
)
var StreamLaneProposals = rpc.Register[API](1, "stream_lane_proposals",
	rpc.Limit{Rate: 1, Concurrent: 1},
	rpc.Msg[*pb.StreamLaneProposalsReq]{MsgSize: kB, Window: 1},
	rpc.Msg[*pb.LaneProposal]{MsgSize: 2 * MB, Window: 5},
)
var StreamLaneVotes = rpc.Register[API](2, "stream_lane_votes",
	rpc.Limit{Rate: 1, Concurrent: 1},
	rpc.Msg[*pb.StreamLaneVotesReq]{MsgSize: kB, Window: 1},
	rpc.Msg[*pb.LaneVote]{MsgSize: 10 * kB, Window: 100},
)
var StreamCommitQCs = rpc.Register[API](3, "stream_commit_qcs",
	rpc.Limit{Rate: 1, Concurrent: 1},
	rpc.Msg[*pb.StreamCommitQCsReq]{MsgSize: kB, Window: 1},
	rpc.Msg[*apb.CommitQC]{MsgSize: 25 * kB, Window: 20},
)
var StreamAppVotes = rpc.Register[API](4, "stream_app_votes",
	rpc.Limit{Rate: 1, Concurrent: 1},
	rpc.Msg[*pb.StreamAppVotesReq]{MsgSize: kB, Window: 1},
	rpc.Msg[*pb.AppVote]{MsgSize: 10 * kB, Window: 100},
)
var Consensus = rpc.Register[API](6, "consensus",
	// Each Consensus stream carries one message type, client to server, one
	// message per view.
	rpc.Limit{Rate: 10, Concurrent: 10},
	rpc.Msg[*apb.ConsensusMsg]{MsgSize: 1200 * kB, Window: 1},
	rpc.Msg[*pb.ConsensusResp]{MsgSize: kB, Window: 1},
)
var StreamFullCommitQCs = rpc.Register[API](7, "stream_full_commit_qcs",
	rpc.Limit{Rate: 1, Concurrent: 1},
	rpc.Msg[*pb.StreamFullCommitQCsReq]{MsgSize: kB, Window: 1},
	rpc.Msg[*apb.FullCommitQC]{MsgSize: 300 * kB, Window: 20},
)
var StreamAppQCs = rpc.Register[API](5, "stream_app_qcs",
	rpc.Limit{Rate: 1, Concurrent: 1},
	rpc.Msg[*pb.StreamAppQCsReq]{MsgSize: kB, Window: 1},
	rpc.Msg[*apb.AppQC]{MsgSize: 30 * kB, Window: 20},
)

// One stream carries the announcements of the members of one Anchor epoch, so a connection runs at most
// one stream per Anchor epoch at a time. The accept rate is per connection. Each stream gets a fresh
// receive burst, so this interval bounds how often a peer can refill it.
var StreamValidatorAddrs = rpc.Register[API](9, "stream_validator_addrs",
	rpc.Limit{Rate: rate.Every(10 * time.Second), Concurrent: uint64(len(data.Anchor{}.Epochs))},
	// Both directions carry announcements: each end sends its own table.
	rpc.Msg[*apb.ValidatorAddrMsg]{MsgSize: 4 * kB, Window: 64},
	rpc.Msg[*apb.ValidatorAddrMsg]{MsgSize: 4 * kB, Window: 64},
)
var GetBlock = rpc.Register[API](8, "get_block",
	// TODO: bumped from 10 to unblock the giga testnet for now. Proper capacity planning later.
	rpc.Limit{Rate: 200, Concurrent: 10},
	rpc.Msg[*pb.GetBlockReq]{MsgSize: 10 * kB, Window: 1},
	rpc.Msg[*pb.GetBlockResp]{MsgSize: 2 * MB, Window: 1},
)
