package producer

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestRefCountMap_KeepsAValueWhileReferenced(t *testing.T) {
	m := newRefCountMap[string, int]()
	require.False(t, m.get("k").IsPresent())

	*m.addRef("k") = 7
	require.Equal(t, 7, *m.addRef("k"))
	m.remRef("k")
	v, ok := m.get("k").Get()
	require.True(t, ok)
	require.Equal(t, 7, *v)

	m.remRef("k")
	require.False(t, m.get("k").IsPresent())
	require.Equal(t, 0, *m.addRef("k"))
}

func TestRefCountMap_PanicsOnAnUnreferencedRemRef(t *testing.T) {
	m := newRefCountMap[string, int]()
	require.Panics(t, func() { m.remRef("k") })
}
