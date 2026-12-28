package evm

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"

	"github.com/cloudflare/circl/sign"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
)

const (
	// PQTxType is SIP-5's PQ_AUTH_TX_TYPE: a transaction that carries its own ML-DSA signature.
	PQTxType = 0x70
	// PQBatchTxType is SIP-8's PQ_BATCH_TX_TYPE: one of a sender's consecutive transactions that a single
	// signature, carried by the first, authorizes together.
	PQBatchTxType = 0x74
	// PQBatchType is the domain of a batch's signed message, and the prefix of a batch submitted whole.
	PQBatchType = 0x75
	// MaxPQBatch is the most transactions one signature may cover.
	MaxPQBatch = 16

	pqHashKeccak = 0x01

	pqBindingGas  = 2_100
	pqAuthByteGas = 16
	pqBatchLeaf   = 100
)

var (
	errPQNoLeader = errors.New("PQ batch transaction without its batch's signature")
	errPQPartial  = errors.New("PQ batch without all of its transactions")
	errPQAlone    = errors.New("a PQ batch must be submitted whole")
)

// PQTx is a SIP-5 transaction, signed with the scheme of ID Alg. Count is 0 outside a batch; otherwise the batch covers the nonces
// [FirstNonce, FirstNonce+Count), and only its first transaction holds Signature and Leaves.
type PQTx struct {
	ChainID    *big.Int
	Nonce      uint64
	GasTipCap  *big.Int
	GasFeeCap  *big.Int
	Gas        uint64
	To         *common.Address
	Value      *big.Int
	Data       []byte
	AccessList ethtypes.AccessList
	Sender     common.Address
	Alg        uint8
	FirstNonce uint64
	Count      uint16
	Signature  []byte
	Leaves     []byte
}

func (t *PQTx) wireType() byte {
	if t.Count > 0 {
		return PQBatchTxType
	}
	return PQTxType
}

// leads reports whether t carries its batch's signature.
func (t *PQTx) leads() bool { return t.Count > 0 && t.Nonce == t.FirstNonce }

// follows reports whether t relies on the signature of an earlier transaction.
func (t *PQTx) follows() bool { return t.Count > 0 && t.Nonce != t.FirstNonce }

// encode returns the typed RLP list of the transaction, without its signature and leaves unless signed.
func (t *PQTx) encode(signed bool) []byte {
	buf := rlp.NewEncoderBuffer(nil)
	list := buf.List()
	for _, field := range []any{t.ChainID, t.Nonce, t.GasTipCap, t.GasFeeCap, t.Gas} {
		mustEncode(buf, field)
	}
	if t.To == nil {
		buf.WriteBytes(nil)
	} else {
		buf.WriteBytes(t.To[:])
	}
	mustEncode(buf, t.Value)
	buf.WriteBytes(t.Data)
	mustEncode(buf, t.AccessList)
	buf.ListEnd(buf.List()) // no authorizations
	buf.WriteBytes(t.Sender[:])
	buf.WriteUint64(uint64(t.Alg))
	if t.Count > 0 {
		buf.WriteUint64(t.FirstNonce)
		buf.WriteUint64(uint64(t.Count))
	}
	buf.WriteUint64(pqHashKeccak)
	if signed {
		buf.WriteBytes(t.Signature)
		if t.leads() {
			buf.WriteBytes(t.Leaves)
		}
	}
	buf.ListEnd(list)
	return append([]byte{t.wireType()}, buf.ToBytes()...)
}

func mustEncode(buf rlp.EncoderBuffer, value any) {
	if err := rlp.Encode(buf, value); err != nil {
		panic(fmt.Sprintf("encode PQ transaction field: %v", err))
	}
}

// Encode returns the transaction as a block holds it.
func (t *PQTx) Encode() RawTx { return t.encode(true) }

// message is SIP-5's tx_message: what a signature outside a batch covers, and a batch's leaf.
func (t *PQTx) message() common.Hash { return crypto.Keccak256Hash(t.encode(false)) }

// batchMessage is the message of the signature that covers a batch: its chain, sender, nonces and the
// Merkle root of its leaves.
func (t *PQTx) batchMessage() common.Hash {
	enc, err := rlp.EncodeToBytes([]any{t.ChainID, t.Sender, t.Alg, t.FirstNonce, t.Count, uint8(pqHashKeccak), pqBatchRoot(t.Leaves)})
	if err != nil {
		panic(fmt.Sprintf("encode PQ batch message: %v", err))
	}
	return crypto.Keccak256Hash([]byte{PQBatchType}, enc)
}

