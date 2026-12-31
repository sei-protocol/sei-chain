package blockinfo

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

// maxBaseFee is the largest base fee that fits in 256 bits.
var maxBaseFee = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

func TestBaseFeeRoundTrips(t *testing.T) {
	for _, fee := range []*big.Int{new(big.Int), big.NewInt(1_000_000_007), maxBaseFee} {
		data, err := SerializeBaseFee(fee)
		require.NoError(t, err)
		require.Equal(t, blockInfoSerializationVersion, data[0])
		decoded, err := DeserializeBaseFee(data)
		require.NoError(t, err)
		require.Zero(t, fee.Cmp(decoded), "fee %s", fee)
	}
}

func TestSerializeBaseFeeRejectsAFeeOutsideUint256(t *testing.T) {
	for name, fee := range map[string]*big.Int{
		"nil":      nil,
		"negative": big.NewInt(-1),
		"too wide": new(big.Int).Add(maxBaseFee, big.NewInt(1)),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := SerializeBaseFee(fee)
			require.Error(t, err)
		})
	}
}

func TestGasRoundTrips(t *testing.T) {
	for _, gas := range []uint64{0, 21_000, 1<<64 - 1} {
		decoded, err := DeserializeGas(SerializeGas(gas))
		require.NoError(t, err)
		require.Equal(t, gas, decoded)
	}
}

func TestScheduledBaseFeesRoundTrip(t *testing.T) {
	for _, fees := range [][]*big.Int{{}, {big.NewInt(7)}, {big.NewInt(1), maxBaseFee, new(big.Int)}} {
		data, err := SerializeScheduledBaseFees(fees)
		require.NoError(t, err)
		decoded, err := DeserializeScheduledBaseFees(data)
		require.NoError(t, err)
		require.Len(t, decoded, len(fees))
		for i := range fees {
			require.Zero(t, fees[i].Cmp(decoded[i]), "fee %d", i)
		}
	}
	_, err := SerializeScheduledBaseFees([]*big.Int{big.NewInt(1), nil})
	require.Error(t, err)
}

func TestDeserializeBaseFeeRejectsMalformedValues(t *testing.T) {
	valid, err := SerializeBaseFee(big.NewInt(9))
	require.NoError(t, err)
	for name, data := range malformedVariants(valid) {
		t.Run(name, func(t *testing.T) {
			_, err := DeserializeBaseFee(data)
			require.Error(t, err)
		})
	}
}

func TestDeserializeGasRejectsMalformedValues(t *testing.T) {
	for name, data := range malformedVariants(SerializeGas(9)) {
		t.Run(name, func(t *testing.T) {
			_, err := DeserializeGas(data)
			require.Error(t, err)
		})
	}
}

func TestDeserializeScheduledBaseFeesRejectsMalformedValues(t *testing.T) {
	valid, err := SerializeScheduledBaseFees([]*big.Int{big.NewInt(9)})
	require.NoError(t, err)
	for name, data := range malformedVariants(valid) {
		t.Run(name, func(t *testing.T) {
			_, err := DeserializeScheduledBaseFees(data)
			require.Error(t, err)
		})
	}
}

// malformedVariants returns copies of a valid value broken in each way a decoder must reject.
func malformedVariants(valid []byte) map[string][]byte {
	unknownVersion := append([]byte{blockInfoSerializationVersion + 1}, valid[1:]...)
	return map[string][]byte{
		"empty":           nil,
		"unknown version": unknownVersion,
		"truncated":       valid[:len(valid)-1],
		"oversized":       append(append([]byte(nil), valid...), 0),
	}
}

func TestMiscChangesRecordEveryField(t *testing.T) {
	info := BlockInfo{
		BaseFee:           big.NewInt(100),
		GasUsed:           21_000,
		GasLimit:          30_000_000,
		ScheduledBaseFees: []*big.Int{big.NewInt(110), big.NewInt(120)},
	}
	changes, err := info.MiscChanges()
	require.NoError(t, err)
	values := map[string][]byte{}
	for _, change := range changes {
		require.Equal(t, BlockInfoModule, change.Module)
		require.False(t, change.Delete)
		values[string(change.Key)] = change.Value
	}
	require.Len(t, values, 4)

	baseFee, err := DeserializeBaseFee(values[string(BaseFeeKey)])
	require.NoError(t, err)
	require.Equal(t, info.BaseFee, baseFee)
	gasUsed, err := DeserializeGas(values[string(GasUsedKey)])
	require.NoError(t, err)
	require.Equal(t, info.GasUsed, gasUsed)
	gasLimit, err := DeserializeGas(values[string(GasLimitKey)])
	require.NoError(t, err)
	require.Equal(t, info.GasLimit, gasLimit)
	scheduled, err := DeserializeScheduledBaseFees(values[string(ScheduledBaseFeesKey)])
	require.NoError(t, err)
	require.Equal(t, info.ScheduledBaseFees, scheduled)
}
