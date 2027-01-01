package types

import (
	"bytes"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/hashable"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestRoadBlockVerify(t *testing.T) {
	for _, variant := range []string{"valid", "none", "missing", "extra", "reordered", "wrong", "payload", "QC signatures", "QC headers", "epoch", "road"} {
		t.Run(variant, func(t *testing.T) {
			rng := utils.TestRng()
			committee, keys := GenCommittee(rng, 3)
			ep := GenEpochWithCommittee(rng, committee)
			proposal, blocks := ProposalAtBlocks(ep, View{Height: ep.RoadRange().First}, 3)
			signingKeys := keys
			if variant == "QC signatures" {
				_, signingKeys = GenCommittee(rng, 3)
			}
			var votes []*Signed[*CommitVote]
			prepareQC := BuildPrepareQC(keys, proposal)
			for _, key := range signingKeys {
				votes = append(votes, key.Sign(NewCommitVote(prepareQC)))
			}
			headers := make([]*LaneBlockHeader, len(blocks))
			for i, block := range blocks {
				headers[i] = block.Header()
			}
			commitQC := NewCommitQC(votes)
			switch variant {
			case "none":
				blocks = nil
			case "missing":
				blocks = slices.Delete(blocks, 1, 2)
			case "extra":
				blocks = append(blocks, blocks[0])
			case "reordered":
				blocks[0], blocks[1] = blocks[1], blocks[0]
			case "wrong":
				blocks[0] = GenLaneBlock(rng)
			case "payload":
				wire := LaneBlockConv.Encode(blocks[0])
				wire.Payload = PayloadConv.Encode(GenPayload(rng))
				var err error
				blocks[0], err = LaneBlockConv.Decode(wire)
				require.NoError(t, err)
			case "QC headers":
				slices.Reverse(headers)
				slices.Reverse(blocks)
			case "epoch":
				ep = NewEpoch(ep.EpochIndex()+1, ep.RoadRange().First, committee, ep.Params())
			case "road":
				ep = NewEpoch(ep.EpochIndex(), ep.RoadRange().First+1, committee, ep.Params())
			}
			qc := NewFullCommitQC(commitQC, headers)
			err := NewRoadBlock(qc, blocks).Verify(ep, utils.None[*CommitQC]())
			switch variant {
			case "valid":
				require.NoError(t, err)
			case "none", "missing", "extra", "reordered", "wrong", "payload":
				require.ErrorIs(t, err, ErrQCBlocksMismatch)
			default:
				require.Error(t, err)
			}
		})
	}
}

func TestRoadBlockHeaderHashIndependentOfView(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := GenCommittee(rng, 3)
	ep := GenEpochWithCommittee(rng, committee)
	proposal, blocks := ProposalAtBlocks(ep, View{Height: ep.RoadRange().First}, 2)
	wire := ProposalConv.Encode(proposal)
	wire.ViewNumber = new(uint64(proposal.View().Number.Next()))
	reproposal, err := ProposalConv.Decode(wire)
	require.NoError(t, err)
	require.Equal(t, proposal.Header().Hash(), reproposal.Header().Hash())
	require.NotEqual(t, NewHashed(proposal).Hash(), NewHashed(reproposal).Hash())

	key := GenSecretKey(rng)
	qc := NewCommitQC([]*Signed[*CommitVote]{key.Sign(NewCommitVote(BuildPrepareQC([]SecretKey{key}, proposal)))})
	reproposalQC := NewCommitQC([]*Signed[*CommitVote]{key.Sign(NewCommitVote(BuildPrepareQC([]SecretKey{key}, reproposal)))})
	require.Equal(t, proposal.Header().Hash(), qc.Header().Hash())
	require.Equal(t, qc.Header().Hash(), reproposalQC.Header().Hash())
	headers := make([]*LaneBlockHeader, len(blocks))
	for i, block := range blocks {
		headers[i] = block.Header()
	}
	roadBlock := NewRoadBlock(NewFullCommitQC(qc, headers), blocks)
	require.Equal(t, proposal.Header(), roadBlock.Header())
	require.Equal(t, qc, roadBlock.QC().QC())
}

