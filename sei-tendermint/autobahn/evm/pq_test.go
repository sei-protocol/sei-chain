package evm

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	"github.com/stretchr/testify/require"
)

func pqTestTxs(sender common.Address, first uint64, count int) []*PQTx {
	txs := make([]*PQTx, count)
	for i := range txs {
		txs[i] = &PQTx{ChainID: big.NewInt(713950), Nonce: first + uint64(i), GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(1_000_000_000_000),
			Gas: 200_000, To: &common.Address{0x11}, Value: big.NewInt(int64(i)), Sender: sender, Alg: pqsig.MLDSA44.ID}
	}
	return txs
}

// The vectors come from Axion's axion-pq-auth crate, with a placeholder signature of 0x07 bytes.
func TestPQWireFormatMatchesAxion(t *testing.T) {
	file, err := os.Open("testdata/sip8_axion.jsonl")
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()
	lines := bufio.NewScanner(file)
	lines.Buffer(nil, 1<<20)
	batches := 0
	for lines.Scan() {
		var v struct {
			Message, Envelope string
			Surcharge         []uint64
			Txs               []string
		}
		require.NoError(t, json.Unmarshal(lines.Bytes(), &v))
		var leaves []byte
		var decoded []*EvmTx
		for i, encoded := range v.Txs {
			raw, err := hex.DecodeString(encoded)
			require.NoError(t, err)
			tx, err := decodePQTx(raw)
			require.NoError(t, err)
			require.Equal(t, raw, []byte(tx.Encode()))
			require.Equal(t, v.Surcharge[i], tx.surcharge(pqsig.MLDSA44))
			leaves = append(leaves, tx.message().Bytes()...)
			wire, err := decodeWire(raw)
			require.NoError(t, err)
			require.Equal(t, uint64(len(raw)), wire.Size())
			require.Equal(t, crypto.Keccak256Hash(raw), wire.Hash())
			decoded = append(decoded, &wire)
		}
		require.Equal(t, v.Message, hex.EncodeToString(decoded[0].pq.proofs[0].message[:]))
		if len(v.Txs) == 1 {
			continue
		}
		batches++
		require.Equal(t, leaves, decoded[0].pq.leaves)
		envelope, err := hex.DecodeString(v.Envelope)
		require.NoError(t, err)
		parts, err := splitPQBatch(envelope)
		require.NoError(t, err)
		require.Len(t, parts, len(v.Txs))
		errs := make([]error, len(decoded))
		linkPQBatches(decoded, errs)
		for i, tx := range decoded {
			require.NoError(t, errs[i])
			require.Same(t, decoded[0].pq.proofs[0], tx.pq.proofs[0])
		}
	}
	require.Equal(t, 3, batches)
}

func TestPQDecodingRefusesOtherEncodings(t *testing.T) {
	_, key := mldsa44.NewKeyFromSeed(&[32]byte{1})
	envelope, err := SignPQBatch(pqTestTxs(common.Address{1}, 5, 3), key)
	require.NoError(t, err)
	parts, err := splitPQBatch(envelope)
	require.NoError(t, err)
	for _, raw := range parts {
		_, err := decodePQTx(raw)
		require.NoError(t, err)
		_, err = decodePQTx(append(bytes.Clone(raw), 0))
		require.Error(t, err, "trailing byte")
		_, err = decodePQTx(raw[:len(raw)-1])
		require.Error(t, err, "truncated")
	}
	other := bytes.Clone(parts[0])
	other[0] = PQTxType
	_, err = decodePQTx(other)
	require.Error(t, err, "a batch transaction under the other type")
	for _, count := range []int{0, 1, MaxPQBatch + 1} {
		_, err = SignPQBatch(pqTestTxs(common.Address{1}, 0, count), key)
		require.Error(t, err)
	}
}

