package evm

import (
	"errors"
	"fmt"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	lru "github.com/hashicorp/golang-lru/v2"
)

// PQRegistry is the genesis contract that binds accounts to PQ keys. A chain whose genesis holds PQRegistryCode
// there takes PQ transactions only, and other chains take none.
//
// An account's binding is the registry slot numbered by its address. It holds the PQKeyID of its key.
var PQRegistry = common.HexToAddress("0x0000000000000000000000000000000000001070")

// PQKeyID is the address of the contract whose code is a zero byte and then the key. The registry never
// reuses one, so an ID always names the same key. The zero ID names none.
type PQKeyID = common.Address

const (
	// maxParsedPQKeys bounds the parsed keys a Signer keeps, each about 22 KB.
	maxParsedPQKeys = 1 << 19
	// pqKeyShards is how many independently locked parts those keys are split into.
	pqKeyShards = 256
)

var (
	// pqAddressTag is SIP-5's PQADDR_TAG.
	pqAddressTag = []byte("SEI_PQ_ADDR_V1__")

	errPQNoKey     = errors.New("the sender has no PQ key")
	errPQSignature = errors.New("invalid PQ signature")
	errPQRequired  = errors.New("the chain takes PQ transactions only")
)

// PQState reads the state PQ keys live in.
type PQState interface {
	GetState(address common.Address, slot common.Hash) common.Hash
	GetCode(address common.Address) []byte
}

// PQChain reports whether state is that of a chain that takes PQ transactions only.
func PQChain(state PQState) bool { return len(state.GetCode(PQRegistry)) > 0 }

// PQAddress returns the address of the account created for key, an encoded ML-DSA-44 public key.
func PQAddress(key []byte) common.Address {
	return common.BytesToAddress(crypto.Keccak256(pqAddressTag, []byte{pqAlgMLDSA44}, key))
}

// PQKeySlot returns the registry slot that binds account.
func PQKeySlot(account common.Address) common.Hash { return common.BytesToHash(account[:]) }

// PQGenesisKey returns the account that holds key in genesis: its address, which is the key's ID, and its code.
func PQGenesisKey(key []byte) (PQKeyID, []byte) {
	code := append([]byte{0}, key...)
	return common.BytesToAddress(crypto.Keccak256(code)), code
}

// PQKeyOf returns the ID of account's key in state, zero when it has none.
func PQKeyOf(state PQState, account common.Address) PQKeyID {
	return common.BytesToAddress(state.GetState(PQRegistry, PQKeySlot(account)).Bytes())
}

func loadPQKey(state PQState, id PQKeyID) (*mldsa44.PublicKey, error) {
	code := state.GetCode(id)
	if len(code) != 1+mldsa44.PublicKeySize {
		return nil, fmt.Errorf("PQ key %s has %d bytes", id, len(code))
	}
	key := new(mldsa44.PublicKey)
	if err := key.UnmarshalBinary(code[1:]); err != nil {
		return nil, fmt.Errorf("parse PQ key %s: %w", id, err)
	}
	return key, nil
}

// pqKeys loads PQ keys, keeping the most recently used parsed ones.
type pqKeys struct {
	shards [pqKeyShards]*lru.Cache[PQKeyID, *mldsa44.PublicKey]
}

func newPQKeys() *pqKeys {
	k := &pqKeys{}
	for i := range k.shards {
		shard, err := lru.New[PQKeyID, *mldsa44.PublicKey](maxParsedPQKeys / pqKeyShards)
		if err != nil {
			panic(err)
		}
		k.shards[i] = shard
	}
	return k
}

func (k *pqKeys) load(state PQState, id PQKeyID) (*mldsa44.PublicKey, error) {
	// An ID is a hash, so any of its bytes spreads the keys evenly.
	shard := k.shards[id[0]]
	if key, ok := shard.Get(id); ok {
		return key, nil
	}
	key, err := loadPQKey(state, id)
	if err == nil {
		shard.Add(id, key)
	}
	return key, err
}

