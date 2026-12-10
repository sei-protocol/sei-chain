package types

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestValidatorAddrConvRoundTrips(t *testing.T) {
	rng := utils.TestRng()
	for range 5 {
		require.NoError(t, ValidatorAddrConv.Test(GenValidatorAddrAnnouncement(rng).ValidatorAddr))
	}
}
