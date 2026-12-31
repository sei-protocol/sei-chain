package evmonlyapp

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/blockinfo"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// fakeBlockInfoStore is a live state store at version holding the block info values in values. It embeds
// LiveStateStore without implementing it, so any other method panics.
type fakeBlockInfoStore struct {
	gigatypes.LiveStateStore
	version int64
	// The block info values, keyed by string(key).
	values map[string][]byte
}

func (s fakeBlockInfoStore) Version() int64 { return s.version }

func (s fakeBlockInfoStore) Get(module string, key []byte) ([]byte, bool) {
	if module != blockinfo.BlockInfoModule {
		return nil, false
	}
	value, found := s.values[string(key)]
	return value, found
}

// storeOf returns a store at the cursor's height holding the block info it records for a block that used gasUsed.
func storeOf(t *testing.T, cursor evmOnlyCursor, gasUsed uint64) fakeBlockInfoStore {
	t.Helper()
	info := cursor.blockInfo(gasUsed)
	changes, err := info.MiscChanges()
	require.NoError(t, err)
	values := map[string][]byte{}
	for _, change := range changes {
		require.Equal(t, blockinfo.BlockInfoModule, change.Module)
		values[string(change.Key)] = change.Value
	}
	return fakeBlockInfoStore{version: cursor.height, values: values}
}

// A cursor resumes from the block info its block records, for every lag from the fewest base fees to the most.
func TestEVMOnlyCursorResumesFromItsBlockInfo(t *testing.T) {
	for _, fees := range []int{2, int(chainparams.MaxBaseFeeLag) + 1} {
		cursor := evmOnlyCursor{height: 7, gasLimit: 0x1112131415161718, baseFees: make(evmOnlyBaseFees, fees)}
		for i := range cursor.baseFees {
			cursor.baseFees[i].SetUint64(uint64(i) + 1) //nolint:gosec // G115: i is a small index.
		}

		loaded, err := loadEVMOnlyCursor(storeOf(t, cursor, 21_000))

		require.NoError(t, err)
		require.Equal(t, utils.Some(cursor), loaded)
	}
}

// A store with no block committed has no cursor to resume.
func TestEVMOnlyCursorIsNoneBeforeTheFirstBlock(t *testing.T) {
	for name, store := range map[string]fakeBlockInfoStore{
		"empty":          {version: 0},
		"no block info":  {version: 3, values: map[string][]byte{}},
		"version 0 info": storeOf(t, evmOnlyCursor{height: 0, baseFees: make(evmOnlyBaseFees, 2)}, 0),
	} {
		t.Run(name, func(t *testing.T) {
			loaded, err := loadEVMOnlyCursor(store)
			require.NoError(t, err)
			require.False(t, loaded.IsPresent())
		})
	}
}

func TestEVMOnlyCursorRejectsMalformedBlockInfo(t *testing.T) {
	valid := evmOnlyCursor{height: 1, baseFees: make(evmOnlyBaseFees, 3)}
	noScheduledFees, err := blockinfo.SerializeScheduledBaseFees(nil)
	require.NoError(t, err)
	tooManyFees := make([]*big.Int, int(chainparams.MaxBaseFeeLag)+1)
	for i := range tooManyFees {
		tooManyFees[i] = big.NewInt(1)
	}
	tooManyScheduledFees, err := blockinfo.SerializeScheduledBaseFees(tooManyFees)
	require.NoError(t, err)
	validBaseFee := storeOf(t, valid, 0).values[string(blockinfo.BaseFeeKey)]

	for name, override := range map[string]struct {
		key []byte
		// The value stored under key, or nil to remove it.
		value []byte
	}{
		"no gas limit":                 {key: blockinfo.GasLimitKey},
		"no scheduled base fees":       {key: blockinfo.ScheduledBaseFeesKey},
		"zero scheduled base fees":     {key: blockinfo.ScheduledBaseFeesKey, value: noScheduledFees},
		"too many scheduled base fees": {key: blockinfo.ScheduledBaseFeesKey, value: tooManyScheduledFees},
		"truncated base fee":           {key: blockinfo.BaseFeeKey, value: validBaseFee[:len(validBaseFee)-1]},
	} {
		t.Run(name, func(t *testing.T) {
			store := storeOf(t, valid, 0)
			delete(store.values, string(override.key))
			if override.value != nil {
				store.values[string(override.key)] = override.value
			}
			_, err := loadEVMOnlyCursor(store)
			require.Error(t, err)
		})
	}
}