// pqBatchRoot returns the root of the binary Merkle tree over concatenated leaves. A node without a sibling
// rises unchanged, and inner nodes are hashed apart from leaves.
func pqBatchRoot(leaves []byte) common.Hash {
	level := make([]common.Hash, len(leaves)/common.HashLength)
	for i := range level {
		level[i] = common.Hash(leaves[i*common.HashLength:][:common.HashLength])
	}
	for len(level) > 1 {
		next := level[:0]
		for i := 0; i < len(level); i += 2 {
			if i+1 == len(level) {
				next = append(next, level[i])
				continue
			}
			next = append(next, crypto.Keccak256Hash([]byte{PQBatchType}, level[i][:], level[i+1][:]))
		}
		level = next
	}
	return level[0]
}

// SignPQTx signs t on its own and returns its encoding.
func SignPQTx(t *PQTx, key sign.PrivateKey) (RawTx, error) {
	scheme, err := pqsig.Of(key)
	if err != nil {
		return nil, err
	}
	t.Alg, t.Count, t.FirstNonce, t.Leaves = scheme.ID, 0, 0, nil
	message := t.message()
	t.Signature = scheme.Sign(key, message[:])
	return t.Encode(), nil
}

// SignPQBatch signs txs, one sender's transactions with consecutive nonces, with one signature and returns
// the batch as it is submitted.
func SignPQBatch(txs []*PQTx, key sign.PrivateKey) (RawTx, error) {
	if len(txs) < 2 || len(txs) > MaxPQBatch {
		return nil, fmt.Errorf("a PQ batch holds 2 to %d transactions, got %d", MaxPQBatch, len(txs))
	}
	scheme, err := pqsig.Of(key)
	if err != nil {
		return nil, err
	}
	lead := txs[0]
	leaves := make([]byte, 0, len(txs)*common.HashLength)
	for i, t := range txs {
		if t.Sender != lead.Sender || t.Nonce != lead.Nonce+uint64(i) || t.ChainID.Cmp(lead.ChainID) != 0 {
			return nil, errors.New("a PQ batch is one sender's transactions with consecutive nonces")
		}
		t.Alg = scheme.ID
		t.FirstNonce, t.Count, t.Signature, t.Leaves = lead.Nonce, uint16(len(txs)), nil, nil //nolint:gosec // at most MaxPQBatch.
		leaves = append(leaves, t.message().Bytes()...)
	}
	lead.Leaves = leaves
	message := lead.batchMessage()
	lead.Signature = scheme.Sign(key, message[:])
	raw := make([][]byte, len(txs))
	for i, t := range txs {
		raw[i] = t.Encode()
	}
	enc, err := rlp.EncodeToBytes(raw)
	if err != nil {
		return nil, err
	}
	return append(RawTx{PQBatchType}, enc...), nil
}

// splitPQBatch returns the transactions of a batch submitted whole.
func splitPQBatch(raw RawTx) ([]RawTx, error) {
	var txs []RawTx
	if err := rlp.DecodeBytes(raw[1:], &txs); err != nil {
		return nil, fmt.Errorf("decode PQ batch: %w", err)
	}
	if len(txs) < 2 || len(txs) > MaxPQBatch {
		return nil, fmt.Errorf("a PQ batch holds 2 to %d transactions, got %d", MaxPQBatch, len(txs))
	}
	return txs, nil
}

// decodePQTx decodes a transaction of either PQ wire type, refusing every encoding but its canonical one.
func decodePQTx(raw RawTx) (*PQTx, error) {
	t := new(PQTx)
	s := rlp.NewStream(bytes.NewReader(raw[1:]), uint64(len(raw)-1)) //nolint:gosec // a length.
	if err := t.decode(s, raw[0] == PQBatchTxType); err != nil {
		return nil, fmt.Errorf("decode PQ transaction: %w", err)
	}
	if _, _, err := s.Kind(); !errors.Is(err, io.EOF) {
		return nil, errors.New("decode PQ transaction: trailing bytes")
	}
	return t, nil
}