func TestRoadBlockHeaderHashCanonicalLaneRanges(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 3)
	ep := GenEpochWithCommittee(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposal, err := NewProposal(leaderKey(committee, keys, vs.View()), vs, vs.NextTimestamp(), nil)
	require.NoError(t, err)
	header := proposal.Header()
	wire := RoadBlockHeaderConv.Encode(header)
	require.Len(t, wire.LaneRanges, 3)
	slices.Reverse(wire.LaneRanges)
	reordered, err := RoadBlockHeaderConv.Decode(wire)
	require.NoError(t, err)
	require.Equal(t, header.Hash(), reordered.Hash())

	wire.Timestamp = TimeConv.Encode(header.Timestamp().Add(time.Microsecond))
	changedTime, err := RoadBlockHeaderConv.Decode(wire)
	require.NoError(t, err)
	require.NotEqual(t, header.Hash(), changedTime.Hash())

	wire = RoadBlockHeaderConv.Encode(header)
	wire.LaneRanges[0].LastHash = slices.Clone(wire.LaneRanges[0].LastHash)
	wire.LaneRanges[0].LastHash[0] ^= 1
	changedRange, err := RoadBlockHeaderConv.Decode(wire)
	require.NoError(t, err)
	require.NotEqual(t, header.Hash(), changedRange.Hash())
}

func TestRoadBlockHeaderHashBytes(t *testing.T) {
	rng := utils.TestRng()
	hash := GenProposal(rng).Header().Hash()
	parsed, err := ParseRoadBlockHeaderHash(hash.Bytes())
	require.NoError(t, err)
	require.Equal(t, hash, parsed)
	require.Equal(t, hex.EncodeToString(hash.Bytes()), hash.String())
	for _, size := range []int{0, 31, 33} {
		_, err := ParseRoadBlockHeaderHash(make([]byte, size))
		require.Error(t, err)
	}
}

func TestRoadBlockHeaderIdentity(t *testing.T) {
	rng := utils.TestRng()
	key := GenSecretKey(rng)
	hashes := map[RoadBlockHeaderHash]struct{}{}
	for _, view := range []View{
		{},
		{EpochIndex: 7, Height: 29, Number: 13},
		{EpochIndex: 7, Height: 30, Number: 13},
		{EpochIndex: 8, Height: 29, Number: 13},
	} {
		proposal, err := ProposalConv.Decode(&pb.Proposal{
			ViewNumber: new(uint64(view.Number)),
			Header: &pb.RoadBlockHeader{
				EpochIndex: new(uint64(view.EpochIndex)),
				ChainId:    new(uint64(TestChainID)),
				Height:     new(uint64(view.Height)),
				Timestamp:  TimeConv.Encode(time.Time{}),
			},
		})
		require.NoError(t, err)
		header := proposal.Header()
		require.Equal(t, view.EpochIndex, header.EpochIndex())
		require.Equal(t, view.Height, header.Height())
		require.Equal(t, view, proposal.View())
		require.Equal(t, view, NewPrepareVote(proposal).View())
		require.Equal(t, view, NewCommitVote(BuildPrepareQC([]SecretKey{key}, proposal)).View())
		_, seen := hashes[header.Hash()]
		require.False(t, seen)
		hashes[header.Hash()] = struct{}{}
	}
}

func TestRoadBlockTransactionsInHeaderOrder(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 2)
	ep := GenEpochWithCommittee(rng, committee)
	var blocks []*LaneBlock
	var headers []*LaneBlockHeader
	laneQCs := map[LaneID]*LaneQC{}
	for laneIndex := range committee.Lanes().Len() {
		lane := committee.Lanes().At(laneIndex)
		var parent LaneBlockHeaderHash
		for offset := range 2 - laneIndex {
			i := len(blocks)
			payload, err := (PayloadBuilder{CreatedAt: time.Time{}, TotalGasWanted: uint64(i + 1), Txs: [][]byte{{byte(i), 0}, {byte(i), 1}}}).Build()
			require.NoError(t, err)
			block := NewLaneBlock(TestChainID, lane, LaneHeight(offset), parent, payload)
			blocks = append(blocks, block)
			headers = append(headers, block.Header())
			parent = block.Header().Hash()
		}
		votes := make([]*Signed[*LaneVote], len(keys))
		for i, key := range keys {
			votes[i] = key.Sign(NewLaneVote(ep.EpochIndex(), headers[len(headers)-1]))
		}
		laneQCs[lane] = NewLaneQC(votes)
	}
	qc := BuildCommitQC(ep, keys, utils.None[*CommitQC](), laneQCs)
	fullQC := NewFullCommitQC(qc, headers)
	require.NoError(t, fullQC.Verify(ep, utils.None[*CommitQC]()))
	block := NewRoadBlock(fullQC, blocks)
	require.Equal(t, qc.Height(), block.Header().Height())
	require.Equal(t, qc.Header().Timestamp(), block.Header().Timestamp())
	require.Equal(t, blocks, block.LaneBlocks())
	require.Equal(t, [][]byte{{0, 0}, {0, 1}, {1, 0}, {1, 1}, {2, 0}, {2, 1}}, block.Txs())
}

