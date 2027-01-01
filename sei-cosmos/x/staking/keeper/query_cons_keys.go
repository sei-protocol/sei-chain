package keeper

import (
	"context"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

// KeyTransition queries the scheduled key transition and the notice a new one
// must give.
func (k Querier) KeyTransition(c context.Context, req *types.QueryKeyTransitionRequest) (*types.QueryKeyTransitionResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}
	ctx := sdk.UnwrapSDKContext(c)
	allowed, err := k.storedPubKeyTypes(ctx)
	if err != nil {
		return nil, err
	}
	notice := k.keyTransitionNotice(ctx)
	res := &types.QueryKeyTransitionResponse{
		AllowedPubKeyTypes:    allowed,
		EffectiveNotice:       notice,
		EarliestRemovalTime:   ctx.BlockTime().Add(notice),
		KeyCommitCutoffHeight: k.KeyCommitCutoffHeight(ctx),
	}
	if t, found := k.GetKeyTransition(ctx); found {
		res.Scheduled = &t
	}
	return res, nil
}

// ValidatorConsKeys queries a validator's committed consensus keys and what the
// scheduled key transition does to it.
func (k Querier) ValidatorConsKeys(c context.Context, req *types.QueryValidatorConsKeysRequest) (*types.QueryValidatorConsKeysResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}
	valAddr, err := sdk.ValAddressFromBech32(req.ValidatorAddr)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	ctx := sdk.UnwrapSDKContext(c)
	validator, found := k.GetValidator(ctx, valAddr)
	if !found {
		return nil, status.Errorf(codes.NotFound, "validator %s not found", req.ValidatorAddr)
	}
	allowed, err := k.storedPubKeyTypes(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := k.consKeyStatuses(ctx, validator, allowed)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	res := &types.QueryValidatorConsKeysResponse{Keys: keys}
	if t, found := k.GetKeyTransition(ctx); found {
		if res.AtSwitch, err = k.keyTransitionOutcome(ctx, validator, t); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	return res, nil
}

// storedPubKeyTypes returns the consensus key schemes the stored consensus
// parameters allow.
func (k Querier) storedPubKeyTypes(ctx sdk.Context) ([]string, error) {
	cp, ok := k.validatorParams(ctx)
	if !ok {
		return nil, status.Error(codes.Unavailable, "consensus parameters have no validator parameters")
	}
	return cp.Validator.PubKeyTypes, nil
}

// consKeyStatuses returns validator's committed keys, earliest first, and
// whether each is usable while allowed are the allowed schemes and after the
// scheduled key transition.
func (k Querier) consKeyStatuses(ctx sdk.Context, validator types.Validator, allowed []string) ([]types.ConsKeyStatus, error) {
	active, err := k.activeKey(ctx, validator)
	if err != nil {
		return nil, err
	}
	keys, err := k.committedKeys(ctx, validator)
	if err != nil {
		return nil, err
	}
	cutoff := k.KeyCommitCutoffHeight(ctx)
	t, scheduled := k.GetKeyTransition(ctx)
	out := make([]types.ConsKeyStatus, 0, len(keys))
	for _, key := range keys {
		pkAny, err := codectypes.NewAnyWithValue(key.pk)
		if err != nil {
			return nil, err
		}
		keyType := key.pk.Type()
		s := types.ConsKeyStatus{
			Pubkey:      pkAny,
			ConsAddress: key.consAddr.String(),
			PubKeyType:  keyType,
			Height:      key.height,
			Active:      key.consAddr.Equals(active.consAddr),
		}
		usable := types.IsConsPubKeyActivatable
		if s.Active {
			usable = types.IsConsPubKeyEligible
		}
		s.Usable = usable(keyType, key.height, allowed, cutoff)
		s.UsableAfterSwitch = s.Usable
		if scheduled {
			s.UsableAfterSwitch = usable(keyType, key.height, t.PubKeyTypes, cutoff)
			// A key of a scheme the transition removes cannot be activated ahead of it.
			s.Usable = s.Usable && (s.Active || slices.Contains(t.PubKeyTypes, keyType))
		}
		out = append(out, s)
	}
	return out, nil
}

// keyTransitionOutcome returns what applying t does to validator with its
// current keys.
func (k Querier) keyTransitionOutcome(ctx sdk.Context, validator types.Validator, t types.KeyTransition) (*types.KeyTransitionOutcome, error) {
	if k.checkNotTombstoned(ctx, validator) != nil {
		return &types.KeyTransitionOutcome{Result: types.KeyTransitionResultTombstoned}, nil
	}
	active, err := k.activeKey(ctx, validator)
	if err != nil {
		return nil, err
	}
	cutoff := k.KeyCommitCutoffHeight(ctx)
	if types.IsConsPubKeyEligible(active.pk.Type(), active.height, t.PubKeyTypes, cutoff) {
		return &types.KeyTransitionOutcome{Result: types.KeyTransitionResultKeepsKey}, nil
	}
	next, found, err := k.earliestActivatable(ctx, validator, t.PubKeyTypes, cutoff)
	if err != nil {
		return nil, err
	}
	if !found {
		return &types.KeyTransitionOutcome{Result: types.KeyTransitionResultJailed}, nil
	}
	return &types.KeyTransitionOutcome{Result: types.KeyTransitionResultSwitches, SwitchesTo: next.consAddr.String()}, nil
}