// check checks the proof against the sender's key in state, whatever it was checked against before.
func (p *pqProof) check(state PQState, load func(PQState, PQKeyID) (*mldsa44.PublicKey, error), m *pqMetrics) {
	start := time.Now()
	p.checkedBy, p.valid = PQKeyOf(state, p.span.sender), false
	if p.checkedBy == (PQKeyID{}) {
		return
	}
	key, err := load(state, p.checkedBy)
	loaded := time.Now()
	m.keySeconds.Add(loaded.Sub(start).Seconds())
	if err != nil {
		return
	}
	p.valid = mldsa44.Verify(key, p.message[:], pqContext, p.sig)
	m.verifySeconds.Add(time.Since(loaded).Seconds())
	m.verified.Inc()
}

// CheckAuthorized reports whether tx is authorized on a chain for which PQChain is pqChain, when key is its
// sender's key in state. It is part of consensus: its answer depends only on its arguments, never on what an
// earlier check found.
//
// Concurrent calls must not share a sender.
func CheckAuthorized(tx EvmTx, pqChain bool, key PQKeyID, state PQState) error {
	if tx.pq == nil {
		if pqChain {
			return errPQRequired
		}
		return nil
	}
	if !pqChain || key == (PQKeyID{}) {
		return errPQNoKey
	}
	for _, proof := range tx.pq.proofs {
		if proof.checkedBy != key {
			proof.check(state, loadPQKey, pqRecheck)
		}
		if proof.valid {
			return nil
		}
	}
	return errPQSignature
}

// PQRegistryCode returns the registry's runtime code. It takes two calls and refuses all others:
//   - an ML-DSA-44 public key replaces the caller's key;
//   - 0x01 and an ML-DSA-44 public key create the account PQAddress names, with that key and the call's value.
//     It fails when the account already has a key.
func PQRegistryCode() []byte {
	const (
		size     = mldsa44.PublicKeySize
		initSize = 11 + size
		hashSize = 16 + 1 + size

		create, bind, store, fail = 19, 77, 80, 129
	)
	code := []byte{
		0x36, 0x61, size >> 8, size & 0xff, 0x14, 0x60, bind, 0x57, // if calldatasize == size goto bind
		0x36, 0x61, (1 + size) >> 8, (1 + size) & 0xff, 0x14, 0x60, create, 0x57, // if calldatasize == 1+size goto create
		0x60, fail, 0x56, // goto fail

		0x5b,                               // create:
		0x5f, 0x35, 0x5f, 0x1a, 0x60, 0x01, // require(calldata[0] == 1)
		0x14, 0x15, 0x60, fail, 0x57,
		0x6f, // mem[16:32] = pqAddressTag
	}
	code = append(code, pqAddressTag...)
	code = append(code,
		0x5f, 0x52,
		0x36, 0x5f, 0x60, 0x20, 0x37, // mem[32:] = calldata
		0x61, hashSize>>8, hashSize&0xff, 0x60, 0x10, 0x20, // account = uint160(keccak(mem[16:]))
		0x60, 0x60, 0x1b, 0x60, 0x60, 0x1c,
		0x80, 0x54, 0x60, fail, 0x57, // require(sload(account) == 0)
		0x60, 0x01, 0x60, store, 0x56, // offset = 1, goto store

		0x5b,       // bind:
		0x33, 0x5f, // account = caller, offset = 0

		0x5b, // store:
		// mem[21:32] = init code that returns what follows it, and the stored code's leading zero byte
		0x6a, 0x61, (1+size)>>8, (1+size)&0xff, 0x80, 0x60, 0x0a, 0x5f, 0x39, 0x5f, 0xf3, 0x00, 0x5f, 0x52,
		0x61, size>>8, size&0xff, 0x90, 0x60, 0x20, 0x37, // mem[32:] = calldata[offset:]
		0x61, initSize>>8, initSize&0xff, 0x60, 21, 0x5f, 0xf0, // key = create(0, 21, initSize)
		0x80, 0x15, 0x60, fail, 0x57, // require(key != 0)
		0x81, 0x55, // sstore(account, key)
		0x5f, 0x5f, 0x5f, 0x5f, 0x34, 0x85, 0x5a, 0xf1, // require(account.call{value: callvalue}())
		0x15, 0x60, fail, 0x57, 0x00,

		0x5b, 0x5f, 0x5f, 0xfd, // fail: revert
	)
	return code
}
