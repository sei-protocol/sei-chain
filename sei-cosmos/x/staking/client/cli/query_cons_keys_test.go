package cli

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/module/testutil"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

func TestDurationInWords(t *testing.T) {
	const day = 24 * time.Hour
	for want, d := range map[string]time.Duration{
		"0 seconds":               0,
		"1 second":                time.Second,
		"1.5 seconds":             1500 * time.Millisecond,
		"1 minute and 30 seconds": 90 * time.Second,
		"1 day":                   day,
		"3 weeks":                 21 * day,
		"3 weeks and 1 day":       22 * day,
		"3 weeks, 2 days, 12 hours, 24 minutes, and 4 seconds": 23*day + 12*time.Hour + 24*time.Minute + 4*time.Second,
	} {
		require.Equal(t, want, durationInWords(d))
	}
}

func TestPrintKeyTransition(t *testing.T) {
	res := &types.QueryKeyTransitionResponse{
		Scheduled:           &types.KeyTransition{PubKeyTypes: []string{"ml_dsa_65"}, SwitchTime: time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)},
		AllowedPubKeyTypes:  []string{"ed25519"},
		EffectiveNotice:     22 * 24 * time.Hour,
		EarliestRemovalTime: time.Date(2027, 1, 20, 22, 10, 0, 0, time.UTC),
	}
	printed := func(format string) string {
		var out bytes.Buffer
		clientCtx := client.Context{OutputFormat: format, Output: &out}.WithCodec(testutil.MakeTestEncodingConfig().Codec)
		require.NoError(t, printKeyTransition(clientCtx, res))
		return out.String()
	}
	require.Equal(t, `allowed_pub_key_types:
- ed25519
earliest_removal_time: "2027-01-20T22:10:00Z"
effective_notice: 3 weeks and 1 day
key_commit_cutoff_height: "0"
scheduled:
  pub_key_types:
  - ml_dsa_65
  switch_time: "2027-03-01T00:00:00Z"
  widened: false
`, printed("text"))
	require.Contains(t, printed("json"), `"effective_notice":"1900800s"`)
	res.Scheduled = nil
	require.Contains(t, printed("text"), "scheduled: null\n")
}
