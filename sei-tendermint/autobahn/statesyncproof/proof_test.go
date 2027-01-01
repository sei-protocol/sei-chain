package statesyncproof

import (
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	commitQC, appQC, record := testProof(t, utils.TestRng())

	encoded, err := Encode(commitQC, appQC, record)
	require.NoError(t, err)

	decoded, err := Decode(encoded, commitQC.Height())
	require.NoError(t, err)
	require.Equal(t, commitQC.Height(), decoded.Height())
	require.Equal(t, commitQC.Header().Hash(), decoded.CommitQC().Header().Hash())
	require.Equal(t, appQC.Proposal().Height(), decoded.AppQC().Proposal().Height())
	require.Equal(t, []byte(appQC.Proposal().AppHash()), []byte(decoded.AppQC().Proposal().AppHash()))
	require.Equal(t, record, decoded.AppHashData())
}

func TestEncodeForTestingDecodesAtItsHeight(t *testing.T) {
	encoded, err := EncodeForTesting(utils.TestRng(), 7)
	require.NoError(t, err)

	decoded, err := Decode(encoded, 7)
	require.NoError(t, err)
	require.Equal(t, types.RoadHeight(7), decoded.Height())
	require.Equal(t, uint64(7), decoded.AppHashData().BlockHeight())
}

func TestVerifyAcceptsAProofOfTheEpochCommittee(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := types.GenCommittee(rng, 4)
	epoch := types.GenEpochWithCommittee(rng, committee)
	encoded, _, err := EncodeWithKeysForTesting(rng, epoch, keys)
	require.NoError(t, err)
	proof, err := Decode(encoded, epoch.RoadRange().First)
	require.NoError(t, err)

	require.NoError(t, proof.Verify(epoch))
}

func TestVerifyAcceptsAProofAboveTheFirstRoad(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := types.GenCommittee(rng, 4)
	epoch := types.GenEpochWithCommittee(rng, committee)
	parent, _ := data.TestCommitQC(rng, epoch, keys, utils.None[*types.CommitQC]())
	qc, _ := data.TestCommitQC(rng, epoch, keys, utils.Some(parent.QC()))
	record := genAppHashData(rng, qc.Height(), [32]byte(qc.Header().Hash()))
	encoded, err := Encode(qc.QC(), testAppQC(keys, qc.QC().View(), record), record)
	require.NoError(t, err)
	proof, err := Decode(encoded, qc.Height())
	require.NoError(t, err)

	require.NoError(t, proof.Verify(epoch))
}

func TestVerifyRejectsAProofOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := types.GenCommittee(rng, 4)
	epoch := types.GenEpochWithCommittee(rng, committee)
	encoded, _, err := EncodeWithKeysForTesting(rng, epoch, keys)
	require.NoError(t, err)
	proof, err := Decode(encoded, epoch.RoadRange().First)
	require.NoError(t, err)

	require.ErrorIs(t, proof.Verify(types.TestEpochOnChain(epoch, types.OtherTestChainID)), types.ErrWrongChainID{Got: types.TestChainID, Want: types.OtherTestChainID})
}

func TestVerifyRejectsAProofOfAnotherCommittee(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := types.GenCommittee(rng, 4)
	epoch := types.GenEpochWithCommittee(rng, committee)
	encoded, _, err := EncodeWithKeysForTesting(rng, epoch, keys)
	require.NoError(t, err)
	proof, err := Decode(encoded, epoch.RoadRange().First)
	require.NoError(t, err)
	other, _ := types.GenCommittee(rng, 4)

	require.Error(t, proof.Verify(types.NewEpoch(epoch.EpochIndex(), epoch.RoadRange().First, other, epoch.Params())))
}

func TestVerifyRejectsAnAppQCBelowQuorum(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := types.GenCommittee(rng, 4)
	epoch := types.GenEpochWithCommittee(rng, committee)
	qc, _ := data.TestCommitQC(rng, epoch, keys, utils.None[*types.CommitQC]())
	record := genAppHashData(rng, qc.Height(), [32]byte(qc.Header().Hash()))
	encoded, err := Encode(qc.QC(), testAppQC(keys[:1], qc.QC().View(), record), record)
	require.NoError(t, err)
	proof, err := Decode(encoded, epoch.RoadRange().First)
	require.NoError(t, err)

	require.Error(t, proof.Verify(epoch))
}

func TestVerifyRejectsAnAppQCOfAnotherView(t *testing.T) {
	for name, otherView := range mismatchedViews() {
		t.Run(name, func(t *testing.T) {
			rng := utils.TestRng()
			committee, keys := types.GenCommittee(rng, 4)
			epoch := types.GenEpochWithCommittee(rng, committee)
			qc, _ := data.TestCommitQC(rng, epoch, keys, utils.None[*types.CommitQC]())
			appQC := data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, otherView(qc.QC().View()), []byte{1, 2, 3}))
			// Decode rejects this file, so the proof is built directly.
			proof := &Proof{commitQC: qc.QC(), appQC: appQC}

			require.ErrorContains(t, proof.Verify(epoch), "AppQC does not match CommitQC")
		})
	}
}