func TestRoadBlockNamesItsParent(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 3)
	ep := GenEpochWithCommittee(rng, committee)
	for _, parent := range []utils.Option[RoadBlockHeaderHash]{utils.None[RoadBlockHeaderHash](), utils.Some(GenRoadBlockHeaderHash(rng))} {
		proposal, blocks := proposalAtBlocks(ep, View{Height: ep.RoadRange().First}, 1, utils.None[*CommitQC](), parent)
		prepareQC := BuildPrepareQC(keys, proposal)
		var votes []*Signed[*CommitVote]
		for _, key := range keys {
			votes = append(votes, key.Sign(NewCommitVote(prepareQC)))
		}
		qc := NewFullCommitQC(NewCommitQC(votes), []*LaneBlockHeader{blocks[0].Header()})
		require.Equal(t, parent, NewRoadBlock(qc, blocks).Header().ParentHash())
	}
}

func TestLaneRangeVerifyRejectsHashOnEmptyRange(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := GenCommittee(rng, 4)
	lane := committee.Lanes().At(0)

	require.Error(t, (&LaneRange{lane: lane, first: 0, next: 0, lastHash: GenLaneBlockHeaderHash(rng)}).Verify(committee))
	require.NoError(t, (&LaneRange{lane: lane, first: 0, next: 0}).Verify(committee))
	// Empty ranges have a zero hash at every height.
	require.Error(t, (&LaneRange{
		lane: lane, first: 1, next: 1, lastHash: GenLaneBlockHeaderHash(rng),
	}).Verify(committee))
}

func TestRoadBlockHeaderParentHashRoundTrips(t *testing.T) {
	rng := utils.TestRng()
	for _, parentHash := range []utils.Option[RoadBlockHeaderHash]{
		utils.None[RoadBlockHeaderHash](),
		utils.Some(GenRoadBlockHeaderHash(rng)),
	} {
		h := newRoadBlockHeader(TestChainID, GenEpochIndex(rng), RoadHeight(rng.Uint64()), parentHash, utils.GenTimestamp(rng), rng.GenSlice(GenLaneRange))
		got, err := RoadBlockHeaderConv.Decode(RoadBlockHeaderConv.Encode(h))
		require.NoError(t, err)
		require.Equal(t, parentHash, got.ParentHash())
		require.Equal(t, h.Hash(), got.Hash())
	}
}

func TestRoadBlockVerifyChecksParentUnlessSkipped(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 3)
	ep := GenEpochWithCommittee(rng, committee)
	parent := BuildCommitQC(ep, keys, utils.None[*CommitQC](), nil)
	proposal, blocks := proposalAtBlocks(ep, View{Height: parent.Height() + 1}, 3, utils.Some(parent), utils.Some(parent.Header().Hash()))
	headers := make([]*LaneBlockHeader, len(blocks))
	for i, block := range blocks {
		headers[i] = block.Header()
	}
	signedBy := func(signers []SecretKey) *RoadBlock {
		var votes []*Signed[*CommitVote]
		for _, key := range signers {
			votes = append(votes, key.Sign(NewCommitVote(BuildPrepareQC(signers, proposal))))
		}
		return NewRoadBlock(NewFullCommitQC(NewCommitQC(votes), headers), blocks)
	}
	block := signedBy(keys)

	require.NoError(t, block.Verify(ep, utils.Some(parent)))
	require.ErrorIs(t, block.Verify(ep, utils.None[*CommitQC]()), ErrParentMismatch)
	require.NoError(t, block.VerifyWithoutParent(ep))

	_, otherKeys := GenCommittee(rng, 3)
	require.Error(t, signedBy(otherKeys).VerifyWithoutParent(ep))
}

