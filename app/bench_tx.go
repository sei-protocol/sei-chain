package app

// bench_tx.go — runner for debug_benchTx (evmrpc/bench_tx.go): delivers ONE
// signed EVM transaction through the follower's real giga delivery path
// (appante.EvmStatelessChecks + executeEVMTxWithGigaExecutor, as
// makeGigaDeliverTx does per transaction) on a fresh cache branch of a
// request-level overlay built from the last committed state. Nothing is
// written back. Measurement-only; installed only when the bench API is on.
//
// Timing boundaries (instrumented runs): marks are nanoseconds since the
// outer t0, taken with time.Now() inside executeEVMTxWithGigaExecutor at its
// own boundaries (gigaBlockCache.bench != nil) and inside a thin vm.StateDB
// wrapper handed to the EVM (Prepare, Snapshot, SetNonce, SubBalance,
// AddBalance, GetCode). Uninstrumented runs set no hook and carry only the
// outer clock.
//
// EIP-7702 (txn-7702 pilot): the wrapper also brackets go-ethereum's
// authorization loop — "authloop_start" when the sender's nonce write returns,
// "authloop_end" at the delegation lookup of the recipient that follows the
// loop — and the giga executor stamps "authgate" after its pre-association
// gate. Inside the loop the wrapper is silent unless the request asks for
// detail marks (start/end per StateDB call) or the run is an untimed check
// (call counts, warmed addresses). Arm-specific fixtures (nonce, association)
// and the per-transaction v2 fallback after a giga abort are mirrored from the
// production code paths; nothing is written back.

import (
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"

	appante "github.com/sei-protocol/sei-chain/app/ante"
	"github.com/sei-protocol/sei-chain/evmrpc"
	gigaevmstate "github.com/sei-protocol/sei-chain/giga/deps/xevm/state"
	gigautils "github.com/sei-protocol/sei-chain/giga/executor/utils"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/utils/helpers"
	evmante "github.com/sei-protocol/sei-chain/x/evm/ante"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/sei-protocol/sei-chain/x/evm/types/ethtx"
)

type benchTxTrace struct {
	t0       time.Time
	marks    []evmrpc.BenchTxMark
	wrap     bool
	vmConfig vm.Config
	// EIP-7702 authorization loop bracket (wrapper state)
	dest       common.Address
	loop       int // 0 before, 1 inside, 2 after
	detail     bool
	count      bool
	calls      map[string]int
	warmed     []common.Address
	refund     uint64
	refundSeen bool
	journal    []string // giga StateDB journal entry types at execute_return (check runs)
}

// inLoop reports whether a wrapper call belongs to the authorization loop and,
// for check runs, counts it.
func (b *benchTxTrace) inLoop(name string) bool {
	if b.loop != 1 {
		return false
	}
	if b.count {
		b.calls[name]++
	}
	return true
}

func (b *benchTxTrace) mark(name string) {
	b.marks = append(b.marks, evmrpc.BenchTxMark{Name: name, Ns: time.Since(b.t0).Nanoseconds()})
}

// benchTxStateDB forwards every vm.StateDB call to the giga DBImpl and stamps
// the calls that bound the experiment's phases.
type benchTxStateDB struct {
	vm.StateDB
	b *benchTxTrace
}

