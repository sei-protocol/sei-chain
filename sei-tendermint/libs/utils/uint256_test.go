package utils_test

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestUint256FromBig(t *testing.T) {
	max := *new(uint256.Int).SetAllOne()
	for _, tc := range []struct {
		name  string
		value *big.Int
		want  uint256.Int
		ok    bool
	}{
		{name: "nil", ok: true},
		{name: "zero", value: new(big.Int), ok: true},
		{name: "positive", value: big.NewInt(42), want: *uint256.NewInt(42), ok: true},
		{name: "maximum", value: max.ToBig(), want: max, ok: true},
		{name: "negative", value: big.NewInt(-1)},
		{name: "negative maximum", value: new(big.Int).Neg(max.ToBig())},
		{name: "overflow", value: new(big.Int).Lsh(big.NewInt(1), 256)},
		{name: "overflow with low bits", value: new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(42))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var original *big.Int
			if tc.value != nil {
				original = new(big.Int).Set(tc.value)
			}
			got, ok := utils.Uint256FromBig(tc.value)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
			require.Equal(t, original, tc.value)
		})
	}
}
