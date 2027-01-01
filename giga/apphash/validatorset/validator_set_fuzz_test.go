package validatorset

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// FuzzDeserializeValidatorSet requires DeserializeValidatorSet() never to panic, and every validator set it accepts
// to serialize back to the same bytes.
func FuzzDeserializeValidatorSet(f *testing.F) {
	for count := 1; count <= 4; count++ {
		weights := make([]uint64, count)
		for i := range weights {
			weights[i] = uint64(i + 1) //nolint:gosec // G115 - i is small
		}
		epoch := uint64(count) //nolint:gosec // G115 - count is small
		f.Add(testValidatorSet(f, epoch, testSigners(1, count), weights).Serialize())
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		set, err := DeserializeValidatorSet(data)
		if err != nil {
			return
		}
		require.Equal(t, data, set.Serialize())
		require.GreaterOrEqual(t, set.TotalWeight(), set.Quorum())
	})
}
