package types

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/cloudflare/circl/sign"
	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/hashable"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

const pqTestEVMChainID = 713714

// The vector is the ML-DSA-44 committee signature of the specs' 05-pq-validators.json.
func TestPQCommitteeSignatureMatchesSpec(t *testing.T) {
	var v struct {
		ChainID   uint64 `json:"chain_id"`
		MsgBytes  string `json:"msg_bytes"`
		Message   string `json:"message"`
		PublicKey string `json:"public_key"`
		Signature string `json:"signature"`
	}
	require.NoError(t, json.Unmarshal(utils.OrPanic1(os.ReadFile("testdata/pq_committee_signature.json")), &v))
	unhex := func(s string) []byte { return utils.OrPanic1(hex.DecodeString(s)) }
	msg := &pb.Msg{T: &pb.Msg_LaneVoteV3{LaneVoteV3: &pb.LaneVote{EpochIndex: new(uint64(5))}}}
	require.Equal(t, "62020805", v.MsgBytes)

	validator := GenSecretKey(utils.TestRng()).Public()
	key := new(mldsa44.PublicKey)
	require.NoError(t, key.UnmarshalBinary(unhex(v.PublicKey)))
	c := &pqCommittee{evmChainID: v.ChainID, scheme: pqsig.MLDSA44, keys: map[PublicKey]sign.PublicKey{validator: key}}
	message := c.signMessage(msg)
	require.Equal(t, v.Message, hex.EncodeToString(message[:]))
	require.NoError(t, c.verify(validator, message, unhex(v.Signature)))
}

func TestPQSignMessageOfEverySize(t *testing.T) {
	for _, size := range []int{0, 30, 40, 200, 300, 70_000} {
		msg := &pb.Msg{T: &pb.Msg_LaneProposalV2{LaneProposalV2: &pb.LaneBlock{Payload: &pb.Payload{Txs: [][]byte{make([]byte, size)}}}}}
		c := &pqCommittee{evmChainID: pqTestEVMChainID}
		got := c.signMessage(msg)
		signBytes := []byte{0, 0, 0, 0, 0, 0x0a, 0xe3, 0xf2}
		hashable.WithCanonical(msg, func(encoded []byte) { signBytes = append(signBytes, encoded...) })
		field := utils.OrPanic1(rlp.EncodeToBytes([][]byte{signBytes}))
		require.Equal(t, [32]byte(crypto.Keccak256(pqAuthPrefix, []byte{5}, field)), got)
	}
}

func TestPQCommittee(t *testing.T) {
	for _, scheme := range pqsig.Schemes {
		t.Run(scheme.Name(), func(t *testing.T) { testPQCommittee(t, scheme) })
	}
}

func testPQCommittee(t *testing.T, scheme *pqsig.Scheme) {
	rng := utils.TestRng()
	key, other := GenSecretKey(rng), GenSecretKey(rng)
	msg := GenValidatorAddrAnnouncement(rng)
	classical := key.Sign(msg)
	require.NoError(t, classical.VerifySig())

	t.Cleanup(func() { require.NoError(t, SetPQCommittee(0, nil)) })
	keys := map[PublicKey][]byte{key.Public(): key.PQPublicKey(scheme), other.Public(): other.PQPublicKey(scheme)}
	require.NoError(t, SetPQCommittee(pqTestEVMChainID+1, keys))
	elsewhere := key.Sign(msg)
	require.NoError(t, SetPQCommittee(pqTestEVMChainID, keys))
	signed := key.Sign(msg)
	require.NoError(t, signed.VerifySig())

	encoded := SignatureConv.Encode(signed.sig)
	require.Equal(t, scheme.SignatureSize(), len(encoded.Sig))
	require.True(t, encoded.MaxSize() >= len(encoded.Sig))
	decoded, err := SignatureConv.Decode(encoded)
	require.NoError(t, err)
	require.NoError(t, newSigned(msg, decoded).VerifySig())

	require.Error(t, classical.VerifySig(), "Ed25519, which a quantum computer forges")
	require.Error(t, elsewhere.VerifySig(), "a signature for another chain")
	require.Error(t, newSigned(msg, &Signature{key: key.Public(), sig: other.Sign(msg).sig.sig}).VerifySig())
	require.Error(t, GenSecretKey(rng).Sign(msg).VerifySig(), "a key outside the committee")
	encoded.Sig = bytes.Clone(encoded.Sig[:len(encoded.Sig)-1])
	_, err = SignatureConv.Decode(encoded)
	require.Error(t, err)

	keys[other.Public()] = key.PQPublicKey(scheme)
	require.Error(t, SetPQCommittee(pqTestEVMChainID, keys), "one PQ key for two validators")
	keys = map[PublicKey][]byte{key.Public(): key.PQPublicKey(pqsig.MLDSA44), other.Public(): other.PQPublicKey(pqsig.MLDSA65)}
	require.Error(t, SetPQCommittee(pqTestEVMChainID, keys), "validators with different schemes")
	require.NoError(t, SetPQCommittee(0, nil))
	require.NoError(t, classical.VerifySig())
	require.Error(t, signed.VerifySig(), "a PQ signature on a chain without PQ keys")
}
