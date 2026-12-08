package evmrpc

// bench_journal.go — journal-rollback mode of debug_benchProgram (gas-repricing,
// cross-cutting/supplementary experiments/journal-rollback). Each batch builds
// F fresh transaction-mode DBImpls on discarded cache contexts of the latest
// state, runs the cell's preparation below an outer Snapshot, performs N
// mutations through the public DBImpl methods (the journal entries), then —
// outside the clock — restores the context half of RevertToSnapshot
// (BenchRestoreContext) for every fixture and, inside the clock, runs the
// production journal walk to the outer watermark (BenchRevertJournal) on
// each fixture. Fixtures are never traversed twice. The timed value of a
// batch is the walk over F fixtures (the client divides by F); N = 0 is the
// empty-walk control (one watermark); the "timer" cell reads a field per
// fixture. validate: true runs an untimed pass that counts entries by type,
// checks the cell's observable state before and after the walk, and checks
// that an unmodified RevertToSnapshot on a second fixture restores the same
// state.

import (
	"errors"
	"fmt"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/sei-protocol/sei-chain/x/evm/state"
)

const benchJournalMaxN = 4096
const benchJournalMaxF = 64

type BenchJournal struct {
	Cell     string `json:"cell"`
	N        int    `json:"n"`
	F        int    `json:"f"`
	Validate bool   `json:"validate"`
	Code     int    `json:"code"` // code-cache cells: previous code length in bytes (0 = cell default)
}

type BenchJournalInfo struct {
	Cell      string         `json:"cell"`
	N         int            `json:"n"`
	F         int            `json:"f"`
	Entries   map[string]int `json:"entries"`   // journal inventory above the outer watermark after the mutations (first fixture)
	Made      int            `json:"made"`      // entries the mutations appended
	Reverted  int            `json:"reverted"`  // entries the timed walk reverted (watermark included), first fixture of the validation pass
	Depth     int            `json:"depth"`     // snapshotted contexts before the walk
	CheckPost string         `json:"checkPost"` // "" = ok
	CheckBack string         `json:"checkBack"` // after the split walk
	CheckFull string         `json:"checkFull"` // after an unmodified RevertToSnapshot on a second fixture
	Note      string         `json:"note"`
}

type jenv struct {
	one, two, three        common.Address
	addrs                  []common.Address
	keys                   []common.Hash
	pinSlot                common.Hash
	valA, valB, valC, zero common.Hash
	logs                   []*ethtypes.Log
	seedLog                *ethtypes.Log
	codeA, codeB           []byte
	surplus0               sdk.Int // surplus at the build snapshot (the funding below it is −2^210; checks are relative to it)
}

func jAddr(i int) common.Address {
	var a common.Address
	a[0] = 0x5e
	a[18] = byte(i >> 8)
	a[19] = byte(i)
	return a
}

func jHash(i int) common.Hash {
	var h common.Hash
	h[0] = 0x51
	h[30] = byte(i >> 8)
	h[31] = byte(i)
	return h
}

func newJenv(n int, codeLen int) *jenv {
	e := &jenv{one: jAddr(0xfff0), two: jAddr(0xfff1), three: jAddr(0xfff2), pinSlot: jHash(0xfff0),
		valA: common.HexToHash("0x0a"), valB: common.HexToHash("0x0b"), valC: common.HexToHash("0x0c")}
	e.addrs = make([]common.Address, n)
	e.keys = make([]common.Hash, n)
	e.logs = make([]*ethtypes.Log, n)
	for i := 0; i < n; i++ {
		e.addrs[i] = jAddr(i)
		e.keys[i] = jHash(i)
		data := make([]byte, 32)
		data[31] = byte(i)
		e.logs[i] = &ethtypes.Log{Address: e.one, Topics: []common.Hash{e.keys[i]}, Data: data}
	}
	e.seedLog = &ethtypes.Log{Address: e.one, Topics: []common.Hash{e.pinSlot}, Data: make([]byte, 32)}
	if codeLen <= 0 {
		codeLen = 1024
	}
	e.codeA = make([]byte, codeLen)
	e.codeB = make([]byte, codeLen)
	for i := range e.codeA {
		e.codeA[i] = 0x5b
		e.codeB[i] = 0x00
	}
	return e
}

func alt(e *jenv, i int) common.Hash {
	if i&1 == 1 {
		return e.valC
	}
	return e.valB
}