func (w *benchTxStateDB) Prepare(rules params.Rules, sender, coinbase common.Address, dest *common.Address, precompiles []common.Address, txAccesses ethtypes.AccessList) {
	if dest != nil {
		w.b.dest = *dest
	}
	w.b.mark("prepare_start")
	w.StateDB.Prepare(rules, sender, coinbase, dest, precompiles, txAccesses)
	w.b.mark("prepare_end")
}
func (w *benchTxStateDB) Snapshot() int {
	w.b.mark("snapshot")
	return w.StateDB.Snapshot()
}
func (w *benchTxStateDB) SetNonce(a common.Address, n uint64, r tracing.NonceChangeReason) {
	if w.b.inLoop("setnonce") {
		if w.b.detail {
			w.b.mark("a_setnonce")
			w.StateDB.SetNonce(a, n, r)
			w.b.mark("a_setnonce_end")
			return
		}
		w.StateDB.SetNonce(a, n, r)
		return
	}
	w.b.mark("setnonce")
	w.StateDB.SetNonce(a, n, r)
	if r == tracing.NonceChangeEoACall && w.b.loop == 0 {
		// the sender's nonce write is the last step before the authorization loop
		w.b.loop = 1
		w.b.mark("authloop_start")
	}
}
func (w *benchTxStateDB) SubBalance(a common.Address, v *uint256.Int, r tracing.BalanceChangeReason) uint256.Int {
	w.b.mark("subbalance")
	return w.StateDB.SubBalance(a, v, r)
}
func (w *benchTxStateDB) AddBalance(a common.Address, v *uint256.Int, r tracing.BalanceChangeReason) uint256.Int {
	w.b.mark("addbalance")
	return w.StateDB.AddBalance(a, v, r)
}
func (w *benchTxStateDB) GetCode(a common.Address) []byte {
	if w.b.loop == 1 {
		if a == w.b.dest {
			// the recipient's delegation lookup follows the loop
			w.b.loop = 2
			w.b.mark("authloop_end")
		} else {
			if w.b.count {
				w.b.calls["getcode"]++
			}
			if w.b.detail {
				w.b.mark("a_getcode")
				c := w.StateDB.GetCode(a)
				w.b.mark("a_getcode_end")
				return c
			}
			return w.StateDB.GetCode(a)
		}
	}
	w.b.mark("getcode")
	return w.StateDB.GetCode(a)
}
func (w *benchTxStateDB) AddAddressToAccessList(a common.Address) {
	if w.b.inLoop("addaddress") {
		if w.b.count {
			w.b.warmed = append(w.b.warmed, a)
		}
		if w.b.detail {
			w.b.mark("a_addaddress")
			w.StateDB.AddAddressToAccessList(a)
			w.b.mark("a_addaddress_end")
			return
		}
	}
	w.StateDB.AddAddressToAccessList(a)
}
func (w *benchTxStateDB) GetNonce(a common.Address) uint64 {
	if w.b.inLoop("getnonce") && w.b.detail {
		w.b.mark("a_getnonce")
		n := w.StateDB.GetNonce(a)
		w.b.mark("a_getnonce_end")
		return n
	}
	return w.StateDB.GetNonce(a)
}
func (w *benchTxStateDB) Exist(a common.Address) bool {
	if w.b.inLoop("exist") && w.b.detail {
		w.b.mark("a_exist")
		ok := w.StateDB.Exist(a)
		w.b.mark("a_exist_end")
		return ok
	}
	return w.StateDB.Exist(a)
}
func (w *benchTxStateDB) AddRefund(g uint64) {
	if w.b.inLoop("addrefund") && w.b.detail {
		w.b.mark("a_addrefund")
		w.StateDB.AddRefund(g)
		w.b.mark("a_addrefund_end")
		return
	}
	w.StateDB.AddRefund(g)
}
func (w *benchTxStateDB) SetCode(a common.Address, code []byte) []byte {
	if w.b.inLoop("setcode") && w.b.detail {
		w.b.mark("a_setcode")
		old := w.StateDB.SetCode(a, code)
		w.b.mark("a_setcode_end")
		return old
	}
	return w.StateDB.SetCode(a, code)
}
func (w *benchTxStateDB) GetRefund() uint64 {
	r := w.StateDB.GetRefund()
	w.b.refund, w.b.refundSeen = r, true
	return r
}

type benchTxArm struct {
	name    string
	raw     []byte
	ethTx   *ethtypes.Transaction
	msg     *evmtypes.MsgEVMTransaction
	sdkTx   sdk.Tx
	txBytes []byte      // the encoded sdk tx, as a block carries it (v2 fallback)
	ctx     sdk.Context // arm-specific branch of the request overlay
}

