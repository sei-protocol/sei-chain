package execution

import (
	"testing"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestExecutedBlocks(t *testing.T) {
	var empty executedBlocks
	require.Equal(t, executedBlock{}, empty.latest())
	_, ok := empty.get(0)
	require.False(t, ok)

	w := newExecutedBlocks(executedBlock{height: 10})
	for n := atypes.RoadHeight(11); n <= 10+executedBlocksWindow; n++ {
		w = w.push(executedBlock{height: n, gasUsed: uint64(n) * 1000})
	}
	require.Equal(t, executedBlock{height: 10 + executedBlocksWindow, gasUsed: (10 + executedBlocksWindow) * 1000}, w.latest())
	// Block 10 was the oldest of executedBlocksWindow+1 blocks and is evicted.
	_, ok = w.get(10)
	require.False(t, ok)
	got, ok := w.get(11)
	require.True(t, ok)
	require.Equal(t, executedBlock{height: 11, gasUsed: 11_000}, got)
	_, ok = w.get(11 + executedBlocksWindow)
	require.False(t, ok)
}
