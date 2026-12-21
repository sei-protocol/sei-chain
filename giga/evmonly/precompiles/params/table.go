package params

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
)

// Kind is the unit a param's value is denominated in.
type Kind uint8

const (
	// KindDec is a decimal with 18 decimal places.
	KindDec Kind = iota + 1
	// KindDuration is a duration in nanoseconds.
	KindDuration
	// KindCoins is an amount of wei.
	KindCoins
	// KindInt is an integer.
	KindInt
	// KindBool is a boolean, 1 for true and 0 for false.
	KindBool
	// KindAddress is an account address.
	KindAddress
)

// valueKind is how a param's value is stored and ABI-encoded: its unit,
// Solidity type and width.
type valueKind struct {
	kind    Kind
	solType string
	bits    int
}

var (
	decKind      = valueKind{kind: KindDec, solType: "uint256", bits: 256}
	durationKind = valueKind{kind: KindDuration, solType: "uint64", bits: 64}
	coinsKind    = valueKind{kind: KindCoins, solType: "uint256", bits: 256}
	intKind      = valueKind{kind: KindInt, solType: "uint256", bits: 256}
	uint64Kind   = valueKind{kind: KindInt, solType: "uint64", bits: 64}
	uint32Kind   = valueKind{kind: KindInt, solType: "uint32", bits: 32}
	boolKind     = valueKind{kind: KindBool, solType: "bool", bits: 1}
	addressKind  = valueKind{kind: KindAddress, solType: "address", bits: 160}
)

// param is one declared param.
type param struct {
	// key is the V2 key for a scalar, or the V2 key, ".", and the field's
	// name for a field of a struct-valued V2 key.
	key  string
	kind valueKind
	at   member
	// least is the smallest value a param change may set, or nil for none.
	// Genesis may set a smaller one.
	least *big.Int
}

// values holds every param of one subspace, by flat key.
type values map[string]*big.Int

// subspace is one declared subspace, a struct of ParamsStorage.
type subspace struct {
	name   string
	slot   uint64
	params []param
	// check validates the subspace's params as a whole.
	check func(values) error
	// writtenBy is the key of a param genesis always writes nonzero, for a
	// subspace whose params a param change may change only once genesis has
	// written them, or "" for one a param change may write at any time.
	writtenBy string
}

// subspaces are the declared subspaces, in ParamsStorage order.
var subspaces = []*subspace{&govSubspace, &stakingSubspace, &evmSubspace, &distributionSubspace, &autobahnSubspace}

// Key is a declared param: its subspace, flat key, and the unit and Solidity
// type of its value.
type Key struct {
	Subspace string
	Key      string
	Kind     Kind
	SolType  string
}

// Keys returns the declared params in table order.
func Keys() []Key {
	var out []Key
	for _, ss := range subspaces {
		for _, p := range ss.params {
			out = append(out, Key{Subspace: ss.name, Key: p.key, Kind: p.kind.kind, SolType: p.kind.solType})
		}
	}
	return out
}

// lookupParam returns the declared param key of subspace name.
func lookupParam(name, key string) (*subspace, param, error) {
	ss, ok := lookupSubspace(name)
	if !ok {
		return nil, param{}, fmt.Errorf("%w: %.64q", errUnknownSubspace, name)
	}
	p, ok := ss.param(key)
	if !ok {
		return nil, param{}, fmt.Errorf("%w: %.64q/%.64q", errUnknownKey, name, key)
	}
	return ss, p, nil
}

func lookupSubspace(name string) (*subspace, bool) {
	for _, ss := range subspaces {
		if ss.name == name {
			return ss, true
		}
	}
	return nil, false
}

// mustParam returns the declared param key, panicking at package initialization
// when it is not in the table.
// written reports whether genesis has written ss's params, always true for a
// subspace without writtenBy.
func (ss *subspace) written(s wordReader) bool {
	return ss.writtenBy == "" || ss.get(s, ss.mustParam(ss.writtenBy)).Sign() != 0
}

func (ss *subspace) mustParam(key string) param {
	p, ok := ss.param(key)
	if !ok {
		panic(fmt.Sprintf("params: %s/%s is not declared", ss.name, key))
	}
	return p
}

func (ss *subspace) param(key string) (param, bool) {
	for _, p := range ss.params {
		if p.key == key {
			return p, true
		}
	}
	return param{}, false
}

func (ss *subspace) slotOf(p param) common.Hash {
	return solstorage.Offset(solstorage.Slot(ss.slot), p.at.slot)
}

// get reads p's value from the bytes of its slot its Solidity type occupies.
func (ss *subspace) get(s wordReader, p param) *big.Int {
	w := s.Word(ss.slotOf(p))
	return new(big.Int).SetBytes(p.bytesOf(w[:]))
}

// set stores v, which validate has checked fits p's kind, leaving the rest of
// p's slot unchanged.
func (ss *subspace) set(s solstorage.Store, p param, v *big.Int) {
	slot := ss.slotOf(p)
	w := s.Word(slot)
	v.FillBytes(p.bytesOf(w[:]))
	s.SetWord(slot, w)
}

// decode decodes a value for p, the 32-byte abi.encode of its Solidity type,
// requiring it to fit that type and to be at least p's least value.
func (p param) decode(value []byte) (*big.Int, error) {
	if len(value) != common.HashLength {
		return nil, fmt.Errorf("%w: %d bytes, want %d", errInvalidValue, len(value), common.HashLength)
	}
	v := new(big.Int).SetBytes(value)
	if v.BitLen() > p.kind.bits {
		return nil, fmt.Errorf("%w: does not fit %s", errInvalidValue, p.kind.solType)
	}
	if p.least != nil && v.Cmp(p.least) < 0 {
		return nil, fmt.Errorf("%w: must be at least %s", errInvalidValue, p.least)
	}
	return v, nil
}

// bytesOf returns the bytes of word that p occupies.
func (p param) bytesOf(word []byte) []byte {
	end := len(word) - p.at.offset
	// A bool's one bit takes a whole byte.
	return word[end-(p.kind.bits+7)/8 : end]
}

// validate checks that v holds every param of ss, each fitting its kind, and
// that the subspace as a whole is valid. Every write of a subspace's params is
// checked here first; a param change is also checked by param.decode.
func (ss *subspace) validate(v values) error {
	for _, p := range ss.params {
		x, ok := v[p.key]
		if !ok || x == nil {
			return fmt.Errorf("%w: %s has no value", errInvalidValue, p.key)
		}
		if x.Sign() < 0 || x.BitLen() > p.kind.bits {
			return fmt.Errorf("%w: %s does not fit %s", errInvalidValue, p.key, p.kind.solType)
		}
	}
	return ss.check(v)
}

// read returns every param of the subspace.
func (ss *subspace) read(s wordReader) values {
	out := make(values, len(ss.params))
	for _, p := range ss.params {
		out[p.key] = ss.get(s, p)
	}
	return out
}

func newStore(state precompiles.State) solstorage.Store {
	return solstorage.Store{State: state, Address: Address}
}

// StorageReader reads contract storage. A precompiles.State is one.
type StorageReader interface {
	GetState(common.Address, common.Hash) common.Hash
}

// wordReader reads the params precompile's storage words. A solstorage.Store
// is one.
type wordReader interface {
	Word(slot common.Hash) common.Hash
}

// storageWords reads the params precompile's storage words from a StorageReader.
type storageWords struct {
	state StorageReader
}

func (w storageWords) Word(slot common.Hash) common.Hash {
	return w.state.GetState(Address, slot)
}
