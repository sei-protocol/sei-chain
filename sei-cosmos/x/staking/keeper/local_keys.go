package keeper

import (
	"strings"
	"sync"
	"time"

	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

// keyTransitionReadinessInterval is the block time between readiness logs
// while a key transition is scheduled.
const keyTransitionReadinessInterval = 24 * time.Hour

// localConsKeys are the consensus keys this node's validator signer holds.
type localConsKeys struct {
	pks []cryptotypes.PubKey

	mu         sync.Mutex
	lastLogged time.Time
}

// readinessLogDue reports whether the readiness log is due at blockTime: on
// its first call and then once per keyTransitionReadinessInterval.
func (l *localConsKeys) readinessLogDue(blockTime time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.lastLogged.IsZero() && blockTime.Before(l.lastLogged.Add(keyTransitionReadinessInterval)) {
		return false
	}
	l.lastLogged = blockTime
	return true
}

// SetLocalConsPubKeys sets the consensus keys this validator node's signer
// holds, which the key transition readiness log checks against. Nodes that are
// not validators do not set them.
func (k *Keeper) SetLocalConsPubKeys(pks []cryptotypes.PubKey) *Keeper {
	k.local = &localConsKeys{pks: pks}
	return k
}

// logScheduledKeyTransitionReadiness logs how the scheduled key transition, if
// any, affects this node's validator, when the readiness log is due.
func (k Keeper) logScheduledKeyTransitionReadiness(ctx sdk.Context) {
	if k.local == nil {
		return
	}
	t, found := k.GetKeyTransition(ctx)
	if !found || t.Widened || !k.local.readinessLogDue(ctx.BlockTime()) {
		return
	}
	k.logKeyTransitionReadiness(ctx, t)
}

// keyTransitionOutlook is what a key transition will do to this node's validator.
type keyTransitionOutlook int

const (
	// outlookUnaffected: the validator's active key stays eligible.
	outlookUnaffected keyTransitionOutlook = iota
	// outlookUnknown: this node holds no validator's active key, as with a
	// remote signer, so it cannot tell.
	outlookUnknown
	// outlookSwitchHeld: the validator switches to a committed key this node holds.
	outlookSwitchHeld
	// outlookSwitchNotHeld: the validator switches to a committed key this node does not hold.
	outlookSwitchNotHeld
	// outlookJailCutoff: the validator is jailed because its activatable
	// committed key was committed at or after the key commit cutoff.
	outlookJailCutoff
	// outlookJailNoKey: the validator is jailed because it has no committed key
	// of an activatable scheme the transition keeps.
	outlookJailNoKey
)

// logKeyTransitionReadiness logs how t affects the validator whose active key
// this node holds: at info when the validator will switch to a committed key
// this node holds, at warn when this node holds no validator's active key, and
// at error when this node does not hold the key switched to or the validator
// will be jailed.
func (k Keeper) logKeyTransitionReadiness(ctx sdk.Context, t types.KeyTransition) {
	outlook, validator, key, err := k.keyTransitionOutlook(ctx, t)
	if err != nil {
		logger.Error("key transition readiness", "err", err)
		return
	}
	if outlook == outlookUnaffected {
		return
	}
	fields := []interface{}{
		"allowed_key_types", strings.Join(t.PubKeyTypes, ","),
		"switch_time", t.SwitchTime.UTC().Format(time.RFC3339),
	}
	if validator.OperatorAddress != "" {
		fields = append(fields, "validator", validator.OperatorAddress)
	}
	if key.pk != nil {
		fields = append(fields, "key", sdk.GetConsAddress(key.pk).String(), "key_type", key.pk.Type(), "key_height", key.height)
	}
	switch outlook {
	case outlookUnknown:
		logger.Warn("key transition readiness unknown: this node holds no validator's active key, as with a remote signer; check that the validator's active key stays eligible or that it has a committed key it can switch to", fields...)
	case outlookSwitchHeld:
		logger.Info("key transition will switch this node's validator automatically to a committed key this node holds", fields...)
	case outlookSwitchNotHeld:
		logger.Error("key transition will switch this node's validator automatically to a committed key this node does not hold; install it as priv_validator_key_next.json and restart before the switch time, or decommit it", fields...)
	case outlookJailCutoff:
		logger.Error("key transition will jail this node's validator: its activatable committed key was committed at or after the key commit cutoff",
			append(fields, "cutoff", k.KeyCommitCutoffHeight(ctx))...)
	case outlookJailNoKey:
		logger.Error("key transition will jail this node's validator: it has no committed key it can switch to", fields...)
	}
}

// keyTransitionOutlook returns what t will do to the validator whose active key
// this node holds, that validator, and the committed key it concerns.
func (k Keeper) keyTransitionOutlook(ctx sdk.Context, t types.KeyTransition) (keyTransitionOutlook, types.Validator, committedKey, error) {
	if k.local == nil {
		return outlookUnaffected, types.Validator{}, committedKey{}, nil
	}
	validator, found := k.localValidator(ctx)
	if !found {
		return outlookUnknown, types.Validator{}, committedKey{}, nil
	}
	if k.checkNotTombstoned(ctx, validator) != nil {
		return outlookUnaffected, types.Validator{}, committedKey{}, nil
	}
	active, err := k.activeKey(ctx, validator)
	if err != nil {
		return outlookUnaffected, validator, committedKey{}, err
	}
	cutoff := k.KeyCommitCutoffHeight(ctx)
	if types.IsConsPubKeyEligible(active.pk.Type(), active.height, t.PubKeyTypes, cutoff) {
		return outlookUnaffected, validator, active, nil
	}
	next, found, err := k.earliestActivatable(ctx, validator, t.PubKeyTypes, cutoff)
	if err != nil {
		return outlookUnaffected, validator, committedKey{}, err
	}
	if found {
		if k.holdsLocally(next.pk) {
			return outlookSwitchHeld, validator, next, nil
		}
		return outlookSwitchNotHeld, validator, next, nil
	}
	if late, ok := k.committedAtOrAfterCutoff(ctx, validator, t.PubKeyTypes, cutoff); ok {
		return outlookJailCutoff, validator, late, nil
	}
	return outlookJailNoKey, validator, committedKey{}, nil
}

// localValidator returns the validator whose active key this node holds.
func (k Keeper) localValidator(ctx sdk.Context) (types.Validator, bool) {
	for _, pk := range k.local.pks {
		consAddr := sdk.GetConsAddress(pk)
		validator, found := k.GetValidatorByConsAddr(ctx, consAddr)
		if !found {
			continue
		}
		if active, err := validator.GetConsAddr(); err == nil && active.Equals(consAddr) {
			return validator, true
		}
	}
	return types.Validator{}, false
}

// committedAtOrAfterCutoff returns a key of validator's of a scheme in allowed
// that is activatable but for being committed at or after cutoff.
func (k Keeper) committedAtOrAfterCutoff(ctx sdk.Context, validator types.Validator, allowed []string, cutoff int64) (committedKey, bool) {
	if cutoff == 0 {
		return committedKey{}, false
	}
	keys, err := k.committedKeys(ctx, validator)
	if err != nil {
		return committedKey{}, false
	}
	for _, key := range keys {
		if types.IsConsPubKeyActivatable(key.pk.Type(), key.height, allowed, 0 /* no cutoff */) {
			return key, true
		}
	}
	return committedKey{}, false
}

// holdsLocally reports whether this node's validator signer holds pk.
func (k Keeper) holdsLocally(pk cryptotypes.PubKey) bool {
	for _, local := range k.local.pks {
		if local.Equals(pk) {
			return true
		}
	}
	return false
}