func TestDecodeRejectsMalformedFiles(t *testing.T) {
	cases := map[string][]byte{
		"empty":            {},
		"truncated header": []byte("SEI"),
		"bad magic":        append([]byte("NOTSSP"), formatVersion),
		"unknown version":  append([]byte(fileMagic), 9),
		"truncated proto":  append(append([]byte(fileMagic), formatVersion), 0x0a),
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Decode(input, 0)
			require.Error(t, err)
		})
	}
}

func TestDecodeAcceptsUnknownFields(t *testing.T) {
	commitQC, appQC, record := testProof(t, utils.TestRng())
	encoded, err := Encode(commitQC, appQC, record)
	require.NoError(t, err)
	encoded = protowire.AppendTag(encoded, 99, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, []byte("future field"))

	decoded, err := Decode(encoded, commitQC.Height())
	require.NoError(t, err)
	require.Equal(t, commitQC.Header().Hash(), decoded.CommitQC().Header().Hash())
}

func TestDecodeRejectsLegacyCommitQCField(t *testing.T) {
	commitQC, appQC, record := testProof(t, utils.TestRng())
	recordBytes, err := record.Serialize()
	require.NoError(t, err)
	encoded := frame(&pb.StateSyncProof{
		AppQc:       types.AppQCConv.Encode(appQC),
		AppHashData: recordBytes,
	})
	// Field 1 was the legacy FullCommitQC field; without commit_qc_v2, Decode rejects the file.
	encoded = protowire.AppendTag(encoded, 1, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, protoutils.Marshal(types.CommitQCConv.Encode(commitQC)))

	_, err = Decode(encoded, commitQC.Height())
	require.Error(t, err)
}

func TestDecodeRejectsAppQCOfAnotherView(t *testing.T) {
	for name, otherView := range mismatchedViews() {
		t.Run(name, func(t *testing.T) {
			rng := utils.TestRng()
			commitQC, _, _ := testProof(t, rng)
			view := otherView(commitQC.View())
			record := genAppHashData(rng, view.Height, [32]byte(commitQC.Header().Hash()))

			_, err := Decode(testFile(t, commitQC, testAppQC(testKeys(t, rng), view, record), record), commitQC.Height())
			require.Error(t, err)
		})
	}
}

func TestDecodeRejectsUnexpectedHeight(t *testing.T) {
	commitQC, appQC, record := testProof(t, utils.TestRng())
	encoded, err := Encode(commitQC, appQC, record)
	require.NoError(t, err)

	_, err = Decode(encoded, commitQC.Height()+1)
	require.Error(t, err)
}

func TestDecodeRejectsMissingAppHashData(t *testing.T) {
	commitQC, appQC, _ := testProof(t, utils.TestRng())
	encoded := frame(&pb.StateSyncProof{
		CommitQcV2: types.CommitQCConv.Encode(commitQC),
		AppQc:      types.AppQCConv.Encode(appQC),
	})

	_, err := Decode(encoded, commitQC.Height())
	require.Error(t, err)
}

func TestDecodeRejectsMalformedAppHashData(t *testing.T) {
	commitQC, appQC, record := testProof(t, utils.TestRng())
	recordBytes, err := record.Serialize()
	require.NoError(t, err)
	cases := map[string][]byte{
		"truncated":       recordBytes[:len(recordBytes)-1],
		"trailing byte":   append(append([]byte{}, recordBytes...), 0),
		"unknown version": append([]byte{9}, recordBytes[1:]...),
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			encoded := frame(&pb.StateSyncProof{
				CommitQcV2:  types.CommitQCConv.Encode(commitQC),
				AppQc:       types.AppQCConv.Encode(appQC),
				AppHashData: input,
			})
			_, err := Decode(encoded, commitQC.Height())
			require.Error(t, err)
		})
	}
}

func TestDecodeRejectsAppHashDataTheAppQCDoesNotSign(t *testing.T) {
	rng := utils.TestRng()
	commitQC, _, _ := testProof(t, rng)
	for name, c := range mismatchedAppHashData(t, rng, commitQC) {
		t.Run(name, func(t *testing.T) {
			_, err := Decode(testFile(t, commitQC, c.appQC, c.record), commitQC.Height())
			require.Error(t, err)
		})
	}
}

func TestEncodeRejectsAppQCOfAnotherView(t *testing.T) {
	for name, otherView := range mismatchedViews() {
		t.Run(name, func(t *testing.T) {
			rng := utils.TestRng()
			commitQC, _, _ := testProof(t, rng)
			view := otherView(commitQC.View())
			record := genAppHashData(rng, view.Height, [32]byte(commitQC.Header().Hash()))

			_, err := Encode(commitQC, testAppQC(testKeys(t, rng), view, record), record)
			require.Error(t, err)
		})
	}
}

