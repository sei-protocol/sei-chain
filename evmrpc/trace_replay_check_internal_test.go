package evmrpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	dbm "github.com/tendermint/tm-db"

	"github.com/sei-protocol/sei-chain/sei-cosmos/store/cachekv"
	"github.com/sei-protocol/sei-chain/sei-cosmos/store/dbadapter"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/x/evm/types"
)

func TestReplayCheckContextEndsBeforeTheTrace(t *testing.T) {
	ctx, cancel, err := replayCheckContext(t.Context())
	require.NoError(t, err)
	defer cancel()
	_, limited := ctx.Deadline()
	require.False(t, limited)

	trace, cancelTrace := context.WithTimeout(t.Context(), time.Minute)
	defer cancelTrace()
	ctx, cancel, err = replayCheckContext(trace)
	require.NoError(t, err)
	defer cancel()
	deadline, limited := ctx.Deadline()
	require.True(t, limited)
	require.WithinDuration(t, time.Now().Add(30*time.Second), deadline, 5*time.Second)

	hurried, cancelHurried := context.WithTimeout(t.Context(), minTimeForReplayCheck/2)
	defer cancelHurried()
	_, _, err = replayCheckContext(hurried)
	require.Equal(t, replaySkipDeadline, replaySkipReason(err))

	cancelTrace()
	_, _, err = replayCheckContext(trace)
	require.Equal(t, replaySkipCancelled, replaySkipReason(err))
}

func TestReplaySkipReason(t *testing.T) {
	for want, err := range map[string]error{
		"":                    nil,
		replaySkipParallel:    errReplayedInParallel,
		replaySkipUpgrade:     errUpgradeInBlock,
		replaySkipPanic:       fmt.Errorf("%w: %v", errReplayCheckPanicked, context.Canceled),
		replaySkipCancelled:   fmt.Errorf("read: %w", context.Canceled),
		replaySkipDeadline:    fmt.Errorf("read: %w", context.DeadlineExceeded),
		replaySkipUnavailable: errors.New("height 5 is pruned"),
	} {
		require.Equal(t, want, replaySkipReason(err))
	}
}

// captureReplayCheckLogs returns what the replay check logs at level or above during the test.
func captureReplayCheckLogs(t *testing.T, level slog.Level) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	t.Cleanup(SetReplayCheckLoggerForTest(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level}))))
	return &logs
}

func TestLogReplayCheckListsAFewMismatches(t *testing.T) {
	logs := captureReplayCheckLogs(t, slog.LevelInfo)
	logReplayCheck(7, nil, nil)
	logReplayCheck(8, nil, errUpgradeInBlock)
	require.Empty(t, logs.String(), "a block without mismatches is logged above debug level")

	var mismatches []replayMismatch
	for i := range maxListedMismatches + 3 {
		mismatches = append(mismatches, replayMismatch{
			kind: replayMismatchBalance, subject: fmt.Sprintf("account%d", i), tx: i, replayed: "1wei", committed: "2wei",
		})
	}
	logReplayCheck(9, mismatches, nil)
	require.Equal(t, 1, strings.Count(logs.String(), "\n"))
	require.Contains(t, logs.String(), "level=WARN")
	require.Contains(t, logs.String(), "height=9")
	require.Contains(t, logs.String(), "omitted=3")
	require.Equal(t, maxListedMismatches, strings.Count(logs.String(), "balance of account"))
	require.Contains(t, logs.String(), "balance of account4, tx 4: replayed 1wei, committed 2wei")
}

func TestLogReplayCheckLogsSkipsQuietly(t *testing.T) {
	logs := captureReplayCheckLogs(t, slog.LevelDebug)
	logReplayCheck(8, nil, errUpgradeInBlock)
	require.Contains(t, logs.String(), "level=DEBUG")
	require.Contains(t, logs.String(), "height=8 reason=upgrade")
}

func TestSameOutcome(t *testing.T) {
	log := func(change func(*types.Log)) *types.Log {
		l := &types.Log{Address: "0x01", Topics: []string{"0x02", "0x03"}, Data: []byte{4}}
		change(l)
		return l
	}
	receipt := func(logs ...*types.Log) *types.Receipt { return &types.Receipt{Status: 1, GasUsed: 21000, Logs: logs} }
	same := log(func(*types.Log) {})
	reference := receipt(same)

	outsideEVM := log(func(l *types.Log) { l.Synthetic, l.Address = true, "0x05" })
	for name, other := range map[string]*types.Receipt{
		"equal":                 receipt(log(func(*types.Log) {})),
		"log index":             receipt(log(func(l *types.Log) { l.Index = 9 })),
		"log from outside EVM":  receipt(outsideEVM, same),
		"fields not of the EVM": {Status: 1, GasUsed: 21000, Logs: reference.Logs, EffectiveGasPrice: 5, From: "0x06"},
	} {
		require.True(t, sameOutcome(reference, other), name)
		require.Equal(t, describeOutcome(reference), describeOutcome(other), name)
	}
	for name, other := range map[string]*types.Receipt{
		"status":      {Status: 0, GasUsed: 21000, Logs: reference.Logs},
		"gas used":    {Status: 1, GasUsed: 21001, Logs: reference.Logs},
		"no log":      receipt(),
		"two logs":    receipt(same, same),
		"log address": receipt(log(func(l *types.Log) { l.Address = "0x07" })),
		"log topics":  receipt(log(func(l *types.Log) { l.Topics = []string{"0x02"} })),
		"log data":    receipt(log(func(l *types.Log) { l.Data = nil })),
	} {
		require.False(t, sameOutcome(reference, other), name)
		require.NotEqual(t, describeOutcome(reference), describeOutcome(other), name)
	}
	require.Equal(t, "status=0 gasUsed=0 logs=0", describeOutcome(&types.Receipt{}))
}

