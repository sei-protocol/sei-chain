package types

import (
	"fmt"

	"github.com/spf13/cast"
)

const (
	// FlagSeiAmsterdamTime activates SeiAmsterdam, and Osaka with it.
	FlagSeiAmsterdamTime = "evm.sei_amsterdam_time"
	// FlagOsakaTime activates Osaka before SeiAmsterdam.
	FlagOsakaTime = "evm.osaka_time"
)

// AppOptions is the app.toml lookup ReadForkTimes reads from.
type AppOptions interface {
	Get(string) interface{}
}

// ForkTimes are the activation timestamps of the EVM forks a binary ships. A
// negative time disables the fork.
type ForkTimes struct {
	OsakaTime        int64
	SeiAmsterdamTime int64
}

// defaultForkTimes holds the activation times config.go declares, before Apply changes them.
var defaultForkTimes = ForkTimes{OsakaTime: OsakaTime, SeiAmsterdamTime: SeiAmsterdamTime}

// DefaultForkTimes returns the activation times this binary uses when app.toml
// sets none.
func DefaultForkTimes() ForkTimes {
	return defaultForkTimes
}

// ReadForkTimes resolves the fork activation times from app.toml. Osaka
// activates with SeiAmsterdam: an absent osaka_time follows sei_amsterdam_time,
// and osaka_time is set only to activate Osaka earlier, or alone with
// sei_amsterdam_time = -1. With neither key set, both keep the binary default.
func ReadForkTimes(opts AppOptions) (ForkTimes, error) {
	times := DefaultForkTimes()
	seiAmsterdamSet := false
	if v := opts.Get(FlagSeiAmsterdamTime); v != nil {
		t, err := cast.ToInt64E(v)
		if err != nil {
			return times, fmt.Errorf("%s: %w", FlagSeiAmsterdamTime, err)
		}
		times.SeiAmsterdamTime = t
		seiAmsterdamSet = true
	}
	if v := opts.Get(FlagOsakaTime); v != nil {
		t, err := cast.ToInt64E(v)
		if err != nil {
			return times, fmt.Errorf("%s: %w", FlagOsakaTime, err)
		}
		times.OsakaTime = t
	} else if seiAmsterdamSet {
		times.OsakaTime = times.SeiAmsterdamTime
	}
	return times, times.Validate()
}

// Validate refuses a SeiAmsterdam activation without Osaka active at or before it.
func (f ForkTimes) Validate() error {
	if f.SeiAmsterdamTime < 0 {
		return nil
	}
	if f.OsakaTime < 0 || f.SeiAmsterdamTime < f.OsakaTime {
		return fmt.Errorf("%s (%d) must not activate before %s (%d)",
			FlagSeiAmsterdamTime, f.SeiAmsterdamTime, FlagOsakaTime, f.OsakaTime)
	}
	return nil
}

// Apply sets the activation times DefaultChainConfig reports.
func (f ForkTimes) Apply() {
	OsakaTime = f.OsakaTime
	SeiAmsterdamTime = f.SeiAmsterdamTime
}
