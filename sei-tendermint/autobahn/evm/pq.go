package evm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"math/big"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

// This file is benchmark-only: it accepts SIP-5 PQAuthTx (0x70) signed with ML-DSA-44, whose public keys
// a registry contract holds. A binding must not change once its account has sent a PQ transaction.

const (
	// PQTxType is SIP-5's PQ_AUTH_TX_TYPE.
	PQTxType = 0x70
	// PQAlgMLDSA44 is SIP-5's ML_DSA_44_ID.
	PQAlgMLDSA44 = 0x01
	pqHashKeccak = 1

	pqVerifyGas   = 40_000
	pqBindingGas  = 2_100
	pqAuthByteGas = 16

	pqKeyWords = (mldsa44.PublicKeySize + 31) / 32
)

var (
	pqContext = []byte("SEI_SIP_5_V1")
	// PQRegistry is the registry contract, from SEID_PQ_REGISTRY. PQ transactions are refused when unset.
	PQRegistry = common.HexToAddress(os.Getenv("SEID_PQ_REGISTRY"))
	// pqKeyCache keeps parsed public keys in memory, from SEID_PQ_KEY_CACHE. Off, every verification
	// reads and parses the key from state.
	pqKeyCache = os.Getenv("SEID_PQ_KEY_CACHE") != ""
	pqKeys     sync.Map
)

// PQAuthTx is the wire form of a SIP-5 0x70 transaction.
type PQAuthTx struct {
	ChainID    *big.Int
	Nonce      uint64
	GasTipCap  *big.Int
	GasFeeCap  *big.Int
	Gas        uint64
	To         *common.Address `rlp:"nil"`
	Value      *big.Int
	Data       []byte
	AccessList ethtypes.AccessList
	AuthList   []rlp.RawValue
	Sender     common.Address
	AlgID      uint8
	HashID     uint8
	Signature  []byte
}

type pqUnsigned struct {
	ChainID    *big.Int
	Nonce      uint64
	GasTipCap  *big.Int
	GasFeeCap  *big.Int
	Gas        uint64
	To         *common.Address `rlp:"nil"`
	Value      *big.Int
	Data       []byte
	AccessList ethtypes.AccessList
	AuthList   []rlp.RawValue
	Sender     common.Address
	AlgID      uint8
	HashID     uint8
}

// SigningHash is SIP-5's tx_message.
func (t *PQAuthTx) SigningHash() common.Hash {
	enc, err := rlp.EncodeToBytes(&pqUnsigned{t.ChainID, t.Nonce, t.GasTipCap, t.GasFeeCap, t.Gas, t.To, t.Value,
		t.Data, t.AccessList, t.AuthList, t.Sender, t.AlgID, t.HashID})
	if err != nil {
		panic(err)
	}
	return crypto.Keccak256Hash([]byte{PQTxType}, enc)
}

// SignPQTx fills t's algorithm and signature and returns its encoding.
func SignPQTx(t *PQAuthTx, key *mldsa44.PrivateKey) (RawTx, error) {
	t.AlgID, t.HashID = PQAlgMLDSA44, pqHashKeccak
	t.Signature = make([]byte, mldsa44.SignatureSize)
	if err := mldsa44.SignTo(key, t.SigningHash().Bytes(), pqContext, false, t.Signature); err != nil {
		return nil, err
	}
	enc, err := rlp.EncodeToBytes(t)
	if err != nil {
		return nil, err
	}
	return append(RawTx{PQTxType}, enc...), nil
}

// pqAuth is what a PQ transaction carries beyond the fee-market transaction it executes as.
type pqAuth struct {
	hash    common.Hash
	size    uint64
	message common.Hash
	sig     []byte
	// surcharge is the intrinsic gas SIP-5 adds for the signature.
	surcharge uint64
}

// PQSurcharge returns the gas a PQ signature adds to the transaction, 0 for a classical one.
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