func (app *App) benchTxDecode(name string, raw []byte) (*benchTxArm, error) {
	tx := new(ethtypes.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return nil, fmt.Errorf("%s: decode: %w", name, err)
	}
	txData, err := ethtx.NewTxDataFromTx(tx)
	if err != nil {
		return nil, fmt.Errorf("%s: txdata: %w", name, err)
	}
	msg, err := evmtypes.NewMsgEVMTransaction(txData)
	if err != nil {
		return nil, fmt.Errorf("%s: msg: %w", name, err)
	}
	b := app.encodingConfig.TxConfig.NewTxBuilder()
	if err := b.SetMsgs(msg); err != nil {
		return nil, fmt.Errorf("%s: sdk tx: %w", name, err)
	}
	txBytes, err := app.encodingConfig.TxConfig.TxEncoder()(b.GetTx())
	if err != nil {
		return nil, fmt.Errorf("%s: encode sdk tx: %w", name, err)
	}
	return &benchTxArm{name: name, raw: raw, ethTx: tx, msg: msg, sdkTx: b.GetTx(), txBytes: txBytes}, nil
}

// benchTxApplyFixtures writes fixtures into ctx (an overlay branch; never committed).
func (app *App) benchTxApplyFixtures(ctx sdk.Context, fixtures []evmrpc.BenchTxFixture) error {
	for _, f := range fixtures {
		if f.Code != nil {
			app.GigaEvmKeeper.SetCode(ctx, f.Address, *f.Code)
		}
		if f.AssociatePubKey != nil {
			pk := []byte(*f.AssociatePubKey)
			if len(pk) == 33 {
				dec, err := crypto.DecompressPubkey(pk)
				if err != nil {
					return fmt.Errorf("fixture %s: pubkey: %w", f.Address.Hex(), err)
				}
				pk = crypto.FromECDSAPub(dec)
			}
			evmAddr, seiAddr, pubkey, err := helpers.GetAddressesFromPubkeyBytes(pk)
			if err != nil {
				return fmt.Errorf("fixture %s: pubkey: %w", f.Address.Hex(), err)
			}
			if evmAddr != f.Address {
				return fmt.Errorf("fixture %s: pubkey belongs to %s", f.Address.Hex(), evmAddr.Hex())
			}
			h := helpers.NewAssociationHelper(&app.EvmKeeper, app.EvmKeeper.BankKeeper(), app.EvmKeeper.AccountKeeper())
			if err := h.AssociateAddresses(ctx, seiAddr, evmAddr, pubkey, false); err != nil {
				return fmt.Errorf("fixture %s: associate: %w", f.Address.Hex(), err)
			}
		}
		if f.AddUsei != nil {
			sei := app.GigaEvmKeeper.GetSeiAddressOrDefault(ctx, f.Address)
			if err := app.GigaBankKeeper.AddCoins(ctx, sei, sdk.NewCoins(sdk.NewCoin(sdk.MustGetBaseDenom(), sdk.NewIntFromBigInt(f.AddUsei.ToInt()))), true); err != nil {
				return fmt.Errorf("fixture %s: %w", f.Address.Hex(), err)
			}
		}
		if f.Nonce != nil {
			app.GigaEvmKeeper.SetNonce(ctx, f.Address, uint64(*f.Nonce))
		}
	}
	return nil
}

func (app *App) benchTxWatchBefore(ctx sdk.Context, addrs []common.Address) []evmrpc.BenchTxWatch {
	if len(addrs) == 0 {
		return nil
	}
	out := make([]evmrpc.BenchTxWatch, len(addrs))
	for i, a := range addrs {
		w := evmrpc.BenchTxWatch{Address: a}
		sei, ok := app.GigaEvmKeeper.GetSeiAddress(ctx, a)
		w.AssociatedBefore = ok
		if !ok {
			sei = sdk.AccAddress(a[:])
		}
		w.NonceBefore = app.GigaEvmKeeper.GetNonce(ctx, a)
		w.CodeBefore = app.GigaEvmKeeper.GetCode(ctx, a)
		bal := app.GigaBankKeeper.GetBalance(ctx, sei, sdk.MustGetBaseDenom()).Amount
		w.UseiBefore = bal.String()
		w.ExistBefore = len(w.CodeBefore) > 0 || w.NonceBefore > 0 || bal.IsPositive() || !app.GigaBankKeeper.GetWeiBalance(ctx, sei).IsZero()
		out[i] = w
	}
	return out
}