func TestRoadBlockHeaderVerifyWithParent(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 3)
	ep := GenEpochWithCommittee(rng, committee)
	first := BuildCommitQC(ep, keys, utils.None[*CommitQC](), nil)
	second := BuildCommitQC(ep, keys, utils.Some(first), nil)
	lane := committee.Lanes().At(0)
	// secondWith returns the header of second with height, parentHash, and rs as the ranges of lane.
	// With no rs, the header omits lane.
	secondWith := func(height RoadHeight, parentHash utils.Option[RoadBlockHeaderHash], rs ...*LaneRange) *RoadBlockHeader {
		laneRanges := slices.Clone(rs)
		for l := range committee.Lanes().All() {
			if l != lane {
				laneRanges = append(laneRanges, second.Header().LaneRange(l))
			}
		}
		return newRoadBlockHeader(TestChainID, ep.EpochIndex(), height, parentHash, second.Header().Timestamp(), laneRanges)
	}
	h := second.Header()
	parentHash := utils.Some(first.Header().Hash())
	for name, tc := range map[string]struct {
		header   *RoadBlockHeader
		parent   utils.Option[*CommitQC]
		mismatch bool
	}{
		"first road block":                          {first.Header(), utils.None[*CommitQC](), false},
		"next road block":                           {h, utils.Some(first), false},
		"wrong parent hash":                         {secondWith(h.Height(), utils.Some(GenRoadBlockHeaderHash(rng)), h.LaneRange(lane)), utils.Some(first), true},
		"missing parent hash":                       {secondWith(h.Height(), utils.None[RoadBlockHeaderHash](), h.LaneRange(lane)), utils.Some(first), true},
		"parent hash on first road block":           {newRoadBlockHeader(TestChainID, ep.EpochIndex(), first.Height(), parentHash, first.Header().Timestamp(), nil), utils.None[*CommitQC](), true},
		"height after a gap":                        {secondWith(h.Height()+1, parentHash, h.LaneRange(lane)), utils.Some(first), true},
		"lane range after a gap":                    {secondWith(h.Height(), parentHash, NewLaneRange(lane, h.LaneRange(lane).First()+1, utils.None[*LaneBlockHeader]())), utils.Some(first), true},
		"lane range overlaps the parent":            {secondWith(h.Height(), parentHash, NewLaneRange(lane, h.LaneRange(lane).First()-1, utils.None[*LaneBlockHeader]())), utils.Some(first), true},
		"lane omitted after the parent advanced it": {secondWith(h.Height(), parentHash), utils.Some(first), true},
		"first road block above the first height":   {newRoadBlockHeader(TestChainID, ep.EpochIndex(), first.Height()+1, utils.None[RoadBlockHeaderHash](), first.Header().Timestamp(), nil), utils.None[*CommitQC](), true},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.header.VerifyWithParent(ep, tc.parent)
			if tc.mismatch {
				require.ErrorIs(t, err, ErrParentMismatch)
			} else {
				require.NoError(t, err)
			}
		})
	}
	t.Run("header fails its own check", func(t *testing.T) {
		other := NewEpoch(ep.EpochIndex()+1, ep.RoadRange().First, committee, ep.Params())
		err := h.VerifyWithParent(other, utils.Some(first))
		require.Error(t, err)
		require.False(t, errors.Is(err, ErrParentMismatch))
	})
}