type jcell struct {
	name  string
	prep  func(e *jenv, db *state.DBImpl, n int)
	mut   func(e *jenv, db *state.DBImpl, i int)
	check func(e *jenv, db *state.DBImpl, n int, post bool) error
	note  string
	timer bool
	fund  bool // fund e.one below the snapshot (surplus deltas)
}

func expectHash(what string, got, want common.Hash) error {
	if got != want {
		return fmt.Errorf("%s: got %s want %s", what, got.Hex(), want.Hex())
	}
	return nil
}

var jcells = map[string]*jcell{
	"timer": {timer: true, note: "timer-only control: F fixtures, no snapshot walk; the timed loop reads a field per fixture"},
	"empty": {note: "no mutations: the walk reverts the outer watermark only"},
	"transient_overwrite": {
		prep: func(e *jenv, db *state.DBImpl, n int) { db.SetTransientState(e.one, e.keys[0], e.valA) },
		mut:  func(e *jenv, db *state.DBImpl, i int) { db.SetTransientState(e.one, e.keys[0], alt(e, i)) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			want := e.valA
			if post && n > 0 {
				want = alt(e, n-1)
			}
			if err := expectHash("slot", db.GetTransientState(e.one, e.keys[0]), want); err != nil {
				return err
			}
			if occ, ok := db.BenchTransientOccupancy(e.one); !ok || occ != 1 {
				return fmt.Errorf("account map occupancy %d present %v, want 1", occ, ok)
			}
			return nil
		},
		note: "one pre-existing nonzero slot; values alternate; every revert restores a nonzero prevalue",
	},
	"transient_delete_many1": {
		mut: func(e *jenv, db *state.DBImpl, i int) { db.SetTransientState(e.two, e.keys[i], e.valB) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			for i := 0; i < n; i++ {
				want := e.zero
				if post {
					want = e.valB
				}
				if err := expectHash(fmt.Sprintf("slot %d", i), db.GetTransientState(e.two, e.keys[i]), want); err != nil {
					return err
				}
			}
			occ, ok := db.BenchTransientOccupancy(e.two)
			if post && n > 0 && (!ok || occ != n) {
				return fmt.Errorf("map after writes: occupancy %d present %v want %d", occ, ok, n)
			}
			if (!post || n == 0) && ok {
				return fmt.Errorf("map after rollback still present with %d slots", occ)
			}
			return nil
		},
		note: "N absent slots of one account; each revert deletes a key, the last removes the per-account map",
	},
	"transient_delete_1per": {
		mut: func(e *jenv, db *state.DBImpl, i int) { db.SetTransientState(e.addrs[i], e.keys[0], e.valB) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			for i := 0; i < n; i++ {
				want := e.zero
				if post {
					want = e.valB
				}
				if err := expectHash(fmt.Sprintf("acct %d", i), db.GetTransientState(e.addrs[i], e.keys[0]), want); err != nil {
					return err
				}
				occ, ok := db.BenchTransientOccupancy(e.addrs[i])
				if post && (!ok || occ != 1) {
					return fmt.Errorf("acct %d map after writes: %d present %v", i, occ, ok)
				}
				if !post && ok {
					return fmt.Errorf("acct %d map after rollback still present", i)
				}
			}
			return nil
		},
		note: "one absent slot in each of N accounts; every revert deletes the key and removes that account's map",
	},
	"transient_zero": {
		prep: func(e *jenv, db *state.DBImpl, n int) {
			for i := 0; i < n; i++ {
				db.SetTransientState(e.three, e.keys[i], e.zero)
			}
		},
		mut: func(e *jenv, db *state.DBImpl, i int) { db.SetTransientState(e.three, e.keys[i], e.valB) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			for i := 0; i < n; i++ {
				want := e.zero
				if post {
					want = e.valB
				}
				if err := expectHash(fmt.Sprintf("slot %d", i), db.GetTransientState(e.three, e.keys[i]), want); err != nil {
					return err
				}
			}
			return nil
		},
		note: "N slots pre-written as explicit zero; the revert takes the zero branch (deletes keys, removes the map)",
	},
	"refund": {
		prep: func(e *jenv, db *state.DBImpl, n int) { db.AddRefund(7) },
		mut:  func(e *jenv, db *state.DBImpl, i int) { db.AddRefund(3) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			want := uint64(7)
			if post {
				want += 3 * uint64(n)
			}
			if got := db.GetRefund(); got != want {
				return fmt.Errorf("refund %d want %d", got, want)
			}
			return nil
		},
	},
	"logs": {
		prep: func(e *jenv, db *state.DBImpl, n int) { db.AddLog(e.seedLog) },
		mut:  func(e *jenv, db *state.DBImpl, i int) { db.AddLog(e.logs[i]) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			want := 1
			if post {
				want += n
			}
			if got := db.BenchLogCount(); got != want {
				return fmt.Errorf("logs %d want %d", got, want)
			}
			return nil
		},
		note: "fixed-size logs after a seed log; the revert truncates the slice",
	},
	"acl_account": {
		prep: func(e *jenv, db *state.DBImpl, n int) { db.AddAddressToAccessList(e.one) },
		mut:  func(e *jenv, db *state.DBImpl, i int) { db.AddAddressToAccessList(e.addrs[i]) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			if !db.AddressInAccessList(e.one) {
				return errors.New("standing warm address lost")
			}
			for i := 0; i < n; i++ {
				if db.AddressInAccessList(e.addrs[i]) != post {
					return fmt.Errorf("addr %d warm = %v want %v", i, !post, post)
				}
			}
			return nil
		},
	},
	"acl_slot_remain": {
		prep: func(e *jenv, db *state.DBImpl, n int) {
			db.AddAddressToAccessList(e.one)
			db.AddSlotToAccessList(e.one, e.pinSlot)
		},
		mut: func(e *jenv, db *state.DBImpl, i int) { db.AddSlotToAccessList(e.one, e.keys[i]) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			if _, ok := db.SlotInAccessList(e.one, e.pinSlot); !ok {
				return errors.New("standing slot lost")
			}
			for i := 0; i < n; i++ {
				if _, ok := db.SlotInAccessList(e.one, e.keys[i]); ok != post {
					return fmt.Errorf("slot %d warm = %v want %v", i, ok, post)
				}
			}
			return nil
		},
		note: "address prewarmed with one standing slot; each revert removes a slot while another remains",
	},
	"acl_slot_last": {
		prep: func(e *jenv, db *state.DBImpl, n int) {
			for i := 0; i < n; i++ {
				db.AddAddressToAccessList(e.addrs[i])
			}
		},
		mut: func(e *jenv, db *state.DBImpl, i int) { db.AddSlotToAccessList(e.addrs[i], e.keys[0]) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			for i := 0; i < n; i++ {
				_, slotSizes, idx, present := db.BenchAccessList(e.addrs[i])
				if !present {
					return fmt.Errorf("addr %d lost", i)
				}
				if _, sok := db.SlotInAccessList(e.addrs[i], e.keys[0]); sok != post {
					return fmt.Errorf("addr %d slot warm = %v want %v", i, sok, post)
				}
				if !post && idx != -1 {
					return fmt.Errorf("addr %d idx %d after rollback", i, idx)
				}
				_ = slotSizes
			}
			return nil
		},
		note: "N prewarmed addresses without slots; each revert removes the last slot and the slot map",
	},
	"snapshot_depth": {
		mut: func(e *jenv, db *state.DBImpl, i int) { db.Snapshot() },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			d := db.BenchDepth()
			if post && d != 2+n {
				return fmt.Errorf("depth %d want %d", d, 2+n)
			}
			return nil
		},
		note: "each mutation is a nested Snapshot(); the walk crosses N+1 watermarks (the context restore drops the layers outside the clock)",
	},
	"account_status_restore": {
		prep: func(e *jenv, db *state.DBImpl, n int) {
			for i := 0; i < n; i++ {
				db.MarkAccount(e.addrs[i], state.AccountCreated)
			}
		},
		mut: func(e *jenv, db *state.DBImpl, i int) { db.MarkAccount(e.addrs[i], state.AccountDeleted) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			for i := 0; i < n; i++ {
				v, ok := db.BenchAccountStatus(e.addrs[i])
				if !ok {
					return fmt.Errorf("mark %d absent", i)
				}
				want := state.AccountCreated
				if post {
					want = state.AccountDeleted
				}
				if string(v) != string(want) {
					return fmt.Errorf("mark %d = %x want %x", i, v, want)
				}
			}
			return nil
		},
		note: "N accounts marked below the snapshot; each mutation re-marks one (prev != nil): the revert restores the previous mark",
	},
	"account_status_new": {
		mut: func(e *jenv, db *state.DBImpl, i int) { db.MarkAccount(e.addrs[i], state.AccountCreated) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			for i := 0; i < n; i++ {
				if _, ok := db.BenchAccountStatus(e.addrs[i]); ok != post {
					return fmt.Errorf("mark %d present %v want %v", i, ok, post)
				}
			}
			return nil
		},
		note: "N new marks (prev == nil): the revert deletes them",
	},
	"surplus_pos": {
		mut: func(e *jenv, db *state.DBImpl, i int) {
			db.SubBalance(e.one, uint256.NewInt(1), tracing.BalanceChangeUnspecified)
		},
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			want := int64(0)
			if post {
				want = int64(n)
			}
			if got := db.BenchSurplus().Sub(e.surplus0); !got.Equal(sdk.NewInt(want)) {
				return fmt.Errorf("surplus delta %s want %d (err %v)", got, want, db.Err())
			}
			return nil
		},
		note: "SubBalance(1 wei) on a funded account: +1 surplus per entry (one-word deltas); checked relative to the surplus at the build snapshot",
	},
	"surplus_cross": {
		mut: func(e *jenv, db *state.DBImpl, i int) {
			if i&1 == 0 {
				db.SubBalance(e.one, uint256.NewInt(5), tracing.BalanceChangeUnspecified)
			} else {
				db.AddBalance(e.one, uint256.NewInt(5), tracing.BalanceChangeUnspecified)
			}
		},
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			want := int64(0)
			if post && n%2 == 1 {
				want = 5
			}
			if got := db.BenchSurplus().Sub(e.surplus0); !got.Equal(sdk.NewInt(want)) {
				return fmt.Errorf("surplus delta %s want %d (err %v)", got, want, db.Err())
			}
			return nil
		},
		note: "alternating −5 / +5 wei: the running surplus crosses zero at every entry",
	},
	"surplus_wide": {
		mut: func(e *jenv, db *state.DBImpl, i int) {
			v := new(uint256.Int).Lsh(uint256.NewInt(1), 200)
			if i&1 == 0 {
				db.SubBalance(e.one, v, tracing.BalanceChangeUnspecified)
			} else {
				db.AddBalance(e.one, v, tracing.BalanceChangeUnspecified)
			}
		},
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			if db.Err() != nil {
				return fmt.Errorf("db err %v", db.Err())
			}
			d := db.BenchSurplus().Sub(e.surplus0)
			if !post && !d.IsZero() {
				return fmt.Errorf("surplus delta %s want 0", d)
			}
			if post {
				want := sdk.ZeroInt()
				if n%2 == 1 {
					want = sdk.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 200))
				}
				if !d.Equal(want) {
					return fmt.Errorf("surplus delta %s want %s", d, want)
				}
			}
			return nil
		},
		note: "alternating ∓2^200 wei: four-word deltas (needs the account funded with ≥ 2^200 wei)",
	},
	"codecache_restore": {
		prep: func(e *jenv, db *state.DBImpl, n int) {
			for i := 0; i < n; i++ {
				db.SetCode(e.addrs[i], e.codeA)
			}
		},
		mut: func(e *jenv, db *state.DBImpl, i int) { db.RefreshCodeCache(e.addrs[i], e.codeB) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			for i := 0; i < n; i++ {
				v, ok := db.BenchCodeCacheEntry(e.addrs[i])
				if !ok {
					return fmt.Errorf("memo %d absent", i)
				}
				want := e.codeA
				if post {
					want = e.codeB
				}
				if len(v) != len(want) || (len(v) > 0 && v[0] != want[0]) {
					return fmt.Errorf("memo %d bytes differ", i)
				}
			}
			return nil
		},
		note: "N memo entries installed below the snapshot (SetCode); each mutation replaces one (had = true): the revert restores the previous slice reference",
	},
	"codecache_new": {
		mut: func(e *jenv, db *state.DBImpl, i int) { db.RefreshCodeCache(e.addrs[i], e.codeB) },
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error {
			for i := 0; i < n; i++ {
				if _, ok := db.BenchCodeCacheEntry(e.addrs[i]); ok != post {
					return fmt.Errorf("memo %d present %v want %v", i, ok, post)
				}
			}
			return nil
		},
		note: "N new memo entries (had = false): the revert deletes them",
	},
	// mixed sequences (PLAN §5 hold-out check): mutation i is of type i mod T; the per-type counts
	// are in the validation inventory, the prediction is Σ N_t · c_t from the single-type cells.
	"mixed_reused": {
		prep: func(e *jenv, db *state.DBImpl, n int) {
			db.SetTransientState(e.one, e.keys[0], e.valA)
			db.AddAddressToAccessList(e.one)
			db.AddSlotToAccessList(e.one, e.pinSlot)
			db.AddLog(e.seedLog)
			db.AddRefund(7)
		},
		mut: func(e *jenv, db *state.DBImpl, i int) {
			switch i % 4 {
			case 0:
				db.SetTransientState(e.one, e.keys[0], alt(e, i))
			case 1:
				db.AddSlotToAccessList(e.one, e.keys[i])
			case 2:
				db.AddLog(e.logs[i])
			case 3:
				db.AddRefund(3)
			}
		},
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error { return mixedCheck(e, db, n, post, 4) },
		note:  "round robin of transient overwrite, access-list slot, log, refund (T = 4)",
	},
	"mixed_all": {
		fund: true,
		prep: func(e *jenv, db *state.DBImpl, n int) {
			db.SetTransientState(e.one, e.keys[0], e.valA)
			db.AddAddressToAccessList(e.one)
			db.AddSlotToAccessList(e.one, e.pinSlot)
			db.AddLog(e.seedLog)
			db.AddRefund(7)
			for i := 0; i < n; i++ {
				db.MarkAccount(e.addrs[i], state.AccountCreated)
				db.SetCode(e.addrs[i], e.codeA)
			}
		},
		mut: func(e *jenv, db *state.DBImpl, i int) {
			switch i % 7 {
			case 0:
				db.SetTransientState(e.one, e.keys[0], alt(e, i))
			case 1:
				db.AddSlotToAccessList(e.one, e.keys[i])
			case 2:
				db.AddLog(e.logs[i])
			case 3:
				db.AddRefund(3)
			case 4:
				db.MarkAccount(e.addrs[i], state.AccountDeleted)
			case 5:
				db.RefreshCodeCache(e.addrs[i], e.codeB)
			case 6:
				db.SubBalance(e.one, uint256.NewInt(1), tracing.BalanceChangeUnspecified)
			}
		},
		check: func(e *jenv, db *state.DBImpl, n int, post bool) error { return mixedCheck(e, db, n, post, 7) },
		note:  "round robin of the four reused types plus account-status restore, code-cache restore and a +1 wei surplus delta (T = 7; needs code > 0)",
	},
}

