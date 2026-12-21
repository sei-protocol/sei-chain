package execution

import (
	"time"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

// executedBlocksWindow is the number of committed blocks executedBlocks retains.
const executedBlocksWindow = 128

// executedBlock is a block committed to the app, with the gas its transactions used and the
// timestamp it carries.
type executedBlock struct {
	height    atypes.RoadHeight
	gasUsed   uint64
	timestamp time.Time
}

// executedBlocks is an immutable window of the most recently committed blocks, consecutive by
// number and newest last. The zero value holds no blocks.
type executedBlocks struct {
	blocks []executedBlock
}

// newExecutedBlocks returns a window holding only b.
func newExecutedBlocks(b executedBlock) executedBlocks {
	return executedBlocks{blocks: []executedBlock{b}}
}

// push returns a copy of w with b appended, dropping the oldest block once the window exceeds
// executedBlocksWindow.
func (w executedBlocks) push(b executedBlock) executedBlocks {
	start := 0
	if len(w.blocks) >= executedBlocksWindow {
		start = len(w.blocks) - executedBlocksWindow + 1
	}
	blocks := make([]executedBlock, 0, len(w.blocks)-start+1)
	blocks = append(blocks, w.blocks[start:]...)
	return executedBlocks{blocks: append(blocks, b)}
}

// latest returns the newest block in the window, or the zero executedBlock if the window is empty.
func (w executedBlocks) latest() executedBlock {
	if len(w.blocks) == 0 {
		return executedBlock{}
	}
	return w.blocks[len(w.blocks)-1]
}

// get returns the block numbered n if the window still holds it.
func (w executedBlocks) get(n atypes.RoadHeight) (executedBlock, bool) {
	if len(w.blocks) == 0 {
		return executedBlock{}, false
	}
	first := w.blocks[0].height
	if n < first || n > w.latest().height {
		return executedBlock{}, false
	}
	return w.blocks[n-first], true
}
