package evm

import (
	"errors"
	"fmt"
	"time"

	"github.com/cloudflare/circl/sign"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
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
	// maxParsedPQKeys bounds the parsed keys a Signer keeps, each about 22 KB for ML-DSA-44 and 39 KB for ML-DSA-65.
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

// PQAddress returns the address of the account created for key, an encoded public key.
func PQAddress(key []byte) (common.Address, error) {
	scheme, err := pqsig.OfKey(key)
	if err != nil {
		return common.Address{}, err
	}
	return common.BytesToAddress(crypto.Keccak256(pqAddressTag, []byte{scheme.ID}, key)), nil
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

func loadPQKey(state PQState, id PQKeyID) (sign.PublicKey, error) {
	code := state.GetCode(id)
	if len(code) == 0 {
		return nil, fmt.Errorf("no PQ key %s", id)
	}
	scheme, err := pqsig.OfKey(code[1:])
	if err != nil {
		return nil, fmt.Errorf("PQ key %s: %w", id, err)
	}
	key, err := scheme.UnmarshalBinaryPublicKey(code[1:])
	if err != nil {
		return nil, fmt.Errorf("parse PQ key %s: %w", id, err)
	}
	return key, nil
}

// pqKeys loads PQ keys, keeping the most recently used parsed ones.
type pqKeys struct {
	shards [pqKeyShards]*lru.Cache[PQKeyID, sign.PublicKey]
}

func newPQKeys() *pqKeys {
	k := &pqKeys{}
	for i := range k.shards {
		shard, err := lru.New[PQKeyID, sign.PublicKey](maxParsedPQKeys / pqKeyShards)
		if err != nil {
			panic(err)
		}
		k.shards[i] = shard
	}
	return k
}

func (k *pqKeys) load(state PQState, id PQKeyID) (sign.PublicKey, error) {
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
func (p *pqProof) check(state PQState, load func(PQState, PQKeyID) (sign.PublicKey, error), m *pqMetrics) {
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
	p.valid = p.span.scheme.Verify(key, p.message[:], p.sig)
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
//   - an encoded public key of a pqsig scheme replaces the caller's key;
//   - a scheme's ID and a public key of the scheme create the account PQAddress names, with that key and the
//     call's value. It fails when the account already has a key.
func PQRegistryCode() []byte {
	const (
		initSize = 11 // of the init code that returns what follows it

		create, bind, store, fail = 39, 96, 99, 151
	)
	size44, size65 := pqsig.MLDSA44.PublicKeySize(), pqsig.MLDSA65.PublicKeySize()
	var code []byte
	jumpIfCalldataSize := func(size int, label byte) {
		code = append(code, 0x36, 0x61, byte(size>>8), byte(size), 0x14, 0x60, label, 0x57) //nolint:gosec // two bytes.
	}
	jumpIfCalldataSize(size44, bind)
	jumpIfCalldataSize(size65, bind)
	for _, scheme := range pqsig.Schemes {
		// The ID, under what the jump takes.
		code = append(code, 0x60, scheme.ID)
		jumpIfCalldataSize(1+scheme.PublicKeySize(), create)
	}
	code = append(code,
		0x60, fail, 0x56, // goto fail
	)
	code = append(code,
		0x5b,                         // create: the stack holds the ID
		0x5f, 0x35, 0x5f, 0x1a, 0x14, // require(calldata[0] == ID)
		0x15, 0x60, fail, 0x57,
		0x6f, // mem[16:32] = pqAddressTag
	)
	code = append(code, pqAddressTag...)
	code = append(code,
		0x5f, 0x52,
		0x36, 0x5f, 0x60, 0x20, 0x37, // mem[32:] = calldata
		0x36, 0x60, 0x10, 0x01, 0x60, 0x10, 0x20, // account = uint160(keccak(mem[16:]))
		0x60, 0x60, 0x1b, 0x60, 0x60, 0x1c,
		0x80, 0x54, 0x60, fail, 0x57, // require(sload(account) == 0)
		0x60, 0x01, 0x60, store, 0x56, // offset = 1, goto store
	)
	code = append(code,
		0x5b,       // bind:
		0x33, 0x5f, // account = caller, offset = 0

		0x5b, // store:
		// mem[20:32] = init code, and the stored code's leading zero byte
		0x6b, 0x60, initSize, 0x38, 0x03, 0x80, 0x60, initSize, 0x5f, 0x39, 0x5f, 0xf3, 0x00, 0x5f, 0x52,
		0x80, 0x36, 0x03, 0x90, 0x81, 0x90, 0x60, 0x20, 0x37, // size = calldatasize - offset, mem[32:] = calldata[offset:]
		0x60, initSize+1, 0x01, 0x60, 20, 0x5f, 0xf0, // key = create(0, 20, initSize+1+size)
		0x80, 0x15, 0x60, fail, 0x57, // require(key != 0)
		0x81, 0x55, // sstore(account, key)
		0x5f, 0x5f, 0x5f, 0x5f, 0x34, 0x85, 0x5a, 0xf1, // require(account.call{value: callvalue}())
		0x15, 0x60, fail, 0x57, 0x00,

		0x5b, 0x5f, 0x5f, 0xfd, // fail: revert
	)
	return code
}