func (app *App) benchTxWatchAfter(ctx sdk.Context, ws []evmrpc.BenchTxWatch) {
	for i := range ws {
		a := ws[i].Address
		sei, ok := app.GigaEvmKeeper.GetSeiAddress(ctx, a)
		ws[i].AssociatedAfter = ok
		if !ok {
			sei = sdk.AccAddress(a[:])
		}
		ws[i].NonceAfter = app.GigaEvmKeeper.GetNonce(ctx, a)
		ws[i].CodeAfter = app.GigaEvmKeeper.GetCode(ctx, a)
		ws[i].UseiAfter = app.GigaBankKeeper.GetBalance(ctx, sei, sdk.MustGetBaseDenom()).Amount.String()
	}
}

func (app *App) benchTxBalances(ctx sdk.Context, addr common.Address) (usei, wei string) {
	sei := app.GigaEvmKeeper.GetSeiAddressOrDefault(ctx, addr)
	return app.GigaBankKeeper.GetBalance(ctx, sei, sdk.MustGetBaseDenom()).Amount.String(), app.GigaBankKeeper.GetWeiBalance(ctx, sei).String()
}

// BenchDeliverEVMTx implements evmrpc.BenchTxRunner.
func (app *App) BenchDeliverEVMTx(req *evmrpc.BenchTxRequest) (*evmrpc.BenchTxResponse, error) {
	app.benchTxMu.Lock()
	defer app.benchTxMu.Unlock()
	armA, err := app.benchTxDecode("A", req.TxA)
	if err != nil {
		return nil, err
	}
	armB, err := app.benchTxDecode("B", req.TxB)
	if err != nil {
		return nil, err
	}
	if armA.ethTx.To() == nil || armB.ethTx.To() == nil {
		return nil, errors.New("benchTx: both transactions must have a recipient")
	}
	// Base context: the last committed state, as the bench endpoint's ctxProvider
	// uses, but without trace mode (the delivery path is not a tracer).
	base := app.GetCheckCtx()
	base = base.WithIsCheckTx(false).WithConsensusParams(app.GetConsensusParams(base))
	chainID := app.GigaEvmKeeper.ChainID(base)
	// Request-level overlay: fixtures live here; never written.
	ctx, _ := app.CacheContext(base)
	sender, seiAddr, _, err := evmante.RecoverSenderFromEthTx(ctx, armA.ethTx, chainID)
	if err != nil {
		return nil, fmt.Errorf("recover A: %w", err)
	}
	senderB, _, _, err := evmante.RecoverSenderFromEthTx(ctx, armB.ethTx, chainID)
	if err != nil {
		return nil, fmt.Errorf("recover B: %w", err)
	}
	if senderB != sender {
		return nil, errors.New("benchTx: txA and txB must have the same sender")
	}
	resp := &evmrpc.BenchTxResponse{Height: base.BlockHeight(), ChainID: chainID.String(), Sender: sender, SenderSei: seiAddr.String(),
		ToA: *armA.ethTx.To(), ToB: *armB.ethTx.To()}
	_, resp.AssociatedBefore = app.GigaEvmKeeper.GetEVMAddress(ctx, seiAddr)
	if req.Associate && !resp.AssociatedBefore {
		app.GigaEvmKeeper.SetAddressMapping(ctx, seiAddr, sender)
	}
	if req.FundSender != nil {
		amt := sdk.NewIntFromBigInt(req.FundSender.ToInt())
		if err := app.GigaBankKeeper.AddCoins(ctx, seiAddr, sdk.NewCoins(sdk.NewCoin(sdk.MustGetBaseDenom(), amt)), true); err != nil {
			return nil, fmt.Errorf("fund sender: %w", err)
		}
	}
	if err := app.benchTxApplyFixtures(ctx, req.Fixtures); err != nil {
		return nil, err
	}
	// Arm-specific branches of the request overlay (never written back): both
	// arms see the same height and shared fixtures, and may differ only in
	// FixturesA / FixturesB.
	armA.ctx, _ = app.CacheContext(ctx)
	armB.ctx, _ = app.CacheContext(ctx)
	if err := app.benchTxApplyFixtures(armA.ctx, req.FixturesA); err != nil {
		return nil, fmt.Errorf("A: %w", err)
	}
	if err := app.benchTxApplyFixtures(armB.ctx, req.FixturesB); err != nil {
		return nil, fmt.Errorf("B: %w", err)
	}
	resp.CodeLenA = len(app.GigaEvmKeeper.GetCode(armA.ctx, *armA.ethTx.To()))
	resp.CodeLenB = len(app.GigaEvmKeeper.GetCode(armB.ctx, *armB.ethTx.To()))
	// Block-level constants, once per request (production: once per block).
	cache, err := newGigaBlockCache(ctx, &app.GigaEvmKeeper)
	if err != nil {
		return nil, fmt.Errorf("block cache: %w", err)
	}
	resp.BaseFee = cache.baseFee.String()
	coinbaseSei := gigaevmstate.GetCoinbaseAddress(req.TxIndex)

	seq := 0
	run := func(arm *benchTxArm, kind string, pair, slot int, instrumented, trace bool) evmrpc.BenchTxExec {
		e := evmrpc.BenchTxExec{Seq: seq, Pair: pair, Slot: slot, Arm: arm.name, Kind: kind}
		seq++
		// Fresh per-transaction branch of the overlay (the OCC scheduler's per-task
		// cache; the synchronous path branches once per block). Discarded after.
		txCtx, _ := app.CacheContext(arm.ctx)
		txCtx = txCtx.WithTxIndex(req.TxIndex)
		to := *arm.ethTx.To()
		e.TxType, e.AuthCount = arm.ethTx.Type(), len(arm.ethTx.SetCodeAuthorizations())
		e.Watch = app.benchTxWatchBefore(txCtx, req.Watch)
		e.NonceBefore = app.GigaEvmKeeper.GetNonce(txCtx, sender)
		e.SenderUseiBefore, e.SenderWeiBefore = app.benchTxBalances(txCtx, sender)
		e.RecipientUseiBefore, e.RecipientWeiBefore = app.benchTxBalances(txCtx, to)
		var tr *benchTxTrace
		var ops []string
		if instrumented || trace {
			tr = &benchTxTrace{marks: make([]evmrpc.BenchTxMark, 0, 48), wrap: instrumented}
			if instrumented {
				tr.detail = req.Detail
				if kind == "check" {
					tr.count, tr.calls = true, map[string]int{}
				}
				if tr.detail {
					tr.marks = make([]evmrpc.BenchTxMark, 0, 48+16*e.AuthCount)
				}
			}
			if trace {
				tr.vmConfig = vm.Config{Tracer: &tracing.Hooks{OnOpcode: func(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
					ops = append(ops, vm.OpCode(op).String())
				}}}
			}
		}
		cache.bench = tr
		var alloc0 uint64
		var flt0 int64
		if req.Diag {
			alloc0, flt0 = evmrpc.BenchDiagNow()
		}
		t0 := time.Now()
		if tr != nil {
			tr.t0 = t0
		}
		var res *abci.ExecTxResult
		var rerr error
		if serr := appante.EvmStatelessChecks(txCtx, arm.sdkTx, cache.chainID); serr != nil {
			rerr = fmt.Errorf("stateless: %w", serr)
		} else {
			if tr != nil {
				tr.mark("stateless")
			}
			e.Path = "giga"
			res, rerr = app.executeEVMTxWithGigaExecutor(txCtx, arm.msg, cache)
			if rerr != nil && req.Fallback && gigautils.ShouldExecutionAbort(rerr) {
				// ProcessTxsSynchronousGiga: an aborted transaction is re-run through
				// v2 on the same context. (The OCC path re-runs the whole EVM batch.)
				e.GigaNs = time.Since(t0).Nanoseconds()
				if tr != nil {
					tr.mark("giga_abort")
				}
				e.Abort = gigaFallbackReason(rerr)
				cache.bench = nil
				res, rerr = app.DeliverTxWithResult(txCtx, arm.txBytes, arm.sdkTx), nil
				e.Path = "v2"
			}
		}
		e.OuterNs = time.Since(t0).Nanoseconds()
		cache.bench = nil
		if req.Diag {
			a1, f1 := evmrpc.BenchDiagNow()
			e.AllocBytes, e.MinFlt = int64(a1-alloc0), f1-flt0
		}
		if tr != nil {
			e.Marks = tr.marks
			if tr.refundSeen {
				r := tr.refund
				e.RefundCounter = &r
			}
			e.AuthCalls, e.AuthWarmed = tr.calls, tr.warmed
			if tr.journal != nil {
				e.Journal = map[string]int{}
				for _, n := range tr.journal {
					e.Journal[n]++
				}
			}
		}
		app.benchTxWatchAfter(txCtx, e.Watch)
		e.Opcodes = ops
		if rerr != nil {
			e.Err = rerr.Error()
		}
		if res != nil {
			e.Code, e.GasWanted, e.GasUsed, e.Log = res.Code, res.GasWanted, res.GasUsed, res.Log
			if res.EvmTxInfo != nil {
				e.VmError = res.EvmTxInfo.VmError
			}
			if rc, err := app.GigaEvmKeeper.GetTransientReceipt(txCtx, arm.ethTx.Hash(), uint64(req.TxIndex)); err == nil && rc != nil {
				e.ReceiptGasUsed, e.ReceiptStatus, e.ReceiptEffectivePrice = rc.GasUsed, rc.Status, rc.EffectiveGasPrice
			}
		}
		e.NonceAfter = app.GigaEvmKeeper.GetNonce(txCtx, sender)
		e.SenderUseiAfter, e.SenderWeiAfter = app.benchTxBalances(txCtx, sender)
		e.RecipientUseiAfter, e.RecipientWeiAfter = app.benchTxBalances(txCtx, to)
		e.CoinbaseUseiAfter = app.GigaBankKeeper.GetBalance(txCtx, coinbaseSei, sdk.MustGetBaseDenom()).Amount.String()
		e.CoinbaseWeiAfter = app.GigaBankKeeper.GetWeiBalance(txCtx, coinbaseSei).String()
		e.RecipientCodeAfter = hexutil.Bytes(app.GigaEvmKeeper.GetCode(txCtx, to))
		return e
	}
	resp.Before = evmrpc.BenchRuntimeNow()
	arms := [2]*benchTxArm{armA, armB}
	for i := 0; i < req.Warmup; i++ {
		resp.Execs = append(resp.Execs, run(arms[i%2], "warmup", -1, i%2, req.Instrumented, false))
	}
	// untimed correctness checks (instrumented, optionally traced)
	for i := 0; i < 2; i++ {
		resp.Execs = append(resp.Execs, run(arms[i], "check", -1, i, true, req.Trace))
	}
	for p := 0; p < req.Pairs; p++ {
		order := "AB"
		if p%2 == 1 {
			order = "BA"
		}
		if p < len(req.Order) && req.Order[p] != "" {
			order = req.Order[p]
		}
		for slot := 0; slot < 2; slot++ {
			arm := armA
			if order[slot] == 'B' {
				arm = armB
			}
			resp.Execs = append(resp.Execs, run(arm, "timed", p, slot, req.Instrumented, false))
		}
	}
	resp.After = evmrpc.BenchRuntimeNow()
	return resp, nil
}