// mixedCheck verifies a mixed sequence of n mutations with types i mod t.
func mixedCheck(e *jenv, db *state.DBImpl, n int, post bool, t int) error {
	count := func(typ int) int {
		c := 0
		for i := typ; i < n; i += t {
			c++
		}
		return c
	}
	last := func(typ int) int {
		l := -1
		for i := typ; i < n; i += t {
			l = i
		}
		return l
	}
	wantSlot := e.valA
	if post && last(0) >= 0 {
		wantSlot = alt(e, last(0))
	}
	if err := expectHash("slot", db.GetTransientState(e.one, e.keys[0]), wantSlot); err != nil {
		return err
	}
	if _, ok := db.SlotInAccessList(e.one, e.pinSlot); !ok {
		return errors.New("standing slot lost")
	}
	for i := 1; i < n; i += t {
		if _, ok := db.SlotInAccessList(e.one, e.keys[i]); ok != post {
			return fmt.Errorf("slot %d warm = %v want %v", i, ok, post)
		}
	}
	wantLogs := 1
	if post {
		wantLogs += count(2)
	}
	if got := db.BenchLogCount(); got != wantLogs {
		return fmt.Errorf("logs %d want %d", got, wantLogs)
	}
	wantRefund := uint64(7)
	if post {
		wantRefund += 3 * uint64(count(3))
	}
	if got := db.GetRefund(); got != wantRefund {
		return fmt.Errorf("refund %d want %d", got, wantRefund)
	}
	if t == 7 {
		for i := 0; i < n; i++ {
			v, ok := db.BenchAccountStatus(e.addrs[i])
			if !ok {
				return fmt.Errorf("mark %d absent", i)
			}
			want := state.AccountCreated
			if post && i%7 == 4 {
				want = state.AccountDeleted
			}
			if string(v) != string(want) {
				return fmt.Errorf("mark %d = %x want %x", i, v, want)
			}
			c, ok := db.BenchCodeCacheEntry(e.addrs[i])
			if !ok {
				return fmt.Errorf("memo %d absent", i)
			}
			wantCode := e.codeA
			if post && i%7 == 5 {
				wantCode = e.codeB
			}
			if len(c) != len(wantCode) || (len(c) > 0 && c[0] != wantCode[0]) {
				return fmt.Errorf("memo %d bytes differ", i)
			}
		}
		wantSurplus := int64(0)
		if post {
			wantSurplus = int64(count(6))
		}
		if d := db.BenchSurplus().Sub(e.surplus0); !d.Equal(sdk.NewInt(wantSurplus)) {
			return fmt.Errorf("surplus delta %s want %d", d, wantSurplus)
		}
	}
	return nil
}