// The test vector of blockHash in giga/apphash/apphash_spec.md.
func TestRoadBlockHeaderSpecVector(t *testing.T) {
	laneRange := func(validator byte, joined, first, next uint64, lastHash byte) *pb.LaneRange {
		return &pb.LaneRange{
			LaneId: &pb.LaneID{
				Validator: &pb.PublicKey{Ed25519: bytes.Repeat([]byte{validator}, 32)},
				Joined:    new(joined),
			},
			First:    new(first),
			Next:     new(next),
			LastHash: bytes.Repeat([]byte{lastHash}, 32),
		}
	}
	h, err := RoadBlockHeaderConv.Decode(&pb.RoadBlockHeader{
		Timestamp: TimeConv.Encode(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)),
		// In reverse order, because the encoding sorts the lane ranges by lane.
		LaneRanges: []*pb.LaneRange{laneRange(0x44, 0, 300, 300, 0x00), laneRange(0x11, 7, 5, 7, 0x33)},
		EpochIndex: new(uint64(7)),
		Height:     new(uint64(300)),
		ParentHash: bytes.Repeat([]byte{0x22}, 32),
		ChainId:    new(uint64(1329)),
	})
	require.NoError(t, err)
	want := "0a08088081c8ac061000" +
		"124e10051807" +
		"2220" + strings.Repeat("33", 32) +
		"2a260a220a20" + strings.Repeat("11", 32) + "1007" +
		"125010ac0218ac02" +
		"2220" + strings.Repeat("00", 32) +
		"2a260a220a20" + strings.Repeat("44", 32) + "1000" +
		"1807" +
		"28ac02" +
		"3220" + strings.Repeat("22", 32) +
		"38b10a"
	require.Equal(t, want, hex.EncodeToString(hashable.MarshalCanonical(RoadBlockHeaderConv.Encode(h))))
	require.Equal(t, "cd802b1e376b6acd7891b2727ddaa64c8141662318508cdfaa49a8291032e8bd", h.Hash().String())
}

// A header with no parent omits field 6 from its canonical encoding.
func TestRoadBlockHeaderWithoutParentOmitsTheField(t *testing.T) {
	rng := utils.TestRng()
	fields := func(parentHash utils.Option[RoadBlockHeaderHash]) map[protowire.Number]bool {
		h := newRoadBlockHeader(TestChainID, GenEpochIndex(rng), RoadHeight(rng.Uint64()), parentHash, utils.GenTimestamp(rng), nil)
		b := hashable.MarshalCanonical(RoadBlockHeaderConv.Encode(h))
		got := map[protowire.Number]bool{}
		for len(b) > 0 {
			num, typ, n := protowire.ConsumeTag(b)
			require.GreaterOrEqual(t, n, 0)
			b = b[n:]
			n = protowire.ConsumeFieldValue(num, typ, b)
			require.GreaterOrEqual(t, n, 0)
			b = b[n:]
			got[num] = true
		}
		return got
	}
	require.False(t, fields(utils.None[RoadBlockHeaderHash]())[6])
	require.True(t, fields(utils.Some(GenRoadBlockHeaderHash(rng)))[6])
}

// A present parent hash of length 0 or 31 passes the unmarshal and fails the header decoder.
func TestRoadBlockHeaderDecodeRejectsAParentHashOfTheWrongLength(t *testing.T) {
	rng := utils.TestRng()
	h := newRoadBlockHeader(TestChainID, GenEpochIndex(rng), 2, utils.Some(GenRoadBlockHeaderHash(rng)), utils.GenTimestamp(rng), nil)
	for _, n := range []int{0, 31} {
		m := RoadBlockHeaderConv.Encode(h)
		m.ParentHash = utils.GenBytes(rng, n)
		decoded, err := protoutils.Unmarshal[*pb.RoadBlockHeader](protoutils.Marshal(m))
		require.NoError(t, err)
		_, err = RoadBlockHeaderConv.Decode(decoded)
		require.Error(t, err)
	}
}

// A 33 byte value fails the wireguard size check of the unmarshal, before the header decoder runs.
func TestRoadBlockHeaderUnmarshalRejectsAParentHashLongerThanTheHash(t *testing.T) {
	rng := utils.TestRng()
	h := newRoadBlockHeader(TestChainID, GenEpochIndex(rng), 2, utils.Some(GenRoadBlockHeaderHash(rng)), utils.GenTimestamp(rng), nil)
	m := RoadBlockHeaderConv.Encode(h)
	m.ParentHash = utils.GenBytes(rng, 33)
	_, err := protoutils.Unmarshal[*pb.RoadBlockHeader](protoutils.Marshal(m))
	require.Error(t, err)
}
