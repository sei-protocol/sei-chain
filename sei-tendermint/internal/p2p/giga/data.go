package giga

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	apb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/rpc"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

func (s *Service) clientStreamFullCommitQCs(ctx context.Context, client rpc.Client[API], peer types.PublicKey) error {
	stream, err := StreamFullCommitQCs.Call(ctx, client)
	if err != nil {
		recordFetch(ctx, resFullCommitQC, "open_stream")
		return fmt.Errorf("client.StreamFullCommitQCs(): %w", err)
	}
	defer stream.Close()
	next := s.data.NextQC()
	if err := stream.Send(ctx, StreamFullCommitQCsReqConv.Encode(&StreamFullCommitQCsReq{
		NextBlock: next,
	})); err != nil {
		recordFetch(ctx, resFullCommitQC, "send")
		return fmt.Errorf("stream.Send(): %w", err)
	}
	for ctx.Err() == nil {
		rawQC, err := stream.Recv(ctx)
		if err != nil {
			recordFetch(ctx, resFullCommitQC, "receive")
			return fmt.Errorf("stream.Recv(): %w", err)
		}
		qc, err := types.FullCommitQCConv.Decode(rawQC)
		if err != nil {
			recordFetch(ctx, resFullCommitQC, "decode")
			return fmt.Errorf("types.CommitQCConv.Decode(): %w", err)
		}
		if qc.Height() < next {
			recordFetch(ctx, resFullCommitQC, "out_of_order")
			return fmt.Errorf("qc.Height() = %v, want >= %v: %w", qc.Height(), next, types.ErrUnexpectedHeight)
		}
		if qc.Height() > next {
			s.reportSkippedFullCommitQCs(ctx, peer, qc.Height())
		}
		next = qc.Height() + 1
		if err := s.data.PushPartialBlock(ctx, qc, nil); err != nil {
			recordFetch(ctx, resFullCommitQC, "process")
			return fmt.Errorf("s.PushCommitQC(): %w", err)
		}
		recordFetch(ctx, resFullCommitQC, "ok")
	}
	return ctx.Err()
}

// reportSkippedFullCommitQCs counts and logs a FullCommitQC stream of peer that skips to the
// FullCommitQC of road sent. A skip of FullCommitQCs that this node already holds is not reported.
func (s *Service) reportSkippedFullCommitQCs(ctx context.Context, peer types.PublicKey, sent types.RoadHeight) {
	need := s.data.NextQC()
	if need >= sent {
		return
	}
	// A peer skips the FullCommitQCs that it pruned. PushPartialBlock then waits for another peer
	// to send them, with no error, so this report is the only sign of a node that no peer can serve.
	recordFetch(ctx, resFullCommitQC, "skipped")
	// The QC is not verified yet, so the line states what the peer sent and gives no instruction.
	logger.Warn("A peer skipped FullCommitQCs that this node needs, as a peer that no longer keeps them does; the node waits for another peer to send them",
		"peer", peer, "need", need, "peer_sent", sent)
}

func (x *Service) clientStreamAppQCs(ctx context.Context, c rpc.Client[API]) error {
	stream, err := StreamAppQCs.Call(ctx, c)
	if err != nil {
		recordFetch(ctx, resAppQC, "open_stream")
		return fmt.Errorf("client.StreamAppQCs(): %w", err)
	}
	defer stream.Close()
	next := x.data.NextAppQC()
	if err := stream.Send(ctx, StreamAppQCsReqConv.Encode(&StreamAppQCsReq{
		NextBlock: next,
	})); err != nil {
		recordFetch(ctx, resAppQC, "send")
		return err
	}
	for {
		resp, err := stream.Recv(ctx)
		if err != nil {
			recordFetch(ctx, resAppQC, "receive")
			return fmt.Errorf("stream.Recv(): %w", err)
		}
		appQC, err := types.AppQCConv.Decode(resp)
		if err != nil {
			recordFetch(ctx, resAppQC, "decode")
			return fmt.Errorf("StreamAppQCsRespConv.Decode(): %w", err)
		}
		Global.votesReceivedAt(qcApp).Add(1)
		// A correct peer sends the requested height or a higher one first, and then only higher heights.
		h := appQC.Proposal().Height()
		if h < next {
			recordFetch(ctx, resAppQC, "out_of_order")
			return fmt.Errorf("appQC.Proposal().Height() = %v, want >= %v: %w", h, next, types.ErrUnexpectedHeight)
		}
		next = h + 1
		if err := x.data.PushAppQC(ctx, appQC); err != nil {
			recordFetch(ctx, resAppQC, "process")
			return fmt.Errorf("s.PushFirstCommitQC(): %w", err)
		}
		recordFetch(ctx, resAppQC, "ok")
	}
}