// decodeWire decodes raw. For a PQ transaction it returns the unsigned fee-market transaction it executes as
// and its claimed sender, which verifyPQ must check.
func decodeWire(raw RawTx) (EvmTx, error) {
	if len(raw) == 0 || raw[0] != PQTxType {
		tx := new(ethtypes.Transaction)
		if err := tx.UnmarshalBinary(raw); err != nil {
			return EvmTx{}, err
		}
		return EvmTx{tx: tx}, nil
	}
	var t PQAuthTx
	if err := rlp.DecodeBytes(raw[1:], &t); err != nil {
		return EvmTx{}, fmt.Errorf("decode PQ transaction: %w", err)
	}
	switch {
	case PQRegistry == (common.Address{}):
		return EvmTx{}, ethtypes.ErrTxTypeNotSupported
	case t.AlgID != PQAlgMLDSA44 || t.HashID != pqHashKeccak || len(t.Signature) != mldsa44.SignatureSize:
		return EvmTx{}, errors.New("unsupported PQ algorithm or signature length")
	case len(t.AuthList) != 0:
		return EvmTx{}, errors.New("PQ authorization lists are not supported")
	}
	inner := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: t.ChainID, Nonce: t.Nonce, GasTipCap: t.GasTipCap,
		GasFeeCap: t.GasFeeCap, Gas: t.Gas, To: t.To, Value: t.Value, Data: t.Data, AccessList: t.AccessList})
	const authBytes = 21 + 1 + 1 + 3 + mldsa44.SignatureSize
	auth := &pqAuth{hash: raw.Hash(), size: uint64(len(raw)), message: t.SigningHash(), sig: t.Signature,
		surcharge: pqVerifyGas + pqBindingGas + pqAuthByteGas*authBytes}
	if t.Gas < auth.surcharge {
		return EvmTx{}, errors.New("gas limit is below the PQ signature surcharge")
	}
	return EvmTx{tx: inner, sender: t.Sender, pq: auth}, nil
}

// PQStateReader reads committed registry storage.
type PQStateReader interface {
	GetState(address common.Address, slot common.Hash) common.Hash
}

// PQBindingSlot returns the i-th storage slot of account's binding: 0 is set once it is bound, 1 holds the
// key's hash and the rest hold the key.
func PQBindingSlot(account common.Address, i uint64) common.Hash {
	base := new(uint256.Int).SetBytes(crypto.Keccak256(account.Bytes(), []byte("SEI_PQ_BINDING")))
	return base.AddUint64(base, i).Bytes32()
}

func readPQKey(state PQStateReader, account common.Address, m *pqMetrics) (*mldsa44.PublicKey, error) {
	start := time.Now()
	if state.GetState(PQRegistry, PQBindingSlot(account, 0)) == (common.Hash{}) {
		return nil, errors.New("account has no PQ key")
	}
	var raw [pqKeyWords * 32]byte
	for i := range uint64(pqKeyWords) {
		word := state.GetState(PQRegistry, PQBindingSlot(account, i+2))
		copy(raw[i*32:], word[:])
	}
	read := time.Now()
	m.readSeconds.Add(read.Sub(start).Seconds())
	defer func() { m.parseSeconds.Add(time.Since(read).Seconds()) }()
	key := new(mldsa44.PublicKey)
	if err := key.UnmarshalBinary(raw[:mldsa44.PublicKeySize]); err != nil {
		return nil, err
	}
	return key, nil
}

// verifyPQ checks tx's signature against its sender's registered key.
func verifyPQ(tx EvmTx, state PQStateReader, m *pqMetrics) error {
	if state == nil {
		return errors.New("PQ transactions need registry state")
	}
	var key *mldsa44.PublicKey
	if cached, ok := pqKeys.Load(tx.sender); pqKeyCache && ok {
		key = cached.(*mldsa44.PublicKey)
	} else {
		var err error
		if key, err = readPQKey(state, tx.sender, m); err != nil {
			return err
		}
		if pqKeyCache {
			pqKeys.Store(tx.sender, key)
		}
	}
	read := time.Now()
	ok := mldsa44.Verify(key, tx.pq.message[:], pqContext, tx.pq.sig)
	m.verifySeconds.Add(time.Since(read).Seconds())
	m.verified.Inc()
	if !ok {
		return errors.New("invalid PQ signature")
	}
	return nil
}

// PQRegistryCode returns runtime bytecode that binds its caller to the ML-DSA-44 key in calldata.
func PQRegistryCode() []byte {
	c := []byte{
		0x33, 0x60, 96, 0x1b, 0x60, 0, 0x52, // mem[0:20] = caller
	}
	c = append(c, 0x6d) // PUSH14
	c = append(c, "SEI_PQ_BINDING"...)
	c = append(c, 0x60, 144, 0x1b, 0x60, 20, 0x52) // mem[20:34] = tag
	c = append(c, 0x60, 34, 0x60, 0, 0x20)         // base
	c = append(c, 0x60, 1, 0x81, 0x55)             // sstore(base, 1)
	c = append(c, 0x36, 0x60, 0, 0x60, 64, 0x37, 0x36, 0x60, 64, 0x20, 0x81, 0x60, 1, 0x01, 0x55)
	for i := range pqKeyWords {
		var off [2]byte
		binary.BigEndian.PutUint16(off[:], uint16(i*32)) //nolint:gosec // at most 42 words
		c = append(c, 0x61, off[0], off[1], 0x35, 0x81, 0x60, byte(i+2), 0x01, 0x55)
	}
	return append(c, 0x00)
}
