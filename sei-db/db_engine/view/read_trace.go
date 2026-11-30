package view

// read_trace.go — an experiment-only, key-filtered trace of point reads through the view manager,
// written for the gas-repricing SLOAD cache-miss pilot (opcodes/sload/PLAN.md §8). It attributes
// each read of a listed key to the layer that answered it:
//
//	versioned   the shard's unflushed MVCC data (a value or a tombstone written at a version not yet
//	            flushed to the engine)
//	pending     a staged fold awaited
//	cache       the shard's read-through cache held the value
//	negative    the read-through cache held "known absent"
//	scheduled   a read-cache miss: this reader scheduled the engine read on the read pool and waited
//	coalesced   a read-cache miss: another reader's engine read of the same key was in flight; joined
//
// and, at level 2, carries the engine's own statistics for the scheduled reads (types.ReadStats:
// block bytes, block bytes served from the block cache, block fetch time). The engine read then goes
// through TracedGet instead of Get, which the caller must label as instrumented.
//
// Only one tracer can be armed at a time. While one is armed every shard.Get pays one atomic load and
// one map lookup of its key; when none is armed, one atomic load. Events are bounded (MaxEvents); past
// the bound they are counted as dropped, never blocked on. Attribution is by key: a read of a listed
// key from any goroutine in the armed window is recorded, so the consumer must check that each key
// saw the number of events it expected (the node keeps executing blocks while the trace is armed).

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
)

// ReadOutcome names the layer that answered a traced read.
type ReadOutcome uint8

const (
	ReadOutcomeUnknown   ReadOutcome = iota
	ReadVersionedHit                 // unflushed MVCC data held the key (value or tombstone)
	ReadVersionedPending             // a staged fold held the key; awaited
	ReadCacheHit                     // read-through cache: value available
	ReadCacheNegativeHit             // read-through cache: known absent
	ReadMissScheduled                // read-through cache miss; this reader scheduled the engine read
	ReadMissCoalesced                // read-through cache miss; joined an in-flight engine read
)

func (o ReadOutcome) String() string {
	switch o {
	case ReadVersionedHit:
		return "versioned"
	case ReadVersionedPending:
		return "pending"
	case ReadCacheHit:
		return "cache"
	case ReadCacheNegativeHit:
		return "negative"
	case ReadMissScheduled:
		return "scheduled"
	case ReadMissCoalesced:
		return "coalesced"
	default:
		return "unknown"
	}
}

// ReadEvent is one traced read of a listed key.
type ReadEvent struct {
	Key     string      // the engine key as read
	Manager string      // the view manager (account / code / storage / misc)
	Version uint64      // the manager version the read was made at
	Outcome ReadOutcome // the layer that answered
	Found   bool
	Len     int              // value length (0 when not found)
	Seq     uint64           // order among the tracer's events
	Start   time.Duration    // since arming, at shard.Get entry
	Total   time.Duration    // shard.Get entry to return (includes the wait below)
	Wait    time.Duration    // miss only: wait for the engine read, from scheduling to delivery
	DB      *types.ReadStats // level 2, scheduled misses only: the engine's own statistics
}

// ReadTraceConfig configures one armed tracer.
type ReadTraceConfig struct {
	// 1: classify only (engine reads go through Get, untouched). 2: scheduled misses go through
	// TracedGet and carry ReadStats.
	Level int
	// Upper bound on recorded events; further matches are counted in Dropped.
	MaxEvents int
}

// ReadTraceResult is what Disarm returns.
type ReadTraceResult struct {
	Events     []ReadEvent
	TotalReads int64 // every shard.Get while armed, listed keys or not: load context
	Matched    int64 // reads of listed keys, recorded or dropped
	Dropped    int64
	Armed      time.Duration
}

// ReadTracer is one armed trace.
type ReadTracer struct {
	level int
	max   int
	keys  map[string]struct{}
	t0    time.Time

	total   atomic.Int64
	matched atomic.Int64
	dropped atomic.Int64
	seq     atomic.Uint64

	mu     sync.Mutex
	events []ReadEvent
}

var activeReadTracer atomic.Pointer[ReadTracer]

// ErrReadTraceArmed is returned by ArmReadTrace while another tracer is armed.
var ErrReadTraceArmed = errors.New("a read tracer is already armed")

// ArmReadTrace installs a tracer for the listed engine keys. Disarm it with (*ReadTracer).Disarm.
func ArmReadTrace(keys [][]byte, cfg ReadTraceConfig) (*ReadTracer, error) {
	if cfg.Level < 1 {
		cfg.Level = 1
	}
	if cfg.MaxEvents <= 0 {
		cfg.MaxEvents = 4096
	}
	t := &ReadTracer{level: cfg.Level, max: cfg.MaxEvents, keys: make(map[string]struct{}, len(keys)), t0: time.Now()}
	for _, k := range keys {
		t.keys[string(k)] = struct{}{}
	}
	t.events = make([]ReadEvent, 0, min(cfg.MaxEvents, 4*len(keys)+16))
	if !activeReadTracer.CompareAndSwap(nil, t) {
		return nil, ErrReadTraceArmed
	}
	return t, nil
}

// Disarm removes the tracer and returns what it recorded. Idempotent after the first call only in
// the sense that a second call returns the same counters and no events.
func (t *ReadTracer) Disarm() ReadTraceResult {
	activeReadTracer.CompareAndSwap(t, nil)
	t.mu.Lock()
	ev := t.events
	t.events = nil
	t.mu.Unlock()
	return ReadTraceResult{Events: ev, TotalReads: t.total.Load(), Matched: t.matched.Load(),
		Dropped: t.dropped.Load(), Armed: time.Since(t.t0)}
}

// probe returns the event to fill for this read when a tracer is armed and the key is listed, else nil.
// Called at shard.Get entry.
func traceProbe(key []byte, manager string, version uint64) *ReadEvent {
	t := activeReadTracer.Load()
	if t == nil {
		return nil
	}
	t.total.Add(1)
	if _, ok := t.keys[string(key)]; !ok {
		return nil
	}
	t.matched.Add(1)
	return &ReadEvent{Key: string(key), Manager: manager, Version: version, Start: time.Since(t.t0)}
}

// traceLevel reports the armed tracer's level (0 when none).
func traceLevel() int {
	if t := activeReadTracer.Load(); t != nil {
		return t.level
	}
	return 0
}

// traceFinish records a filled probe. The tracer the probe belongs to is the armed one; a probe
// outliving its tracer (disarmed mid-read) is dropped.
func traceFinish(p *ReadEvent, found bool, n int) {
	if p == nil {
		return
	}
	t := activeReadTracer.Load()
	if t == nil {
		return
	}
	p.Found, p.Len = found, n
	p.Total = time.Since(t.t0) - p.Start
	p.Seq = t.seq.Add(1)
	t.mu.Lock()
	if len(t.events) < t.max {
		t.events = append(t.events, *p)
	} else {
		t.dropped.Add(1)
	}
	t.mu.Unlock()
}
