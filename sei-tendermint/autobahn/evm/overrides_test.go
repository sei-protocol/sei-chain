package evm

import (
	"math"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/export"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestCallOverridesBlockContextTime(t *testing.T) {
	base := vm.BlockContext{Time: 1_700_000_000, SeiTimeNano: 1_700_000_000_123_456_789}

	t.Run("no time override keeps the nanoseconds", func(t *testing.T) {
		got, err := CallOverrides{Block: utils.Some(export.BlockOverrides{})}.BlockContext(base)
		require.NoError(t, err)
		require.Equal(t, base.Time, got.Time)
		require.Equal(t, base.SeiTimeNano, got.SeiTimeNano)
	})

	t.Run("time override sets the nanoseconds to that second", func(t *testing.T) {
		seconds := hexutil.Uint64(1_800_000_000)
		got, err := CallOverrides{Block: utils.Some(export.BlockOverrides{Time: &seconds})}.BlockContext(base)
		require.NoError(t, err)
		require.Equal(t, uint64(1_800_000_000), got.Time)
		require.Equal(t, uint64(1_800_000_000)*uint64(time.Second), got.SeiTimeNano)
	})

	t.Run("time override past the nanosecond range is rejected", func(t *testing.T) {
		seconds := hexutil.Uint64(math.MaxUint64/uint64(time.Second) + 1)
		_, err := CallOverrides{Block: utils.Some(export.BlockOverrides{Time: &seconds})}.BlockContext(base)
		require.Error(t, err)
	})
}