func TestEncodeRejectsAppHashDataTheAppQCDoesNotSign(t *testing.T) {
	rng := utils.TestRng()
	commitQC, _, _ := testProof(t, rng)
	for name, c := range mismatchedAppHashData(t, rng, commitQC) {
		t.Run(name, func(t *testing.T) {
			_, err := Encode(commitQC, c.appQC, c.record)
			require.Error(t, err)
		})
	}
}

func TestEncodeRejectsZeroAppHashData(t *testing.T) {
	rng := utils.TestRng()
	commitQC, _, _ := testProof(t, rng)
	view := commitQC.View()
	record := apphash.NewZeroAppHashData(rng.Uint64(), uint64(view.Height)+1)

	_, err := Encode(commitQC, testAppQC(testKeys(t, rng), view, record), record)
	require.Error(t, err)
}

// mismatchedViews returns, by case name, functions that change a CommitQC view so an AppQC built
// on it does not belong to that CommitQC.
func mismatchedViews() map[string]func(types.View) types.View {
	return map[string]func(types.View) types.View{
		"another road": func(v types.View) types.View {
			v.Height++
			return v
		},
		"another epoch": func(v types.View) types.View {
			v.EpochIndex++
			return v
		},
	}
}

// signedAppHashData is an AppQC and an app hash record to encode with a CommitQC.
type signedAppHashData struct {
	appQC  *types.AppQC
	record *apphash.AppHashData
}

// mismatchedAppHashData returns, by case name, an AppQC of the road of commitQC and an app hash
// record that is not the record of the chain, road and block hash of commitQC whose app hash the
// AppQC signs.
func mismatchedAppHashData(t *testing.T, rng utils.Rng, commitQC *types.CommitQC) map[string]signedAppHashData {
	t.Helper()
	view := commitQC.View()
	blockHash := [32]byte(commitQC.Header().Hash())
	otherBlockHash := blockHash
	otherBlockHash[0] ^= 1
	keys := testKeys(t, rng)
	anotherRoad := genAppHashData(rng, view.Height+1, blockHash)
	anotherChain := genAppHashDataOnChain(rng, types.OtherTestChainID, view.Height, blockHash)
	anotherBlockHash := genAppHashData(rng, view.Height, otherBlockHash)
	return map[string]signedAppHashData{
		"record of another road":       {testAppQC(keys, view, anotherRoad), anotherRoad},
		"record of another chain":      {testAppQC(keys, view, anotherChain), anotherChain},
		"record of another block hash": {testAppQC(keys, view, anotherBlockHash), anotherBlockHash},
		"app hash not signed":          {testAppQC(keys, view, genAppHashData(rng, view.Height, blockHash)), genAppHashData(rng, view.Height, blockHash)},
	}
}

func TestFileNameRoundTrip(t *testing.T) {
	const index types.RoadHeight = 12345
	name := FileName(index)
	require.Equal(t, "00000000000000012345.bin", name)

	parsed, err := ParseFileName(name)
	require.NoError(t, err)
	require.Equal(t, index, parsed)
}

func TestParseFileNameRejectsNonCanonicalNames(t *testing.T) {
	cases := []string{
		"12345.bin",
		"00000000000000012345.tmp",
		"0000000000000001234a.bin",
		filepath.Join("state_sync_proofs", "00000000000000012345.bin"),
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseFileName(name)
			require.Error(t, err)
		})
	}
}

func testProof(t *testing.T, rng utils.Rng) (*types.CommitQC, *types.AppQC, *apphash.AppHashData) {
	t.Helper()
	committee, keys := types.GenCommittee(rng, 4)
	epoch := types.GenEpochWithCommittee(rng, committee)
	qc, _ := data.TestCommitQC(rng, epoch, keys, utils.None[*types.CommitQC]())
	commitQC := qc.QC()
	record := genAppHashData(rng, commitQC.Height(), [32]byte(commitQC.Header().Hash()))
	return commitQC, testAppQC(keys, commitQC.View(), record), record
}

// testAppQC returns an AppQC of view on the test chain, signed by keys, over the app hash of record.
func testAppQC(keys []types.SecretKey, view types.View, record *apphash.AppHashData) *types.AppQC {
	appHash := record.AppHash()
	return data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, view, appHash[:]))
}

// testFile returns a state sync proof file of commitQC, appQC and record without the checks of Encode.
func testFile(t *testing.T, commitQC *types.CommitQC, appQC *types.AppQC, record *apphash.AppHashData) []byte {
	t.Helper()
	recordBytes, err := record.Serialize()
	require.NoError(t, err)
	return frame(&pb.StateSyncProof{
		CommitQcV2:  types.CommitQCConv.Encode(commitQC),
		AppQc:       types.AppQCConv.Encode(appQC),
		AppHashData: recordBytes,
	})
}

func testKeys(t *testing.T, rng utils.Rng) []types.SecretKey {
	t.Helper()
	_, keys := types.GenCommittee(rng, 4)
	return keys
}