type jfixture struct {
	db    *state.DBImpl
	outer int
}

func (api *BenchAPI) jbuild(c *jcell, e *jenv, n int, o benchExecOpts) (*jfixture, error) {
	b, err := api.build(nil, nil, o)
	if err != nil {
		return nil, err
	}
	db := b.db
	if c.timer {
		return &jfixture{db: db}, nil
	}
	if c.fund || strings.HasPrefix(c.name, "surplus") {
		db.AddBalance(e.one, new(uint256.Int).Lsh(uint256.NewInt(1), 210), tracing.BalanceChangeUnspecified) // funds for the deltas (below the snapshot)
		e.surplus0 = db.BenchSurplus()
	}
	if c.prep != nil {
		c.prep(e, db, n)
	}
	f := &jfixture{db: db, outer: db.Snapshot()}
	if c.mut != nil {
		for i := 0; i < n; i++ {
			c.mut(e, db, i)
		}
	}
	return f, nil
}

func benchJournalPrepare(api *BenchAPI, req *BenchJournal, o benchExecOpts) (BenchJournalInfo, func() (func(), *vm.EVM, []byte, error), error) {
	c, ok := jcells[req.Cell]
	if !ok {
		var names []string
		for k := range jcells {
			names = append(names, k)
		}
		return BenchJournalInfo{}, nil, fmt.Errorf("unknown journal cell %q (have %s)", req.Cell, strings.Join(names, " "))
	}
	c.name = req.Cell
	if req.N < 0 || req.N > benchJournalMaxN {
		return BenchJournalInfo{}, nil, fmt.Errorf("n must be in 0..%d", benchJournalMaxN)
	}
	if req.F <= 0 || req.F > benchJournalMaxF {
		return BenchJournalInfo{}, nil, fmt.Errorf("f must be in 1..%d", benchJournalMaxF)
	}
	if !o.txMode {
		return BenchJournalInfo{}, nil, errors.New("journal mode needs txMode (code memo on)")
	}
	e := newJenv(max(req.N, 1), req.Code)
	info := BenchJournalInfo{Cell: req.Cell, N: req.N, F: req.F, Note: c.note}
	if req.Validate {
		f, err := api.jbuild(c, e, req.N, o)
		if err != nil {
			return info, nil, err
		}
		if !c.timer {
			info.Entries = f.db.BenchJournalInventory()
			info.Made = f.db.BenchJournalLen() - 1 // minus the outer watermark
			info.Depth = f.db.BenchDepth()
			if c.check != nil {
				if err := c.check(e, f.db, req.N, true); err != nil {
					info.CheckPost = err.Error()
				}
			}
			f.db.BenchRestoreContext(f.outer)
			info.Reverted = f.db.BenchRevertJournal(f.outer)
			if c.check != nil {
				if err := c.check(e, f.db, req.N, false); err != nil {
					info.CheckBack = err.Error()
				}
			}
			g, err := api.jbuild(c, e, req.N, o)
			if err != nil {
				return info, nil, err
			}
			g.db.RevertToSnapshot(g.outer)
			if c.check != nil {
				if err := c.check(e, g.db, req.N, false); err != nil {
					info.CheckFull = err.Error()
				}
			}
			if g.db.BenchJournalLen() != f.db.BenchJournalLen() {
				info.CheckFull += fmt.Sprintf(" journal length after full revert %d vs split %d", g.db.BenchJournalLen(), f.db.BenchJournalLen())
			}
		}
	}
	var sink int
	mk := func() (func(), *vm.EVM, []byte, error) {
		fx := make([]*jfixture, req.F)
		for i := range fx {
			f, err := api.jbuild(c, e, req.N, o)
			if err != nil {
				return nil, nil, nil, err
			}
			if !c.timer {
				f.db.BenchRestoreContext(f.outer)
			}
			fx[i] = f
		}
		if c.timer {
			return func() {
				for _, f := range fx {
					sink += f.db.BenchDepth()
				}
			}, nil, nil, nil
		}
		return func() {
			for _, f := range fx {
				sink += f.db.BenchRevertJournal(f.outer)
			}
		}, nil, nil, nil
	}
	_ = sink
	return info, mk, nil
}
