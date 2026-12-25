package evm

import (
	"errors"
	"fmt"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	lru "github.com/hashicorp/golang-lru/v2"
)

// PQRegistry is the genesis contract that binds accounts to PQ keys. PQ transactions are valid on a chain
// whose genesis holds PQRegistryCode there.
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
	errPQNoKey     = errors.New("the sender has no PQ key")
	errPQSignature = errors.New("invalid PQ signature")
	errPQRequired  = errors.New("the account has a PQ key, so its ECDSA signatures are not valid")
)

// PQState reads the state PQ keys live in.
type PQState interface {
	GetState(address common.Address, slot common.Hash) common.Hash
	GetCode(address common.Address) []byte
}

// PQKeyOf returns the ID of account's key in state, zero when it has none.
func PQKeyOf(state PQState, account common.Address) PQKeyID {
	return common.BytesToAddress(state.GetState(PQRegistry, common.BytesToHash(account[:])).Bytes())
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

// CheckAuthorized reports whether tx is authorized when key is its sender's key in state. It is part of
// consensus: its answer depends only on tx and state, never on what an earlier check found.
//
// Concurrent calls must not share a sender.
func CheckAuthorized(tx EvmTx, key PQKeyID, state PQState) error {
	if tx.pq == nil {
		if key != (PQKeyID{}) {
			return errPQRequired
		}
		return checkDelegations(tx.tx, state)
	}
	if key == (PQKeyID{}) {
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

// checkDelegations refuses an EIP-7702 transaction that delegates an account with a PQ key, since the
// delegation is signed with ECDSA.
func checkDelegations(tx *ethtypes.Transaction, state PQState) error {
	for _, auth := range tx.SetCodeAuthorizations() {
		authority, err := auth.Authority()
		if err == nil && PQKeyOf(state, authority) != (PQKeyID{}) {
			return fmt.Errorf("delegation of %s: %w", authority, errPQRequired)
		}
	}
	return nil
}

// PQRegistryCode returns the registry's runtime code. Called with an ML-DSA-44 public key as its whole input,
// it stores the key and binds the caller to it, replacing any earlier key.
func PQRegistryCode() []byte {
	const (
		size     = mldsa44.PublicKeySize
		initSize = 11 + size
	)
	return []byte{
		0x36, 0x61, size >> 8, size & 0xff, 0x14, 0x60, 0x0b, 0x57, 0x5f, 0x5f, 0xfd, // require(calldatasize == size)
		0x5b,
		// mem[21:32] = init code that returns what follows it, and the stored code's leading zero byte
		0x6a, 0x61, (1 + size) >> 8, (1 + size) & 0xff, 0x80, 0x60, 0x0a, 0x5f, 0x39, 0x5f, 0xf3, 0x00, 0x5f, 0x52,
		0x36, 0x5f, 0x60, 0x20, 0x37, // mem[32:] = calldata
		0x61, initSize >> 8, initSize & 0xff, 0x60, 21, 0x5f, 0xf0, // key = create(0, 21, initSize)
		0x80, 0x60, 0x2d, 0x57, 0x5f, 0x5f, 0xfd, // require(key != 0)
		0x5b, 0x33, 0x55, 0x00, // sstore(caller, key)
	}
}