func (t *PQTx) decode(s *rlp.Stream, batched bool) error {
	if _, err := s.List(); err != nil {
		return err
	}
	if err := decodeFields(s, &t.ChainID, &t.Nonce, &t.GasTipCap, &t.GasFeeCap, &t.Gas); err != nil {
		return err
	}
	to, err := s.Bytes()
	switch {
	case err != nil:
		return err
	case len(to) == common.AddressLength:
		t.To = new(common.BytesToAddress(to))
	case len(to) != 0:
		return errors.New("recipient length")
	}
	if err := decodeFields(s, &t.Value, &t.Data, &t.AccessList); err != nil {
		return err
	}
	if _, err := s.List(); err != nil {
		return err
	}
	if s.ListEnd() != nil {
		return errors.New("PQ authorization lists are not supported")
	}
	var hashID uint8
	if err := decodeFields(s, &t.Sender, &t.Alg); err != nil {
		return err
	}
	if batched {
		if err := decodeFields(s, &t.FirstNonce, &t.Count); err != nil {
			return err
		}
		end := t.FirstNonce + uint64(t.Count)
		if t.Count < 2 || t.Count > MaxPQBatch || end < t.FirstNonce {
			return errors.New("batch size")
		}
		if t.Nonce < t.FirstNonce || t.Nonce >= end {
			return errors.New("nonce outside the batch")
		}
	}
	if err := decodeFields(s, &hashID, &t.Signature); err != nil {
		return err
	}
	scheme, ok := pqsig.ByID(t.Alg)
	if !ok || hashID != pqHashKeccak {
		return errors.New("unsupported algorithm")
	}
	signatureSize := scheme.SignatureSize()
	if t.follows() {
		signatureSize = 0
	}
	if len(t.Signature) != signatureSize {
		return errors.New("signature length")
	}
	if t.leads() {
		if err := s.Decode(&t.Leaves); err != nil {
			return err
		}
		if len(t.Leaves) != int(t.Count)*common.HashLength {
			return errors.New("batch leaves length")
		}
	}
	return s.ListEnd()
}

func decodeFields(s *rlp.Stream, fields ...any) error {
	for _, field := range fields {
		if err := s.Decode(field); err != nil {
			return err
		}
	}
	return nil
}

// surcharge is the intrinsic gas SIP-5 and SIP-8 add for t's authentication bytes and, on the transaction
// that carries the signature, its verification.
func (t *PQTx) surcharge(scheme *pqsig.Scheme) uint64 {
	const fixed = 1 + common.AddressLength + 1 + 1 // sender, algorithm and hash function
	size := uint64(fixed) + rlp.BytesSize(t.Signature)
	gas := uint64(0)
	if t.Count > 0 {
		size += uint64(rlp.IntSize(t.FirstNonce)) + uint64(rlp.IntSize(uint64(t.Count))) //nolint:gosec // sizes are positive.
		gas += pqBatchLeaf
	}
	if t.leads() {
		size += rlp.BytesSize(t.Leaves)
	}
	if !t.follows() {
		gas += scheme.VerifyGas + pqBindingGas
	}
	return gas + pqAuthByteGas*size
}

// pqSpan is the transactions one signature of scheme covers: sender's, with the count nonces from first.
type pqSpan struct {
	sender common.Address
	scheme *pqsig.Scheme
	first  uint64
	count  uint16
}

// pqProof is one signature. Every transaction it covers shares it.
type pqProof struct {
	span    pqSpan
	message common.Hash
	sig     []byte
	// checkedBy is the key the signature was last checked against, zero if never, and valid the outcome.
	checkedBy PQKeyID
	valid     bool
}

// pqAuth is what a PQ transaction carries beyond the fee-market transaction it executes as.
type pqAuth struct {
	hash      common.Hash
	size      uint64
	surcharge uint64
	span      pqSpan
	// leaf is the transaction's own message.
	leaf common.Hash
	// leaves is what the signature this transaction carries covers in nonce order, nil when it carries none.
	leaves []byte
	// proofs are the signatures that cover the transaction. More than one only when a block repeats a batch's
	// first transaction under different signatures.
	proofs []*pqProof
}

// decodeWire decodes raw. A PQ transaction comes back as the unsigned fee-market transaction it executes as
// with the sender it claims, which its proofs and the sender's key must still confirm.
func decodeWire(raw RawTx) (EvmTx, error) {
	if len(raw) == 0 || (raw[0] != PQTxType && raw[0] != PQBatchTxType) {
		tx := new(ethtypes.Transaction)
		if err := tx.UnmarshalBinary(raw); err != nil {
			return EvmTx{}, err
		}
		return EvmTx{tx: tx}, nil
	}
	t, err := decodePQTx(raw)
	if err != nil {
		return EvmTx{}, err
	}
	scheme, _ := pqsig.ByID(t.Alg) // decodePQTx refuses others.
	auth := &pqAuth{hash: raw.Hash(), size: uint64(len(raw)), surcharge: t.surcharge(scheme), leaf: t.message(),
		span: pqSpan{sender: t.Sender, scheme: scheme, first: t.FirstNonce, count: t.Count}}
	if t.Gas < auth.surcharge {
		return EvmTx{}, fmt.Errorf("gas limit %d is below the PQ surcharge %d", t.Gas, auth.surcharge)
	}
	switch {
	case t.Count == 0:
		auth.leaves = auth.leaf[:]
		auth.proofs = []*pqProof{{span: auth.span, message: auth.leaf, sig: t.Signature}}
	case t.leads():
		if common.Hash(t.Leaves[:common.HashLength]) != auth.leaf {
			return EvmTx{}, errors.New("the first PQ batch leaf is not its own transaction")
		}
		auth.leaves = t.Leaves
		auth.proofs = []*pqProof{{span: auth.span, message: t.batchMessage(), sig: t.Signature}}
	}
	inner := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: t.ChainID, Nonce: t.Nonce, GasTipCap: t.GasTipCap,
		GasFeeCap: t.GasFeeCap, Gas: t.Gas, To: t.To, Value: t.Value, Data: t.Data, AccessList: t.AccessList})
	return EvmTx{tx: inner, sender: t.Sender, pq: auth}, nil
}

