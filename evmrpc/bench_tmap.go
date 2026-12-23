package evmrpc

// bench_tmap.go — TSTORE map-creation mode of debug_benchProgram (gas-repricing,
// cross-cutting/supplementary experiments/tstore-map-creation): times the
// complete production DBImpl.SetTransientState call that OpTstore makes
// (through the vm.StateDB interface, by-value address / key / value), once per
// fresh transaction-mode DBImpl, with or without an existing transient map for
// the target account. Production state code is untouched; the state package
// only gains read-only inspectors (x/evm/state/bench_journal.go).
//
//	arm "create": untimed seed SetTransientState(other,  seedSlot, seedVal) — the target has no map
//	arm "exist":  untimed seed SetTransientState(target, seedSlot, seedVal) — the target's map holds one slot
//	timed, both:  SetTransientState(target, key, val) on each of q fixtures, one clock around the q calls
//
// Both arms start with one outer-map entry, one inner slot and a one-entry
// journal; the key is absent and the value nonzero in both; "create" also
// allocates the target's map and registers it in the outer map. The journal
// of a seeded fixture holds NewDBImpl's initial-snapshot watermark and the
// seed entry (length 2) in both arms.
//
// Lifecycle. The endpoint calls an arm's builder once per round, outside the
// clock, and runs the returned body exactly once (itersA = itersB = subBatches
// = 1 is enforced). The builder derives the round's inputs from (seed, round)
// — identical for the two arms of a round, different between rounds — builds
// q fresh fixtures through api.build (fresh cache context of the latest state,
// deliver-transaction DBImpl, discarded), seeds and pre-checks each, and
// returns the loop. A body invoked twice writes nothing and is counted
// (Exhausted). After the timed batch — outside the clock — the batch's GC
// cycle count is closed, and at the arm's next build (or the request's
// release) every fixture of the batch is post-checked: final value, seed slot
// preserved, journal one entry longer with a transient-storage entry for (target, key)
// and a zero previous value, outer-map size 2 (create) or 1 (exist). A
// request-level untimed copy per arm checks RevertToSnapshot. Nothing is
// committed: Finalize is never called and every cache context is dropped.

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/sei-protocol/sei-chain/x/evm/state"
)

const (
	benchTmapMaxQ        = 256
	benchTmapMaxFailures = 16
	// journal of a seeded fixture: NewDBImpl's initial-snapshot watermark and the seed write
	benchTmapJournal0 = 2
)

type BenchTmap struct {
	ArmA string `json:"armA"` // "create" | "exist"
	ArmB string `json:"armB"`
	Q    int    `json:"q"`    // fresh fixtures (= timed calls) per batch
	Seed uint64 `json:"seed"` // inputs of round r derive from (seed, r)
}

type BenchTmapRound struct {
	Round    int            `json:"round"`
	Target   common.Address `json:"target"`
	Other    common.Address `json:"other"`
	Key      common.Hash    `json:"key"`
	Val      common.Hash    `json:"val"`
	SeedSlot common.Hash    `json:"seedSlot"`
	GCA      uint64         `json:"gcA"` // GC cycles completed between the end of the arm's build and the end of its timed batch
	GCB      uint64         `json:"gcB"`
	OKA      bool           `json:"okA"` // every fixture of the batch passed the pre- and post-checks
	OKB      bool           `json:"okB"`
}

type BenchTmapInfo struct {
	ArmA          string           `json:"armA"`
	ArmB          string           `json:"armB"`
	Q             int              `json:"q"`
	Seed          uint64           `json:"seed"`
	BatchesA      int              `json:"batchesA"`
	BatchesB      int              `json:"batchesB"`
	WrittenA      int              `json:"writtenA"` // fixtures whose post-check found exactly the one timed write
	WrittenB      int              `json:"writtenB"`
	ExhaustedA    int              `json:"exhaustedA"`
	ExhaustedB    int              `json:"exhaustedB"`
	JournalLen0   int              `json:"journalLen0"`   // per fixture before the timed write (both arms; -1 = fixtures disagree)
	JournalSpare0 int              `json:"journalSpare0"` // cap − len of the journal before the timed write (both arms; -1 = fixtures disagree)
	OuterMaps0    int              `json:"outerMaps0"`    // per-account transient maps before the timed write (both arms; -1 = fixtures disagree)
	Rollback      string           `json:"rollback"`      // "" = RevertToSnapshot restored both arms' untimed copies
	Failures      []string         `json:"failures,omitempty"`
	FailureCount  int              `json:"failureCount"`
	Rounds        []BenchTmapRound `json:"rounds"`
	Height        int64            `json:"height"`
	CodeMemo      bool             `json:"codeMemo"`
}

