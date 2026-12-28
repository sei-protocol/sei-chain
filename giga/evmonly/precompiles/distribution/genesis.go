package distribution

import (
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
)

// Genesis is the state distribution starts with: its params and the token
// release schedule it mints by, empty on a chain that mints nothing.
type Genesis struct {
	Params          chainparams.Distribution
	ReleaseSchedule []ReleasePeriod
}

// Validate checks g's params and, when g has one, its release schedule.
func (g Genesis) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	if len(g.ReleaseSchedule) == 0 {
		return nil
	}
	return checkSchedule(g.ReleaseSchedule)
}

// WriteGenesis writes g's params and release schedule, with minting starting
// at now, as WriteDistribution and WriteReleaseSchedule do. It must come
// before staking's genesis, whose validators the Hooks only keep records for
// once distribution's params are written.
func WriteGenesis(state precompiles.State, g Genesis, now uint64) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := chainparams.WriteDistribution(state, g.Params); err != nil {
		return err
	}
	if len(g.ReleaseSchedule) == 0 {
		return nil
	}
	return WriteReleaseSchedule(state, g.ReleaseSchedule, now)
}