// BlockFetchTimeout after which the block fetch RPC is considered failed and needs to be retried.
const BlockFetchTimeout = 2 * time.Second

// BlockFetchRetryInitial is the initial backoff before fetchBlock resends a
// GetBlock after an unsuccessful attempt, such as an empty response from a
// peer that does not have the block yet.
const BlockFetchRetryInitial = 50 * time.Millisecond

// BlockFetchRetryInterval caps the exponential backoff in fetchBlock so a
// peer that is catching up is not hammered in a tight loop.
const BlockFetchRetryInterval = 1 * time.Second

type req struct {
	n    types.LaneBlockPos
	done chan struct{}
}

func (s *Service) clientGetBlock(ctx context.Context, client rpc.Client[API]) error {
	return scope.Run(ctx, func(ctx context.Context, scope scope.Scope) error {
		for ctx.Err() == nil {
			stream, err := GetBlock.Call(ctx, client)
			if err != nil {
				recordFetch(ctx, resBlock, "open_stream")
				return fmt.Errorf("GetBlock.Call(): %w", err)
			}
			req, err := utils.Recv(ctx, s.getBlockReqs)
			if err != nil {
				stream.Close()
				return err
			}
			scope.Spawn(func() error {
				defer stream.Close()
				defer close(req.done)
				operation := "send"
				resp, err := utils.WithTimeout1(ctx, BlockFetchTimeout, func(ctx context.Context) (*pb.GetBlockResp, error) {
					if err := stream.Send(ctx, GetBlockReqConv.Encode(&GetBlockReq{Pos: req.n})); err != nil {
						return nil, fmt.Errorf("stream.Send(): %w", err)
					}
					operation = "receive"
					return stream.Recv(ctx)
				})
				if err != nil {
					recordFetch(ctx, resBlock, operation)
					return err
				}
				block, err := GetBlockRespConv.Decode(resp)
				if err != nil {
					recordFetch(ctx, resBlock, "decode")
					return fmt.Errorf("GetBlockRespConv.Decode(): %w", err)
				}
				b, ok := block.Get()
				if !ok {
					// Peer doesn't have block n yet (e.g. they're a fullnode
					// catching up too). runBlockFetcher's outer loop will
					// retry after BlockFetchRetryInterval.
					recordFetch(ctx, resBlock, "unavailable")
					return nil
				}
				if err := s.data.PushBlock(ctx, req.n, b); err != nil {
					recordFetch(ctx, resBlock, "process")
					return fmt.Errorf("s.PushBlock(): %w", err)
				}
				recordFetch(ctx, resBlock, "ok")
				return nil
			})
		}
		return ctx.Err()
	})
}

func (x *Service) runBlockFetcher(ctx context.Context) error {
	inFlight := utils.NewWatch(new(uint64))
	return scope.Run(ctx, func(ctx context.Context, scope scope.Scope) error {
		for n := x.data.NextFullBlock(); ; n = max(x.data.NextFullBlock(), n+1) {
			// Wait for the QC.
			qc, err := x.data.QC(ctx, n)
			if errors.Is(err, types.ErrPruned) {
				continue
			}
			if err != nil {
				return err
			}
			epoch, ok := x.data.Anchor().Load().EpochAt(n).Get()
			if !ok {
				// Roads below the retained epochs have already been fetched and certified.
				continue
			}
			limit := epoch.TotalLaneBufferCap()
			for offset := range qc.Headers() {
				pos := types.LaneBlockPos{Height: n, Offset: uint64(offset)}
				if !x.data.NeedBlock(pos) {
					continue
				}
				// Keep one count across roads and epochs, including any backlog above the cache cap.
				for count, ctrl := range inFlight.Lock() {
					if err := ctrl.WaitUntil(ctx, func() bool { return *count < limit }); err != nil {
						return err
					}
					*count += 1
				}
				scope.Spawn(func() error {
					defer func() {
						for count, ctrl := range inFlight.Lock() {
							*count -= 1
							ctrl.Updated()
						}
					}()
					return x.fetchBlock(ctx, pos)
				})
			}
		}
	})
}