// The next block's cursor keeps the base fees this one set, and appends the one the next block's
// gas use sets. Gas used at height h sets the base fee of height h+2.
func TestEVMOnlyCursorNextBaseFeesLagsGasUseByTwoBlocks(t *testing.T) {
	cursor := evmOnlyCursor{
		baseFees: evmOnlyBaseFees{
			*uint256.NewInt(110_000_000_000), *uint256.NewInt(120_000_000_000), *uint256.NewInt(130_000_000_000),
		},
	}
	rules := genesisBaseFeeRules()
	const gasUsed = 21_000_000
	const gasLimit = 30_000_000

	next := cursor.nextBaseFees(rules, gasUsed, gasLimit)

	require.Equal(t, evmOnlyBaseFees{
		cursor.baseFees[1],
		cursor.baseFees[2],
		rules.step.NextBaseFee(cursor.baseFees[2], gasUsed, gasLimit),
	}, next)
	require.Equal(t, cursor.baseFees[0].ToBig(), cursor.baseFee())
	require.Equal(t, cursor.baseFees[1].ToBig(), cursor.nextBaseFee())
	require.Equal(t, cursor.baseFees[2].ToBig(), cursor.highestScheduledBaseFee())
}

// A block prepared ahead of its turn gets the base fee the cursor set for its height, and one past
// the blocks the cursor sets a base fee for gets the last it set.
func TestEVMOnlyCursorScheduledBaseFee(t *testing.T) {
	cursor := evmOnlyCursor{
		height:   10,
		baseFees: evmOnlyBaseFees{*uint256.NewInt(100), *uint256.NewInt(200), *uint256.NewInt(300)},
	}
	for height, want := range map[int64]int64{10: 100, 11: 200, 12: 300, 13: 300} {
		require.Equal(t, big.NewInt(want), cursor.scheduledBaseFee(height), "height %d", height)
	}
}

// An update that would set a base fee below the minimum fee sets the minimum instead.
func TestEVMOnlyCursorNextBaseFeesStopsAtTheMinimumFee(t *testing.T) {
	rules := genesisBaseFeeRules()
	minimum := rules.step.MinBaseFee
	aboveMin := *new(uint256.Int).AddUint64(&minimum, 1)
	cursor := evmOnlyCursor{baseFees: evmOnlyBaseFees{aboveMin, aboveMin, aboveMin}}
	const gasLimit = 30_000_000
	unfloored := rules.step
	unfloored.MinBaseFee.Clear()
	lowered := unfloored.NextBaseFee(aboveMin, 0, gasLimit)
	require.True(t, lowered.Lt(&minimum))

	next := cursor.nextBaseFees(rules, 0, gasLimit)

	require.Equal(t, evmOnlyBaseFees{aboveMin, aboveMin, minimum}, next)
}

// A raised lag holds the last base fee set for each block no gas use sets, then sets the one the
// next block's gas use sets, now the raised lag after it.
func TestEVMOnlyCursorNextBaseFeesFillsARaisedLag(t *testing.T) {
	a, b, c := *uint256.NewInt(110_000_000_000), *uint256.NewInt(120_000_000_000), *uint256.NewInt(130_000_000_000)
	cursor := evmOnlyCursor{baseFees: evmOnlyBaseFees{a, b, c}}
	rules := genesisBaseFeeRules()
	rules.lag = 4
	const gasUsed = 21_000_000
	const gasLimit = 30_000_000

	next := cursor.nextBaseFees(rules, gasUsed, gasLimit)

	require.Equal(t, evmOnlyBaseFees{b, c, c, c, rules.step.NextBaseFee(c, gasUsed, gasLimit)}, next)

	// A held base fee is never below the minimum fee, and the one the gas use sets moves from it.
	minimum := *uint256.NewInt(140_000_000_000)
	rules.step.MinBaseFee = minimum
	next = cursor.nextBaseFees(rules, gasLimit, gasLimit)
	require.Equal(t, evmOnlyBaseFees{b, c, minimum, minimum, rules.step.NextBaseFee(minimum, gasLimit, gasLimit)}, next)
	require.True(t, minimum.Lt(&next[4]), "a full block raises the base fee above the held minimum")
}

// A lowered lag sets no base fee, ignoring the gas use, until the ones already set cover fewer
// blocks than the lag, so none of them changes.
func TestEVMOnlyCursorNextBaseFeesRunsDownALoweredLag(t *testing.T) {
	fees := evmOnlyBaseFees{
		*uint256.NewInt(110_000_000_000), *uint256.NewInt(120_000_000_000), *uint256.NewInt(130_000_000_000),
		*uint256.NewInt(140_000_000_000), *uint256.NewInt(150_000_000_000),
	}
	cursor := evmOnlyCursor{baseFees: fees}
	rules := genesisBaseFeeRules()
	rules.lag = 2
	const gasLimit = 30_000_000

	cursor.baseFees = cursor.nextBaseFees(rules, gasLimit, gasLimit)
	require.Equal(t, fees[1:], cursor.baseFees)
	cursor.baseFees = cursor.nextBaseFees(rules, gasLimit, gasLimit)
	require.Equal(t, fees[2:], cursor.baseFees)
	const gasUsed = 21_000_000
	cursor.baseFees = cursor.nextBaseFees(rules, gasUsed, gasLimit)
	require.Equal(t, evmOnlyBaseFees{fees[3], fees[4], rules.step.NextBaseFee(fees[4], gasUsed, gasLimit)}, cursor.baseFees)
}
