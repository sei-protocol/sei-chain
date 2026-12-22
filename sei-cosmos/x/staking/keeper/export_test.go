package keeper

import (
	"bytes"
	"log/slog"
	"time"

	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

type KeyTransitionOutlook = keyTransitionOutlook

const (
	OutlookUnaffected    = outlookUnaffected
	OutlookUnknown       = outlookUnknown
	OutlookSwitchHeld    = outlookSwitchHeld
	OutlookSwitchNotHeld = outlookSwitchNotHeld
	OutlookJailCutoff    = outlookJailCutoff
	OutlookJailNoKey     = outlookJailNoKey
)

// KeyTransitionOutlook returns what t will do to this node's validator, and the
// committed key it concerns.
func (k Keeper) KeyTransitionOutlook(ctx sdk.Context, t types.KeyTransition) (KeyTransitionOutlook, cryptotypes.PubKey, error) {
	outlook, _, key, err := k.keyTransitionOutlook(ctx, t)
	return outlook, key.pk, err
}

// ReadinessLogDue reports whether the readiness log of a node holding no keys
// is due at each of blockTimes in turn.
func ReadinessLogDue(blockTimes ...time.Time) []bool {
	l := &localConsKeys{}
	due := make([]bool, len(blockTimes))
	for i, bt := range blockTimes {
		due[i] = l.readinessLogDue(bt)
	}
	return due
}

// LogKeyTransitionReadiness logs how t affects this node's validator and
// returns what it logged.
func (k Keeper) LogKeyTransitionReadiness(ctx sdk.Context, t types.KeyTransition) string {
	var buf bytes.Buffer
	saved := logger
	logger = slog.New(slog.NewTextHandler(&buf, nil))
	defer func() { logger = saved }()
	k.logKeyTransitionReadiness(ctx, t)
	return buf.String()
}