// pqLeaf names a place in a batch and the transaction a signature puts there.
type pqLeaf struct {
	span  pqSpan
	nonce uint64
	leaf  common.Hash
}

// linkPQBatches gives each batch transaction in txs the signatures among txs that cover it, and sets an error
// for one that none covers. A signature covers only its own sender's transactions, each at its own nonce, and
// only when all of them are in txs. A nil entry of txs is skipped. The outcome depends only on the bytes of txs.
func linkPQBatches(txs []*EvmTx, errs []error) {
	followers := map[pqLeaf][]*EvmTx{}
	for _, tx := range txs {
		if tx != nil && tx.pq != nil && tx.pq.leaves == nil {
			at := pqLeaf{tx.pq.span, tx.Nonce(), tx.pq.leaf}
			followers[at] = append(followers[at], tx)
		}
	}
	for i, tx := range txs {
		if tx == nil || tx.pq == nil || tx.pq.span.count == 0 || tx.pq.leaves == nil {
			continue
		}
		covered := make([][]*EvmTx, 0, tx.pq.span.count-1)
		for n := 1; n < int(tx.pq.span.count); n++ {
			if members := followers[tx.pq.leafAt(n)]; len(members) > 0 {
				covered = append(covered, members)
			}
		}
		if len(covered) != int(tx.pq.span.count)-1 {
			txs[i], errs[i] = nil, errPQPartial
			continue
		}
		for _, members := range covered {
			for _, member := range members {
				member.pq.proofs = append(member.pq.proofs, tx.pq.proofs...)
			}
		}
	}
	for i, tx := range txs {
		if tx != nil && tx.pq != nil && len(tx.pq.proofs) == 0 {
			txs[i], errs[i] = nil, errPQNoLeader
		}
	}
}

// leafAt returns the n-th transaction that the signature a carries covers.
func (a *pqAuth) leafAt(n int) pqLeaf {
	return pqLeaf{a.span, a.span.first + uint64(n), common.Hash(a.leaves[n*common.HashLength:][:common.HashLength])} //nolint:gosec // n is non-negative.
}

// wholePQBatches returns txs, at most one per sender and nonce and in nonce order, without the batch
// transactions whose batch is not all in txs.
func wholePQBatches(txs []EvmTx) []EvmTx {
	type batch struct {
		leader  *pqAuth
		members uint16
	}
	batches := map[pqSpan]*batch{}
	for _, tx := range txs {
		if tx.pq == nil || tx.pq.span.count == 0 {
			continue
		}
		if tx.pq.leaves != nil {
			batches[tx.pq.span] = &batch{leader: tx.pq, members: 1}
			continue
		}
		b, ok := batches[tx.pq.span]
		if ok && b.leader.leafAt(int(tx.Nonce()-tx.pq.span.first)).leaf == tx.pq.leaf { //nolint:gosec // below MaxPQBatch.
			b.members++
		}
	}
	return slices.DeleteFunc(txs, func(tx EvmTx) bool {
		if tx.pq == nil || tx.pq.span.count == 0 {
			return false
		}
		b, ok := batches[tx.pq.span]
		return !ok || b.members != tx.pq.span.count
	})
}

// PQSurcharge returns the gas the PQ authentication adds to the transaction, 0 for a classical one.
func (tx EvmTx) PQSurcharge() uint64 {
	if tx.pq == nil {
		return 0
	}
	return tx.pq.surcharge
}

// Hash returns the hash of the transaction as encoded.
func (tx EvmTx) Hash() common.Hash {
	if tx.pq != nil {
		return tx.pq.hash
	}
	return tx.tx.Hash()
}

// Size returns the encoded size of the transaction.
func (tx EvmTx) Size() uint64 {
	if tx.pq != nil {
		return tx.pq.size
	}
	return tx.tx.Size()
}