// A signature covers only its own sender's transactions, each at its own nonce, whatever leaves it lists.
func TestPQBatchCoversOnlyItsOwnSpan(t *testing.T) {
	attacker, victim := common.Address{0xaa}, common.Address{0xbb}
	_, key := mldsa44.NewKeyFromSeed(&[32]byte{1})
	forge := func(stolen *PQTx) []*EvmTx {
		lead := pqTestTxs(attacker, 5, 1)[0]
		lead.FirstNonce, lead.Count = 5, 2
		lead.Leaves = append(lead.message().Bytes(), stolen.message().Bytes()...)
		message := lead.batchMessage()
		lead.Signature = pqsig.MLDSA44.Sign(key, message[:])
		var out []*EvmTx
		for _, tx := range []*PQTx{lead, stolen} {
			wire, err := decodeWire(tx.Encode())
			require.NoError(t, err)
			out = append(out, &wire)
		}
		return out
	}
	member := func(sender common.Address, nonce, first uint64, count uint16) *PQTx {
		tx := pqTestTxs(sender, nonce, 1)[0]
		tx.FirstNonce, tx.Count = first, count
		return tx
	}
	otherScheme := member(attacker, 6, 5, 2)
	otherScheme.Alg = pqsig.MLDSA65.ID
	for name, tc := range map[string]struct {
		tx      *PQTx
		covered bool
	}{
		"its own":          {member(attacker, 6, 5, 2), true},
		"another sender's": {member(victim, 6, 5, 2), false},
		"another span":     {member(attacker, 6, 4, 3), false},
		"another count":    {member(attacker, 6, 5, 4), false},
		"another position": {member(attacker, 8, 5, 4), false},
		"another scheme":   {otherScheme, false},
	} {
		t.Run(name, func(t *testing.T) {
			txs := forge(tc.tx)
			errs := make([]error, len(txs))
			linkPQBatches(txs, errs)
			if tc.covered {
				require.NoError(t, errors.Join(errs...))
			} else {
				require.ErrorIs(t, errs[0], errPQPartial)
				require.ErrorIs(t, errs[1], errPQNoLeader)
			}
		})
	}
}

func FuzzDecodePQTx(f *testing.F) {
	_, key := mldsa44.NewKeyFromSeed(&[32]byte{1})
	envelope, err := SignPQBatch(pqTestTxs(common.Address{1}, 5, 2), key)
	require.NoError(f, err)
	parts, err := splitPQBatch(envelope)
	require.NoError(f, err)
	for _, raw := range parts {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) == 0 || (raw[0] != PQTxType && raw[0] != PQBatchTxType) {
			return
		}
		if tx, err := decodePQTx(raw); err == nil {
			require.Equal(t, raw, []byte(tx.Encode()))
		}
	})
}

func TestPQRegistryJumpsLandOnLabels(t *testing.T) {
	code := PQRegistryCode()
	jumps := 0
	for pc := 0; pc < len(code); pc++ {
		op := code[pc]
		if op == 0x60 && (code[pc+2] == 0x56 || code[pc+2] == 0x57) {
			require.Equal(t, byte(0x5b), code[code[pc+1]], "the jump at %d", pc+2)
			jumps++
		}
		if op >= 0x60 && op <= 0x7f {
			pc += int(op - 0x5f)
		}
	}
	require.Equal(t, 12, jumps)
}

// sei-load signed the batch, for chain 713799 with account 1 of shard 0 of its seed "parity-test".
func TestPQBatchFromSeiLoad(t *testing.T) {
	seed := [32]byte(crypto.Keccak256([]byte("seiload/accounts/parity-test"), binary.BigEndian.AppendUint64(make([]byte, 8), 1)))
	key, _ := mldsa44.NewKeyFromSeed(&seed)
	encoded, err := os.ReadFile("testdata/sei_load_batch.hex")
	require.NoError(t, err)
	raw, err := hex.DecodeString(strings.TrimSpace(string(encoded)))
	require.NoError(t, err)
	parts, err := splitPQBatch(raw)
	require.NoError(t, err)
	require.Len(t, parts, 3)
	txs := make([]*EvmTx, len(parts))
	for i, part := range parts {
		tx, err := decodeWire(part)
		require.NoError(t, err)
		txs[i] = &tx
	}
	errs := make([]error, len(txs))
	linkPQBatches(txs, errs)
	require.NoError(t, errors.Join(errs...))
	proof := txs[0].pq.proofs[0]
	require.True(t, pqsig.MLDSA44.Verify(key, proof.message[:], proof.sig))
}
