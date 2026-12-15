package producer

import "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

// refCountMap is a map that holds a value for a key exactly while the key is referenced.
type refCountMap[K comparable, V any] struct {
	entries map[K]*refCounted[V]
}

type refCounted[V any] struct {
	refs  int
	value V
}

// newRefCountMap returns an empty refCountMap.
func newRefCountMap[K comparable, V any]() refCountMap[K, V] {
	return refCountMap[K, V]{entries: map[K]*refCounted[V]{}}
}

// get returns k's value, or None when k is not referenced.
func (m refCountMap[K, V]) get(k K) utils.Option[*V] {
	e, ok := m.entries[k]
	if !ok {
		return utils.None[*V]()
	}
	return utils.Some(&e.value)
}

// addRef takes a reference to k and returns its value, which is the zero value if k was not
// referenced.
func (m refCountMap[K, V]) addRef(k K) *V {
	e, ok := m.entries[k]
	if !ok {
		e = &refCounted[V]{}
		m.entries[k] = e
	}
	e.refs++
	return &e.value
}

// remRef releases a reference addRef took to k, dropping k's value with its last reference.
func (m refCountMap[K, V]) remRef(k K) {
	e, ok := m.entries[k]
	if !ok {
		panic("remRef of an unreferenced key")
	}
	e.refs--
	if e.refs == 0 {
		delete(m.entries, k)
	}
}
