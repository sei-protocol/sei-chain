package types_test

import (
	"testing"

	gigaevmtypes "github.com/sei-protocol/sei-chain/giga/deps/xevm/types"
	"github.com/sei-protocol/sei-chain/testutil/configtest"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestReadForkTimes(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts configtest.AppOpts
		want types.ForkTimes
		err  bool
	}{
		{name: "absent keeps the binary default", opts: configtest.AppOpts{}, want: types.DefaultForkTimes()},
		{
			name: "only osaka",
			opts: configtest.AppOpts{types.FlagOsakaTime: int64(100), types.FlagSeiAmsterdamTime: int64(-1)},
			want: types.ForkTimes{OsakaTime: 100, SeiAmsterdamTime: -1},
		},
		{
			name: "osaka follows sei_amsterdam",
			opts: configtest.AppOpts{types.FlagSeiAmsterdamTime: int64(100)},
			want: types.ForkTimes{OsakaTime: 100, SeiAmsterdamTime: 100},
		},
		{
			name: "osaka follows a disabled sei_amsterdam",
			opts: configtest.AppOpts{types.FlagSeiAmsterdamTime: int64(-1)},
			want: types.ForkTimes{OsakaTime: -1, SeiAmsterdamTime: -1},
		},
		{
			name: "both disabled",
			opts: configtest.AppOpts{types.FlagOsakaTime: int64(-1), types.FlagSeiAmsterdamTime: int64(-1)},
			want: types.ForkTimes{OsakaTime: -1, SeiAmsterdamTime: -1},
		},
		{
			name: "sei_amsterdam at osaka",
			opts: configtest.AppOpts{types.FlagOsakaTime: int64(100), types.FlagSeiAmsterdamTime: int64(100)},
			want: types.ForkTimes{OsakaTime: 100, SeiAmsterdamTime: 100},
		},
		{
			name: "sei_amsterdam after osaka",
			opts: configtest.AppOpts{types.FlagOsakaTime: int64(100), types.FlagSeiAmsterdamTime: int64(200)},
			want: types.ForkTimes{OsakaTime: 100, SeiAmsterdamTime: 200},
		},
		{
			name: "string values cast",
			opts: configtest.AppOpts{types.FlagOsakaTime: "100", types.FlagSeiAmsterdamTime: "200"},
			want: types.ForkTimes{OsakaTime: 100, SeiAmsterdamTime: 200},
		},
		{
			name: "osaka does not imply sei_amsterdam",
			opts: configtest.AppOpts{types.FlagOsakaTime: int64(100)},
			err:  true, // the default SeiAmsterdam time precedes it
		},
		{
			name: "sei_amsterdam with osaka disabled",
			opts: configtest.AppOpts{types.FlagOsakaTime: int64(-1), types.FlagSeiAmsterdamTime: int64(100)},
			err:  true,
		},
		{
			name: "sei_amsterdam before osaka",
			opts: configtest.AppOpts{types.FlagOsakaTime: int64(200), types.FlagSeiAmsterdamTime: int64(100)},
			err:  true,
		},
		{name: "malformed osaka_time", opts: configtest.AppOpts{types.FlagOsakaTime: "soon"}, err: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := types.ReadForkTimes(tc.opts)
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestGigaForkTimeDefaultsMatch pins the giga EVM's default fork times to the
// V2 defaults, since app.toml values are applied to both.
func TestGigaForkTimeDefaultsMatch(t *testing.T) {
	require.Equal(t, types.DefaultForkTimes(), types.ForkTimes{
		OsakaTime:        gigaevmtypes.OsakaTime,
		SeiAmsterdamTime: gigaevmtypes.SeiAmsterdamTime,
	})
}