type tmTuple struct {
	target, other      common.Address
	key, val, seedSlot common.Hash
	seedVal            common.Hash
}

func tmSplitmix(x *uint64) uint64 {
	*x += 0x9e3779b97f4a7c15
	z := *x
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func tmFill(x *uint64, b []byte) {
	for i := 0; i < len(b); i += 8 {
		v := tmSplitmix(x)
		for j := 0; j < 8 && i+j < len(b); j++ {
			b[i+j] = byte(v >> (8 * j))
		}
	}
}

// tmTupleFor derives the inputs of one round: pseudo-random target, other
// account, key, nonzero value, seed slot (≠ key) and nonzero seed value.
func tmTupleFor(seed uint64, round int) tmTuple {
	x := seed ^ (uint64(round)+1)*0xd6e8feb86659fd93
	var t tmTuple
	tmFill(&x, t.target[:])
	tmFill(&x, t.other[:])
	tmFill(&x, t.key[:])
	tmFill(&x, t.val[:])
	tmFill(&x, t.seedSlot[:])
	tmFill(&x, t.seedVal[:])
	t.val[31] |= 1
	t.seedVal[31] |= 1
	if t.other == t.target {
		t.other[0] ^= 0x80
	}
	if t.seedSlot == t.key {
		t.seedSlot[0] ^= 0x80
	}
	return t
}

type tmArm struct {
	kind      string
	letter    string
	batches   int
	written   int
	exhausted int
	cur       []*state.DBImpl
	curTuple  tmTuple
	curRound  int
	curOK     bool
	gc0       uint64
	pending   bool
}

type tmRun struct {
	api    *BenchAPI
	o      benchExecOpts
	req    *BenchTmap
	info   *BenchTmapInfo
	a, b   *tmArm
	first  bool
	height int64
}

func (r *tmRun) fail(format string, args ...interface{}) {
	r.info.FailureCount++
	if len(r.info.Failures) < benchTmapMaxFailures {
		r.info.Failures = append(r.info.Failures, fmt.Sprintf(format, args...))
	}
}

func (r *tmRun) round(i int, t tmTuple) *BenchTmapRound {
	for len(r.info.Rounds) <= i {
		n := len(r.info.Rounds)
		r.info.Rounds = append(r.info.Rounds, BenchTmapRound{Round: n})
	}
	rd := &r.info.Rounds[i]
	rd.Target, rd.Other, rd.Key, rd.Val, rd.SeedSlot = t.target, t.other, t.key, t.val, t.seedSlot
	return rd
}

// seedFixture builds one fresh deliver-transaction DBImpl and applies the arm's untimed seed write.
func (r *tmRun) seedFixture(kind string, t tmTuple) (*state.DBImpl, error) {
	b, err := r.api.build(nil, nil, r.o)
	if err != nil {
		return nil, err
	}
	if r.height == 0 {
		r.height, r.info.Height, r.info.CodeMemo = b.height, b.height, b.codeMemo
	}
	switch kind {
	case "create":
		b.db.SetTransientState(t.other, t.seedSlot, t.seedVal)
	case "exist":
		b.db.SetTransientState(t.target, t.seedSlot, t.seedVal)
	}
	return b.db, nil
}

// pre checks a seeded fixture before its timed write. Returns "" when it is as the arm requires.
func (r *tmRun) pre(kind string, db *state.DBImpl, t tmTuple) string {
	n, present := db.BenchTransientOccupancy(t.target)
	if kind == "create" && present {
		return fmt.Sprintf("create: target map already present (%d slots)", n)
	}
	if kind == "exist" && (!present || n != 1) {
		return fmt.Sprintf("exist: target map present=%v slots=%d, want one slot", present, n)
	}
	if _, has := db.BenchTransientSlot(t.target, t.key); has {
		return "key already present"
	}
	jl, spare, outer := db.BenchJournalLen(), db.BenchJournalCap()-db.BenchJournalLen(), db.BenchTransientAccounts()
	if r.first {
		r.first = false
		r.info.JournalLen0, r.info.JournalSpare0, r.info.OuterMaps0 = jl, spare, outer
	} else {
		if jl != r.info.JournalLen0 {
			r.info.JournalLen0 = -1
		}
		if spare != r.info.JournalSpare0 {
			r.info.JournalSpare0 = -1
		}
		if outer != r.info.OuterMaps0 {
			r.info.OuterMaps0 = -1
		}
	}
	if jl != benchTmapJournal0 || outer != 1 {
		return fmt.Sprintf("journal length %d, outer maps %d before the write, want %d and 1", jl, outer, benchTmapJournal0)
	}
	return ""
}

// post checks a fixture after exactly one timed write.
func (r *tmRun) post(kind string, db *state.DBImpl, t tmTuple) string {
	if got := db.GetTransientState(t.target, t.key); got != t.val {
		return fmt.Sprintf("final value %s want %s", got.Hex(), t.val.Hex())
	}
	seedAcct := t.other
	wantOuter, wantSlots := 2, 1
	if kind == "exist" {
		seedAcct = t.target
		wantOuter, wantSlots = 1, 2
	}
	if got, has := db.BenchTransientSlot(seedAcct, t.seedSlot); !has || got != t.seedVal {
		return fmt.Sprintf("seed slot present=%v value %s", has, got.Hex())
	}
	if n, present := db.BenchTransientOccupancy(t.target); !present || n != wantSlots {
		return fmt.Sprintf("target map present=%v slots=%d want %d", present, n, wantSlots)
	}
	if got := db.BenchTransientAccounts(); got != wantOuter {
		return fmt.Sprintf("outer maps %d want %d", got, wantOuter)
	}
	if got := db.BenchJournalLen(); got != benchTmapJournal0+1 {
		return fmt.Sprintf("journal length %d want %d", got, benchTmapJournal0+1)
	}
	acct, key, prev, ok := db.BenchLastTransientChange()
	if !ok || acct != t.target || key != t.key || prev != (common.Hash{}) {
		return fmt.Sprintf("last journal entry transient=%v account=%s key=%s prev=%s", ok, acct.Hex(), key.Hex(), prev.Hex())
	}
	return ""
}

// rollback checks, on an untimed copy, that RevertToSnapshot undoes the write of the arm.
func (r *tmRun) rollback(kind string, t tmTuple) string {
	db, err := r.seedFixture(kind, t)
	if err != nil {
		return err.Error()
	}
	if msg := r.pre(kind, db, t); msg != "" {
		return "pre: " + msg
	}
	rev := db.Snapshot()
	var sdb vm.StateDB = db
	sdb.SetTransientState(t.target, t.key, t.val)
	if got := db.GetTransientState(t.target, t.key); got != t.val {
		return "write not visible before the revert"
	}
	if acct, key, prev, ok := db.BenchLastTransientChange(); !ok || acct != t.target || key != t.key || prev != (common.Hash{}) {
		return "journal entry of the write is not (target, key, zero)"
	}
	db.RevertToSnapshot(rev)
	if _, has := db.BenchTransientSlot(t.target, t.key); has {
		return "key still present after the revert"
	}
	n, present := db.BenchTransientOccupancy(t.target)
	seedAcct := t.other
	if kind == "create" {
		if present {
			return fmt.Sprintf("create: target map survives the revert (%d slots)", n)
		}
	} else {
		seedAcct = t.target
		if !present || n != 1 {
			return fmt.Sprintf("exist: target map present=%v slots=%d after the revert", present, n)
		}
	}
	if got, has := db.BenchTransientSlot(seedAcct, t.seedSlot); !has || got != t.seedVal {
		return "seed slot not preserved by the revert"
	}
	if got := db.BenchTransientAccounts(); got != 1 {
		return fmt.Sprintf("outer maps %d after the revert, want 1", got)
	}
	if got := db.BenchJournalLen(); got != benchTmapJournal0 {
		return fmt.Sprintf("journal length %d after the revert, want %d", got, benchTmapJournal0)
	}
	return ""
}

// settle post-checks the arm's last batch and drops its fixtures.
func (r *tmRun) settle(a *tmArm) {
	if a.cur == nil {
		return
	}
	ok := a.curOK
	for i, db := range a.cur {
		if msg := r.post(a.kind, db, a.curTuple); msg != "" {
			ok = false
			r.fail("round %d arm %s (%s) fixture %d post: %s", a.curRound, a.letter, a.kind, i, msg)
		} else {
			a.written++
		}
	}
	rd := r.round(a.curRound, a.curTuple)
	if a.letter == "A" {
		rd.OKA = ok
	} else {
		rd.OKB = ok
	}
	a.cur = nil
}

// closeGC records the GC cycles completed since the pending batch's build ended. Called right after a timed batch.
func (r *tmRun) closeGC() {
	for _, a := range []*tmArm{r.a, r.b} {
		if !a.pending {
			continue
		}
		a.pending = false
		d := benchGCCycles() - a.gc0
		rd := r.round(a.curRound, a.curTuple)
		if a.letter == "A" {
			rd.GCA = d
		} else {
			rd.GCB = d
		}
	}
}

func (r *tmRun) builder(a *tmArm) func() (func(), *vm.EVM, []byte, error) {
	return func() (func(), *vm.EVM, []byte, error) {
		r.settle(a)
		round := a.batches
		a.batches++
		t := tmTupleFor(r.req.Seed, round)
		r.round(round, t)
		q := r.req.Q
		fx := make([]vm.StateDB, q)
		dbs := make([]*state.DBImpl, q)
		ok := true
		for i := range fx {
			db, err := r.seedFixture(a.kind, t)
			if err != nil {
				return nil, nil, nil, err
			}
			if msg := r.pre(a.kind, db, t); msg != "" {
				ok = false
				r.fail("round %d arm %s (%s) fixture %d pre: %s", round, a.letter, a.kind, i, msg)
			}
			fx[i], dbs[i] = db, db
		}
		a.cur, a.curTuple, a.curRound, a.curOK = dbs, t, round, ok
		target, key, val := t.target, t.key, t.val
		used := false
		a.gc0, a.pending = benchGCCycles(), true
		return func() {
			if used {
				a.exhausted++
				return
			}
			used = true
			for i := range fx {
				fx[i].SetTransientState(target, key, val)
			}
		}, nil, nil, nil
	}
}

// benchTmapPrepare validates the request, runs the rollback checks on untimed
// copies and returns the two arm builders, the after-batch hook and the
// release that settles the last batches (also on errors).
func benchTmapPrepare(api *BenchAPI, req *BenchTmap, o benchExecOpts) (*BenchTmapInfo, func() (func(), *vm.EVM, []byte, error), func() (func(), *vm.EVM, []byte, error), func(), func(), error) {
	info := &BenchTmapInfo{ArmA: req.ArmA, ArmB: req.ArmB, Q: req.Q, Seed: req.Seed}
	nop := func() {}
	for _, k := range []string{req.ArmA, req.ArmB} {
		if k != "create" && k != "exist" {
			return info, nil, nil, nop, nop, fmt.Errorf("arm kind %q: want create or exist", k)
		}
	}
	if req.Q < 1 || req.Q > benchTmapMaxQ {
		return info, nil, nil, nop, nop, fmt.Errorf("q must be in 1..%d", benchTmapMaxQ)
	}
	if !o.txMode {
		return info, nil, nil, nop, nop, errors.New("tmap mode needs txMode (deliver-transaction DBImpl)")
	}
	r := &tmRun{api: api, o: o, req: req, info: info, first: true,
		a: &tmArm{kind: req.ArmA, letter: "A"}, b: &tmArm{kind: req.ArmB, letter: "B"}}
	// rollback on untimed copies, with inputs no round uses (round index -1)
	t := tmTupleFor(req.Seed, -1)
	for _, k := range []string{"create", "exist"} {
		if msg := r.rollback(k, t); msg != "" {
			info.Rollback += k + ": " + msg + "; "
		}
	}
	release := func() {
		r.closeGC()
		r.settle(r.a)
		r.settle(r.b)
		info.BatchesA, info.BatchesB = r.a.batches, r.b.batches
		info.WrittenA, info.WrittenB = r.a.written, r.b.written
		info.ExhaustedA, info.ExhaustedB = r.a.exhausted, r.b.exhausted
	}
	return info, r.builder(r.a), r.builder(r.b), r.closeGC, release, nil
}