func TestHeldUnder(t *testing.T) {
	addr := bytes.Repeat([]byte{7}, 32)
	held, ok := heldUnder(append(banktypes.CreateAccountBalancesPrefix(addr), "factory/x/y"...))
	require.True(t, ok)
	require.Equal(t, holding{addr: string(addr), denom: "factory/x/y"}, held)
	native := holding{addr: string(addr), denom: weiDenom}
	held, ok = heldUnder(append(banktypes.CreateAccountBalancesPrefix(addr), sdk.MustGetBaseDenom()...))
	require.True(t, ok)
	require.Equal(t, native, held)
	held, ok = heldUnder(append(bytes.Clone(banktypes.WeiBalancesPrefix), addr...))
	require.True(t, ok)
	require.Equal(t, native, held)
	for _, key := range [][]byte{nil, {}, banktypes.BalancesPrefix, banktypes.WeiBalancesPrefix, banktypes.CreateAccountBalancesPrefix(addr), banktypes.SupplyKey, {0xff, 1, 2}} {
		_, ok := heldUnder(key)
		require.False(t, ok, "%x", key)
	}
}

func TestMovedByEvents(t *testing.T) {
	a, b := sdk.AccAddress(bytes.Repeat([]byte{1}, 20)), sdk.AccAddress(bytes.Repeat([]byte{2}, 20))
	coins := sdk.NewCoins(sdk.NewCoin(sdk.MustGetBaseDenom(), sdk.NewInt(3)), sdk.NewCoin("ufoo", sdk.NewInt(4)))
	events := sdk.Events{
		banktypes.NewCoinSpentEvent(a, coins), banktypes.NewCoinReceivedEvent(b, coins),
		banktypes.NewWeiSpentEvent(b, sdk.NewInt(5)), banktypes.NewWeiReceivedEvent(a, sdk.NewInt(5)),
		sdk.NewEvent("transfer", sdk.NewAttribute(sdk.AttributeKeyAmount, "not an amount")),
	}
	moved, err := movedByEvents(events.ToABCIEvents())
	require.NoError(t, err)
	require.Equal(t, map[holding]string{
		{string(a), weiDenom}: "-2999999999995", {string(a), "ufoo"}: "-4",
		{string(b), weiDenom}: "2999999999995", {string(b), "ufoo"}: "4",
	}, amountStrings(moved))

	for _, event := range []sdk.Event{
		sdk.NewEvent(banktypes.EventTypeWeiSpent, sdk.NewAttribute(banktypes.AttributeKeySpender, a.String()), sdk.NewAttribute(sdk.AttributeKeyAmount, "x")),
		sdk.NewEvent(banktypes.EventTypeCoinSpent, sdk.NewAttribute(banktypes.AttributeKeySpender, a.String()), sdk.NewAttribute(sdk.AttributeKeyAmount, "?")),
		sdk.NewEvent(banktypes.EventTypeCoinReceived, sdk.NewAttribute(banktypes.AttributeKeyReceiver, "x"), sdk.NewAttribute(sdk.AttributeKeyAmount, "1usei")),
	} {
		_, err := movedByEvents([]abci.Event{abci.Event(event)})
		require.Error(t, err)
	}
}

func amountStrings(moved map[holding]*big.Int) map[holding]string {
	amounts := map[holding]string{}
	for held, amount := range moved {
		amounts[held] = amount.String()
	}
	return amounts
}

// TestWriteRecorderActsLikeItsStore ensures the recorder sees every write that reaches it and changes none.
func TestWriteRecorderActsLikeItsStore(t *testing.T) {
	key := storetypes.NewKVStoreKey("bank")
	newLayer := func() *cachekv.Store {
		return cachekv.NewStore(dbadapter.Store{DB: dbm.NewMemDB()}, key, storetypes.DefaultCacheSizeLimit)
	}
	plain, recorder := newLayer(), &writeRecorder{Store: newLayer()}
	for _, store := range []storetypes.CacheKVStore{plain, recorder} {
		store.Set([]byte("a"), []byte("1"))
		recorder.tx = 1
		for _, child := range []storetypes.CacheWrap{store.CacheWrap(key), cachekv.NewStore(store, key, storetypes.DefaultCacheSizeLimit)} {
			layer := child.(storetypes.CacheKVStore)
			layer.Set([]byte("b"), []byte("2"))
			layer.Set([]byte("b"), []byte("3"))
			layer.Delete([]byte("a"))
			layer.Write()
			recorder.tx++
		}
		recorder.tx = 0
	}
	require.Equal(t, []recordedWrite{{"a", 0}, {"a", 1}, {"b", 1}, {"a", 2}, {"b", 2}}, recorder.writes)
	for _, name := range []string{"a", "b", "c"} {
		require.Equal(t, plain.Get([]byte(name)), recorder.Get([]byte(name)))
	}
}
