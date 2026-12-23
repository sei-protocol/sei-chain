package keeper

import (
	"encoding/binary"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// SetConsensusParamsStore sets the store a key transition writes the allowed
// consensus key types to. It must be set before the keeper's end blocker runs.
func (k *Keeper) SetConsensusParamsStore(s types.ConsensusParamsStore) *Keeper {
	k.consensus = s
	return k
}

// GetKeyTransition returns the passed key transition waiting for its switch height.
func (k Keeper) GetKeyTransition(ctx sdk.Context) (types.KeyTransition, bool) {
	bz := ctx.KVStore(k.storeKey).Get(types.KeyTransitionKey)
	if bz == nil {
		return types.KeyTransition{}, false
	}
	var t types.KeyTransition
	k.cdc.MustUnmarshal(bz, &t)
	return t, true
}

func (k Keeper) setKeyTransition(ctx sdk.Context, t types.KeyTransition) {
	ctx.KVStore(k.storeKey).Set(types.KeyTransitionKey, k.cdc.MustMarshal(&t))
}

func (k Keeper) deleteKeyTransition(ctx sdk.Context) {
	ctx.KVStore(k.storeKey).Delete(types.KeyTransitionKey)
}

// HandleKeyTransitionProposal schedules the key transition of p, a passed
// proposal, replacing any scheduled one, or withdraws the scheduled one when p
// cancels.
func (k Keeper) HandleKeyTransitionProposal(ctx sdk.Context, p *types.KeyTransitionProposal) error {
	pending, found := k.GetKeyTransition(ctx)
	if found && pending.Widened {
		return sdkerrors.Wrap(types.ErrInvalidKeyTransition, "the scheduled key transition is switching")
	}
	if p.IsWithdrawal() {
		if !found {
			return sdkerrors.Wrap(types.ErrInvalidKeyTransition, "no key transition is scheduled")
		}
		k.deleteKeyTransition(ctx)
		ctx.EventManager().EmitEvent(types.NewKeyEvent(types.EventTypeKeyTransitionWithdrawn,
			pending.SwitchTime.UTC().Format(time.RFC3339), strings.Join(pending.PubKeyTypes, ","),
		))
		return nil
	}
	var scheduled *types.KeyTransition
	if found {
		scheduled = &pending
	}
	if err := k.checkKeyTransition(ctx, p.PubKeyTypes, p.SwitchTime, scheduled); err != nil {
		return err
	}
	t := types.KeyTransition{PubKeyTypes: p.PubKeyTypes, SwitchTime: p.SwitchTime}
	k.setKeyTransition(ctx, t)
	ctx.EventManager().EmitEvent(types.NewKeyEvent(types.EventTypeKeyTransitionScheduled,
		p.SwitchTime.UTC().Format(time.RFC3339), strings.Join(p.PubKeyTypes, ","),
	))
	k.logKeyTransitionReadiness(ctx, t)
	return nil
}

// checkKeyTransition returns an error unless allowing only keyTypes from
// switchTime keeps a committable scheme and adds no classical one. A
// transition that removes schemes must also give the key transition notice,
// unless it postpones scheduled, which already removes them.
func (k Keeper) checkKeyTransition(ctx sdk.Context, keyTypes []string, switchTime time.Time, scheduled *types.KeyTransition) error {
	if !types.KeepsActivatableConsPubKeyType(keyTypes) {
		return sdkerrors.Wrap(types.ErrInvalidKeyTransition, "no committable consensus key type")
	}
	cp, ok := k.validatorParams(ctx)
	if !ok {
		return sdkerrors.Wrap(types.ErrInvalidKeyTransition, "consensus parameters have no validator parameters")
	}
	current := cp.Validator.PubKeyTypes
	for _, t := range keyTypes {
		if slices.Contains(current, t) {
			continue
		}
		if types.IsClassicalConsPubKeyType(t) {
			return sdkerrors.Wrapf(types.ErrInvalidKeyTransition, "%s is a classical scheme, which may be kept but never added", t)
		}
	}
	if err := k.checkCommitFits(ctx, cp, union(current, keyTypes)); err != nil {
		return err
	}
	removed := difference(current, keyTypes)
	if len(removed) == 0 || isPostponement(removed, switchTime, current, scheduled) {
		return nil
	}
	if earliest := ctx.BlockTime().Add(k.keyTransitionNotice(ctx)); switchTime.Before(earliest) {
		return sdkerrors.Wrapf(types.ErrInvalidKeyTransition, "removing %s needs a switch time at or after %s",
			strings.Join(removed, ","), earliest.UTC().Format(time.RFC3339))
	}
	return nil
}

// checkCommitFits returns an error unless a commit by MaxValidators
// validators of any scheme in keyTypes leaves room for block data within the
// block's max bytes.
func (k Keeper) checkCommitFits(ctx sdk.Context, cp *tmproto.ConsensusParams, keyTypes []string) error {
	if cp.Block == nil {
		return sdkerrors.Wrap(types.ErrInvalidKeyTransition, "consensus parameters have no block parameters")
	}
	maxValidators := k.MaxValidators(ctx)
	for _, t := range keyTypes {
		commitBytes := tmtypes.MaxCommitBytesForKeyType(int(maxValidators), tmcrypto.KeyType(t))
		if tmtypes.MaxDataBytesNoEvidenceForCommit(cp.Block.MaxBytes, commitBytes) == 0 {
			return sdkerrors.Wrapf(types.ErrInvalidKeyTransition,
				"a commit by %d %s validators takes up to %d bytes, leaving no room for block data within max bytes %d",
				maxValidators, t, commitBytes, cp.Block.MaxBytes)
		}
	}
	return nil
}

// isPostponement reports whether scheduled, against the current schemes,
// removes every scheme in removed no later than switchTime.
func isPostponement(removed []string, switchTime time.Time, current []string, scheduled *types.KeyTransition) bool {
	if scheduled == nil || switchTime.Before(scheduled.SwitchTime) {
		return false
	}
	already := difference(current, scheduled.PubKeyTypes)
	for _, t := range removed {
		if !slices.Contains(already, t) {
			return false
		}
	}
	return true
}

// keyTransitionNotice returns the notice a key transition must give before
// removing a scheme: the greatest of the parameter's notice, the last block's
// notice, and a reduced notice's floor while that floor is in force.
func (k Keeper) keyTransitionNotice(ctx sdk.Context) time.Duration {
	f := k.getKeyTransitionNoticeFloor(ctx)
	notice := max(k.paramKeyTransitionNotice(ctx), f.Last)
	if ctx.BlockTime().Before(f.UntilTime) {
		notice = max(notice, f.Floor)
	}
	return notice
}

// paramKeyTransitionNotice returns the key transition notice the parameters
// set, and at least MinKeyTransitionNotice.
func (k Keeper) paramKeyTransitionNotice(ctx sdk.Context) time.Duration {
	var notice time.Duration
	k.paramstore.GetIfExists(ctx, types.KeyKeyTransitionNotice, &notice)
	return max(types.KeyTransitionNotice(notice, k.UnbondingTime(ctx)), k.MinKeyTransitionNotice(ctx))
}

// MinKeyTransitionNotice returns the least key transition notice: the one
// genesis set, or types.DefaultMinKeyTransitionNotice.
func (k Keeper) MinKeyTransitionNotice(ctx sdk.Context) time.Duration {
	bz := ctx.KVStore(k.storeKey).Get(types.MinKeyTransitionNoticeKey)
	if bz == nil {
		return types.DefaultMinKeyTransitionNotice
	}
	return time.Duration(binary.BigEndian.Uint64(bz)) //nolint:gosec // stored from a positive duration
}

func (k Keeper) setMinKeyTransitionNotice(ctx sdk.Context, notice time.Duration) {
	store := ctx.KVStore(k.storeKey)
	if notice == 0 {
		store.Delete(types.MinKeyTransitionNoticeKey)
		return
	}
	store.Set(types.MinKeyTransitionNoticeKey, sdk.Uint64ToBigEndian(uint64(notice))) //nolint:gosec // validated positive
}

// trackKeyTransitionNotice records the block's key transition notice and, when
// it is less than the last block's, keeps the last block's in force for as long
// as that notice.
func (k Keeper) trackKeyTransitionNotice(ctx sdk.Context) {
	f := k.getKeyTransitionNoticeFloor(ctx)
	notice := k.paramKeyTransitionNotice(ctx)
	if notice == f.Last {
		return
	}
	if notice < f.Last {
		until := ctx.BlockTime().Add(f.Last)
		if ctx.BlockTime().Before(f.UntilTime) {
			f.Floor = max(f.Floor, f.Last)
			if until.After(f.UntilTime) {
				f.UntilTime = until
			}
		} else {
			f.Floor, f.UntilTime = f.Last, until
		}
	}
	f.Last = notice
	k.setKeyTransitionNoticeFloor(ctx, f)
}

func (k Keeper) getKeyTransitionNoticeFloor(ctx sdk.Context) types.KeyTransitionNoticeFloor {
	var f types.KeyTransitionNoticeFloor
	if bz := ctx.KVStore(k.storeKey).Get(types.KeyTransitionNoticeFloorKey); bz != nil {
		k.cdc.MustUnmarshal(bz, &f)
	}
	return f
}

func (k Keeper) setKeyTransitionNoticeFloor(ctx sdk.Context, f types.KeyTransitionNoticeFloor) {
	ctx.KVStore(k.storeKey).Set(types.KeyTransitionNoticeFloorKey, k.cdc.MustMarshal(&f))
}

// applyKeyTransition runs the scheduled key transition once its switch time is
// reached, in two blocks, since Tendermint accepts a validator's new key only
// when its type is allowed at the start of the block. The first block allows
// the current and the new schemes. The next block switches every validator
// whose active key is not eligible to its earliest activatable committed key,
// jails those that have none, allows only the new schemes, and records the
// removed ones. Either block cancels the transition when the bonded validators
// that would have an eligible key hold no more than two thirds of the bonded
// tokens; cancelled in the second, it leaves both schemes allowed.
func (k Keeper) applyKeyTransition(ctx sdk.Context) {
	t, found := k.GetKeyTransition(ctx)
	if !found || ctx.BlockTime().Before(t.SwitchTime) {
		return
	}
	cp, ok := k.validatorParams(ctx)
	if !ok {
		logger.Error("key transition not applied: consensus parameters have no validator parameters")
		return
	}
	if k.cancelUnreadyKeyTransition(ctx, t, cp.Validator.PubKeyTypes) {
		return
	}
	if !t.Widened {
		k.widenForKeyTransition(ctx, cp, t)
		return
	}
	k.deleteKeyTransition(ctx)
	removed := difference(cp.Validator.PubKeyTypes, t.PubKeyTypes)
	k.switchKeys(ctx, t.PubKeyTypes, k.KeyCommitCutoffHeight(ctx))
	k.setAllowedPubKeyTypes(ctx, cp, t.PubKeyTypes)
	// Validator set changes made in this block sign from two blocks on.
	height := ctx.BlockHeight() + 2
	for _, keyType := range removed {
		k.setConsPubKeyTypeRemovalHeight(ctx, keyType, height)
	}
	ctx.EventManager().EmitEvent(types.NewKeyEvent(types.EventTypeKeyTransitionApplied,
		strconv.FormatInt(height, 10), strings.Join(t.PubKeyTypes, ","), strings.Join(removed, ","),
	))
}

// cancelUnreadyKeyTransition cancels t and reports true when the bonded
// validators that would have an eligible key under it hold no more than two
// thirds of the bonded tokens. allowed is the schemes the cancellation leaves
// allowed.
func (k Keeper) cancelUnreadyKeyTransition(ctx sdk.Context, t types.KeyTransition, allowed []string) bool {
	eligible, total := k.eligibleTokens(ctx, t.PubKeyTypes, k.KeyCommitCutoffHeight(ctx)), k.TotalBondedTokens(ctx)
	if moreThanTwoThirds(eligible, total) {
		return false
	}
	k.deleteKeyTransition(ctx)
	ctx.EventManager().EmitEvent(types.NewKeyEvent(types.EventTypeKeyTransitionCancelled,
		strings.Join(t.PubKeyTypes, ","), eligible.String(), total.String(), strings.Join(allowed, ","),
	))
	return true
}

// consPubKeyTypeRemovalHeight returns the first height signed by a validator
// set without keyType, when a key transition removed it.
func (k Keeper) consPubKeyTypeRemovalHeight(ctx sdk.Context, keyType string) (int64, bool) {
	bz := ctx.KVStore(k.storeKey).Get(types.GetConsPubKeyTypeRemovalKey(keyType))
	if bz == nil {
		return 0, false
	}
	return int64(binary.BigEndian.Uint64(bz)), true //nolint:gosec // stored from a positive int64
}

func (k Keeper) setConsPubKeyTypeRemovalHeight(ctx sdk.Context, keyType string, height int64) {
	ctx.KVStore(k.storeKey).Set(types.GetConsPubKeyTypeRemovalKey(keyType), sdk.Uint64ToBigEndian(uint64(height))) //nolint:gosec // removal heights are positive
}

// IsEvidenceSlashable reports whether evidence included in this block against
// consAddr's signature at infractionHeight may slash: not when consAddr's
// scheme is classical and a key transition removed it after infractionHeight
// and at or before this block.
func (k Keeper) IsEvidenceSlashable(ctx sdk.Context, consAddr sdk.ConsAddress, infractionHeight int64) bool {
	keyType, found := k.consPubKeyType(ctx, consAddr)
	if !found || !types.IsClassicalConsPubKeyType(keyType) {
		return true
	}
	removal, removed := k.consPubKeyTypeRemovalHeight(ctx, keyType)
	// Evidence included once the scheme is removed could be forged with a broken
	// classical key, so none slashes, including for the last classical heights.
	return !removed || infractionHeight >= removal || ctx.BlockHeight() < removal
}

// consPubKeyType returns the scheme of consAddr, a validator's active or
// rotated-away consensus address.
func (k Keeper) consPubKeyType(ctx sdk.Context, consAddr sdk.ConsAddress) (string, bool) {
	if h, found := k.getRotationHistory(ctx, consAddr); found {
		return h.PubKeyType, h.PubKeyType != ""
	}
	validator, found := k.GetValidatorByConsAddr(ctx, consAddr)
	if !found {
		return "", false
	}
	pk, err := validator.ConsPubKey()
	if err != nil {
		return "", false
	}
	return pk.Type(), true
}

// widenForKeyTransition allows both cp's and t's schemes.
func (k Keeper) widenForKeyTransition(ctx sdk.Context, cp *tmproto.ConsensusParams, t types.KeyTransition) {
	k.setAllowedPubKeyTypes(ctx, cp, union(cp.Validator.PubKeyTypes, t.PubKeyTypes))
	t.Widened = true
	k.setKeyTransition(ctx, t)
}

// eligibleTokens returns the tokens of the bonded validators whose active key
// is eligible under allowed and cutoff or that have a committed key activatable
// under them.
func (k Keeper) eligibleTokens(ctx sdk.Context, allowed []string, cutoff int64) sdk.Int {
	total := sdk.ZeroInt()
	k.IterateLastValidators(ctx, func(_ int64, v types.ValidatorI) bool {
		validator, ok := v.(types.Validator)
		if !ok || validator.Jailed {
			return false
		}
		if k.canSignAfter(ctx, validator, allowed, cutoff) {
			total = total.Add(validator.GetTokens())
		}
		return false
	})
	return total
}

// canSignAfter reports whether validator's active key is eligible under allowed
// and cutoff, or it has a committed key activatable under them.
func (k Keeper) canSignAfter(ctx sdk.Context, validator types.Validator, allowed []string, cutoff int64) bool {
	active, err := k.activeKey(ctx, validator)
	if err != nil {
		return false
	}
	if types.IsConsPubKeyEligible(active.pk.Type(), active.height, allowed, cutoff) {
		return true
	}
	_, found, err := k.earliestActivatable(ctx, validator, allowed, cutoff)
	return err == nil && found
}

// switchKeys gives every validator that is not tombstoned and whose active key
// is not eligible under allowed and cutoff its earliest activatable committed
// key, and jails, without slashing, those that have none.
func (k Keeper) switchKeys(ctx sdk.Context, allowed []string, cutoff int64) {
	for _, validator := range k.GetAllValidators(ctx) {
		if k.checkNotTombstoned(ctx, validator) != nil {
			continue
		}
		active, err := k.activeKey(ctx, validator)
		if err != nil {
			panic(err)
		}
		if types.IsConsPubKeyEligible(active.pk.Type(), active.height, allowed, cutoff) {
			continue
		}
		k.switchOrJail(ctx, validator, allowed, cutoff)
	}
}

// setAllowedPubKeyTypes stores cp with keyTypes as its validator key types.
func (k Keeper) setAllowedPubKeyTypes(ctx sdk.Context, cp *tmproto.ConsensusParams, keyTypes []string) {
	cp.Validator.PubKeyTypes = slices.Clone(keyTypes)
	k.consensus.StoreConsensusParams(ctx, cp)
}

// validatorParams returns the stored consensus parameters, and false when they
// have no validator parameters.
func (k Keeper) validatorParams(ctx sdk.Context) (*tmproto.ConsensusParams, bool) {
	cp := k.consensus.GetConsensusParams(ctx)
	return cp, cp != nil && cp.Validator != nil
}

// union returns a followed by the members of b not in a.
func union(a, b []string) []string {
	return slices.Concat(a, difference(b, a))
}

// difference returns the members of a not in b.
func difference(a, b []string) []string {
	var out []string
	for _, t := range a {
		if !slices.Contains(b, t) {
			out = append(out, t)
		}
	}
	return out
}

// moreThanTwoThirds reports whether part is more than two thirds of total.
func moreThanTwoThirds(part, total sdk.Int) bool {
	return total.IsPositive() && part.MulRaw(3).GT(total.MulRaw(2))
}

// InitKeyTransitionGenesis sets the scheduled key transition, removed schemes,
// key transition notice floor and least key transition notice of data.
func (k Keeper) InitKeyTransitionGenesis(ctx sdk.Context, data *types.GenesisState) {
	if data.KeyTransition != nil {
		k.setKeyTransition(ctx, *data.KeyTransition)
	}
	for _, r := range data.ConsPubKeyTypeRemovals {
		k.setConsPubKeyTypeRemovalHeight(ctx, r.PubKeyType, r.Height)
	}
	k.setKeyTransitionNoticeFloor(ctx, data.KeyTransitionNoticeFloor)
	k.setMinKeyTransitionNotice(ctx, data.MinKeyTransitionNotice)
}
