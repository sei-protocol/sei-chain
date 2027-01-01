package state_test

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/state"
	"github.com/stretchr/testify/require"
)

func TestDiscardUnfinalisedForTracer(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	key, val := common.HexToHash("0x1"), common.HexToHash("0x2")

	for _, tc := range []struct {
		name      string
		finish    func(*state.DBImpl)
		discarded bool
	}{
		{"finalised", func(db *state.DBImpl) { db.Finalise(params.Rules{}) }, false},
		{"not finalised", func(*state.DBImpl) {}, true},
		{"not finalised, already reverted", func(db *state.DBImpl) { db.RevertToSnapshot(0) }, true},
		{"finalised, then reverted", func(db *state.DBImpl) {
			db.Finalise(params.Rules{})
			db.RevertToSnapshot(0)
		}, true},
		{"finalised with an error", func(db *state.DBImpl) {
			_, broke := testkeeper.MockAddressPair()
			db.SubBalance(broke, uint256.NewInt(1), tracing.BalanceChangeTransfer)
			require.Error(t, db.Err())
			db.Finalise(params.Rules{})
		}, true},
	} {
		for reset, begin := range map[string]func(*state.DBImpl){
			"flush":    (*state.DBImpl).CleanupForTracer,
			"no flush": (*state.DBImpl).ResetForTracer,
		} {
			t.Run(tc.name+"/"+reset, func(t *testing.T) {
				_, prior := testkeeper.MockAddressPair()
				_, current := testkeeper.MockAddressPair()
				_, replayed := testkeeper.MockAddressPair()
				db := state.NewDBImpl(testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now()), k, true)

				begin(db)
				db.SetState(prior, key, val)
				db.Finalise(params.Rules{})
				shared := db.Copy()

				begin(db)
				db.SetState(current, key, val)
				db.Snapshot()
				db.SetNonce(current, 7, tracing.NonceChangeUnspecified)
				tc.finish(db)

				require.Equal(t, tc.discarded, db.DiscardUnfinalisedForTracer())
				require.NoError(t, db.Err())
				require.Equal(t, val, db.GetState(prior, key))
				if tc.discarded {
					require.Equal(t, common.Hash{}, db.GetState(current, key))
					require.Zero(t, db.GetNonce(current))
				} else {
					require.Equal(t, val, db.GetState(current, key))
					require.Equal(t, uint64(7), db.GetNonce(current))
				}

				// Writes made after the discard carry into the next transaction only.
				k.SetState(db.Ctx(), replayed, key, val)
				begin(db)
				require.Equal(t, val, db.GetState(replayed, key))
				require.Equal(t, val, db.GetState(prior, key))
				if reset == "no flush" {
					require.Equal(t, common.Hash{}, shared.GetState(replayed, key))
				}
			})
		}
	}
}