// fetchBlock fetches pos until it is no longer needed or ctx is canceled.
func (x *Service) fetchBlock(ctx context.Context, pos types.LaneBlockPos) error {
	backoff := BlockFetchRetryInitial
	for first := true; ; first = false {
		// NeedBlock skips received gap-fills without consulting BlockStore.
		// Re-fetching them while a lower hole is empty wastes the
		// shared per-peer GetBlock queue and can
		// starve the contiguous prefix.
		if !x.data.NeedBlock(pos) {
			return nil
		}
		// Back off exponentially between repeated requests for the same block:
		// recovers quickly when one peer did not have the block yet, while
		// capping at BlockFetchRetryInterval if the block stays unavailable.
		if !first {
			if err := utils.Sleep(ctx, backoff); err != nil {
				return err
			}
			backoff = min(backoff*2, BlockFetchRetryInterval)
		}
		req := req{n: pos, done: make(chan struct{})}
		if err := utils.Send(ctx, x.getBlockReqs, req); err != nil {
			return err
		}
		if _, _, err := utils.RecvOrClosed(ctx, req.done); err != nil {
			return err
		}
	}
}

func (s *Service) serverStreamFullCommitQCs(ctx context.Context, server rpc.Server[API]) error {
	return StreamFullCommitQCs.Serve(ctx, server, func(ctx context.Context, stream rpc.Stream[*apb.FullCommitQC, *pb.StreamFullCommitQCsReq]) error {
		reqRaw, err := stream.Recv(ctx)
		if err != nil {
			return fmt.Errorf("stream.Recv(): %w", err)
		}
		req, err := StreamFullCommitQCsReqConv.Decode(reqRaw)
		if err != nil {
			return fmt.Errorf("StreamFullCommitQCsReqConv.Decode(): %w", err)
		}
		for next := req.NextBlock; ; {
			qc, err := s.data.QC(ctx, next)
			if err != nil {
				if errors.Is(err, types.ErrPruned) {
					next = s.data.First()
					continue
				}
				return fmt.Errorf("s.data.QC(): %w", err)
			}
			// Don't send the same QC twice.
			next = qc.QC().Height() + 1
			if err := stream.Send(ctx, types.FullCommitQCConv.Encode(qc)); err != nil {
				return fmt.Errorf("stream.Send(): %w", err)
			}
		}
	})
}

func (s *Service) serverStreamAppQCs(ctx context.Context, server rpc.Server[API]) error {
	return StreamAppQCs.Serve(ctx, server, func(ctx context.Context, stream rpc.Stream[*apb.AppQC, *pb.StreamAppQCsReq]) error {
		reqRaw, err := stream.Recv(ctx)
		if err != nil {
			return err
		}
		req, err := StreamAppQCsReqConv.Decode(reqRaw)
		if err != nil {
			return fmt.Errorf("StreamFullCommitQCsReqConv.Decode(): %w", err)
		}
		for next := req.NextBlock; ; {
			appQC, err := s.data.AppQC(ctx, next)
			if err != nil {
				if errors.Is(err, types.ErrPruned) {
					next = s.data.First()
					continue
				}
				return fmt.Errorf("x.validatorState().Data().AppQC(): %w", err)
			}
			next = appQC.Proposal().Height() + 1
			if err := stream.Send(ctx, types.AppQCConv.Encode(appQC)); err != nil {
				return fmt.Errorf("stream.Send(): %w", err)
			}
			Global.votesSentAt(qcApp).Add(1)
		}
	})
}

func (x *Service) serverGetBlock(ctx context.Context, server rpc.Server[API]) error {
	return GetBlock.Serve(ctx, server, func(ctx context.Context, stream rpc.Stream[*pb.GetBlockResp, *pb.GetBlockReq]) error {
		reqRaw, err := stream.Recv(ctx)
		if err != nil {
			return fmt.Errorf("stream.Recv(): %w", err)
		}
		req, err := GetBlockReqConv.Decode(reqRaw)
		if err != nil {
			return fmt.Errorf("GetBlockReqConv.Decode(): %w", err)
		}
		block, err := x.data.TryBlock(req.Pos)
		if err != nil {
			// Absent (not yet / pruned) is a successful empty response so the
			// peer can retry. Any other error is a store failure — do not
			// disguise it as "not available".
			if errors.Is(err, types.ErrPruned) {
				recordServe(resBlock, "pruned")
				return stream.Send(ctx, GetBlockRespConv.Encode(utils.None[*types.LaneBlock]()))
			}
			if errors.Is(err, types.ErrNotFound) {
				recordServe(resBlock, "not_found")
				return stream.Send(ctx, GetBlockRespConv.Encode(utils.None[*types.LaneBlock]()))
			}
			recordServe(resBlock, "store_error")
			return fmt.Errorf("TryBlock(%d): %w", req.Pos, err)
		}
		return stream.Send(ctx, GetBlockRespConv.Encode(utils.Some(block)))
	})
}
