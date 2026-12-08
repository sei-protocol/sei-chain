// Package benchscope is a measurement-only timestamp sink for the
// gas-repricing P-256 scope study (cross-cutting/supplementary
// experiments/p256, follow-up). The bench endpoint arms a sink for one
// execution; code on the precompile path stamps fixed slots; the endpoint
// reads the slots after the call. When no sink is armed (always, outside a
// bench request) a stamp is one atomic load and a nil check. Stamps never
// allocate, format, log or lock.
package benchscope

import (
	"sync/atomic"
	"time"
)

// Slots of one execution.
const (
	PEntry = iota // DynamicGasPrecompile.RunAndCalculateGas entry (complete P256 entry)
	PExit         // its exit (deferred; error exits included)
	VEntry        // p256.Verify entry (production verifier boundary)
	VExit         // its exit (deferred)
	NumSlots
)

// Sink receives the stamps of one execution. Level 1 records P only, level 2
// records P and V (nested); the two are run as separate variants so an
// observer effect of the inner pair shows.
type Sink struct {
	Level int
	T     [NumSlots]time.Time
	N     [NumSlots]int32 // how many times the slot was stamped (must be 1)
}

var active atomic.Pointer[Sink]

// Arm installs s for the calling goroutine's next execution (one outstanding
// bench request at a time; the endpoint serializes).
func Arm(s *Sink) { active.Store(s) }

// Disarm removes the sink and returns it.
func Disarm() *Sink { return active.Swap(nil) }

// Stamp records time.Now() in slot i when a sink is armed and the slot's
// level is enabled.
func Stamp(i int) {
	s := active.Load()
	if s == nil {
		return
	}
	if i >= VEntry && s.Level < 2 {
		return
	}
	s.T[i] = time.Now()
	s.N[i]++
}
