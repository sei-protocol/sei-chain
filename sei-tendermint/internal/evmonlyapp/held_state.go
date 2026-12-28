package evmonlyapp

import (
	"sync"

	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

// heldStates are the committed EVM states held open for reading at their heights, each shared by
// every holder of its height and closed when the last hold ends. The zero value holds none.
type heldStates struct {
	mu       sync.Mutex
	byHeight map[int64]*heldState
}

// heldState is a held state's view and the number of holds on it.
type heldState struct {
	view  gigatypes.StateView
	holds int
}

// hold takes ownership of view and holds its state until the returned release is called. It returns
// the state's height.
func (h *heldStates) hold(view gigatypes.StateView) (height int64, release func()) {
	height = view.GetBlockHeight()
	if h.add(height, view) {
		// Another hold already shares a view of this state.
		view.Close()
	}
	return height, sync.OnceFunc(func() { h.release(height) })
}

// add holds the state at height once more, keeping view as its view when none is held yet. It
// reports whether view went unused.
func (h *heldStates) add(height int64, view gigatypes.StateView) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if state, ok := h.byHeight[height]; ok {
		state.holds++
		return true
	}
	if h.byHeight == nil {
		h.byHeight = map[int64]*heldState{}
	}
	h.byHeight[height] = &heldState{view: view, holds: 1}
	return false
}

// open returns a view of the held state at height, which holds it until closed, and false when no
// state at height is held.
func (h *heldStates) open(height int64) (gigatypes.StateView, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	state, ok := h.byHeight[height]
	if !ok {
		return nil, false
	}
	state.holds++
	return &heldView{StateView: state.view, release: sync.OnceFunc(func() { h.release(height) })}, true
}

// release ends one hold of the state at height, closing its view once no hold remains.
func (h *heldStates) release(height int64) {
	h.mu.Lock()
	state := h.byHeight[height]
	state.holds--
	if state.holds > 0 {
		h.mu.Unlock()
		return
	}
	delete(h.byHeight, height)
	h.mu.Unlock()
	state.view.Close()
}

// heldView reads a held state, and ends its hold when closed rather than closing the shared view.
type heldView struct {
	gigatypes.StateView
	release func()
}

// Close ends this view's hold on the state.
func (v *heldView) Close() { v.release() }
