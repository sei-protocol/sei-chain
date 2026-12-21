package keeper

import (
	"time"

	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
)

// SetTombstoneChecker sets the source of tombstone status that consensus key
// rotation consults. It must be set before the keeper handles messages.
func (k *Keeper) SetTombstoneChecker(tc types.TombstoneChecker) *Keeper {
	k.tombstones = tc
	return k
}

// getRotationHistory returns the validator that used the rotated-away consensus address addr.
func (k Keeper) getRotationHistory(ctx sdk.Context, addr sdk.ConsAddress) (types.ConsPubKeyRotationHistory, bool) {
	bz := ctx.KVStore(k.storeKey).Get(types.GetConsAddrRotationHistoryKey(addr))
	if bz == nil {
		return types.ConsPubKeyRotationHistory{}, false
	}
	var h types.ConsPubKeyRotationHistory
	k.cdc.MustUnmarshal(bz, &h)
	return h, true
}

// setRotationHistory records that pk belonged to valAddr, until evidence
// against it is too old to be submitted.
func (k Keeper) setRotationHistory(ctx sdk.Context, pk cryptotypes.PubKey, valAddr sdk.ValAddress) {
	addr := sdk.GetConsAddress(pk)
	h := types.ConsPubKeyRotationHistory{
		ValidatorAddress: valAddr.String(),
		PubKeyType:       pk.Type(),
		ExpiryTime:       ctx.BlockTime().Add(k.UnbondingTime(ctx)),
		ExpiryHeight:     ctx.BlockHeight(),
	}
	if cp := ctx.ConsensusParams(); cp != nil && cp.Evidence != nil {
		h.ExpiryTime = ctx.BlockTime().Add(cp.Evidence.MaxAgeDuration)
		h.ExpiryHeight = ctx.BlockHeight() + cp.Evidence.MaxAgeNumBlocks
	}
	store := ctx.KVStore(k.storeKey)
	store.Set(types.GetConsAddrRotationHistoryKey(addr), k.cdc.MustMarshal(&h))
	store.Set(types.GetRotationHistoryQueueKey(h.ExpiryTime, addr), addr)
}

// PruneRotationHistory deletes rotation history whose expiry time and height have both passed.
func (k Keeper) PruneRotationHistory(ctx sdk.Context) {
	store := ctx.KVStore(k.storeKey)
	end := sdk.InclusiveEndBytes(types.GetRotationHistoryQueueKey(ctx.BlockTime(), nil))
	it := store.Iterator(types.RotationHistoryQueueKey, end)
	defer func() { _ = it.Close() }()
	var done [][]byte
	for ; it.Valid(); it.Next() {
		addr := sdk.ConsAddress(it.Value())
		if h, found := k.getRotationHistory(ctx, addr); found {
			if h.ExpiryHeight >= ctx.BlockHeight() {
				// Entries are ordered by time only; this one waits for its height.
				continue
			}
			store.Delete(types.GetConsAddrRotationHistoryKey(addr))
		}
		done = append(done, it.Key())
	}
	for _, key := range done {
		store.Delete(key)
	}
}

func (k Keeper) getLastConsPubKeyRotation(ctx sdk.Context, valAddr sdk.ValAddress) (time.Time, bool) {
	bz := ctx.KVStore(k.storeKey).Get(types.GetLastConsPubKeyRotationKey(valAddr))
	if bz == nil {
		return time.Time{}, false
	}
	t, err := sdk.ParseTimeBytes(bz)
	if err != nil {
		panic(err)
	}
	return t, true
}

func (k Keeper) setLastConsPubKeyRotation(ctx sdk.Context, valAddr sdk.ValAddress, t time.Time) {
	ctx.KVStore(k.storeKey).Set(types.GetLastConsPubKeyRotationKey(valAddr), sdk.FormatTimeBytes(t))
}

func (k Keeper) hasPendingConsPubKeyRotation(ctx sdk.Context, valAddr sdk.ValAddress) bool {
	return ctx.KVStore(k.storeKey).Has(types.GetPendingConsPubKeyRotationKey(valAddr))
}

func (k Keeper) setPendingConsPubKeyRotation(ctx sdk.Context, valAddr sdk.ValAddress, oldPk cryptotypes.PubKey) {
	bz, err := k.cdc.MarshalInterface(oldPk)
	if err != nil {
		panic(err)
	}
	ctx.KVStore(k.storeKey).Set(types.GetPendingConsPubKeyRotationKey(valAddr), bz)
}

// takePendingConsPubKeyRotation returns and deletes the key Tendermint knows
// valAddr by, if valAddr rotated since the last validator set update.
func (k Keeper) takePendingConsPubKeyRotation(ctx sdk.Context, valAddr sdk.ValAddress) (cryptotypes.PubKey, bool) {
	store := ctx.KVStore(k.storeKey)
	key := types.GetPendingConsPubKeyRotationKey(valAddr)
	bz := store.Get(key)
	if bz == nil {
		return nil, false
	}
	store.Delete(key)
	var pk cryptotypes.PubKey
	if err := k.cdc.UnmarshalInterface(bz, &pk); err != nil {
		panic(err)
	}
	return pk, true
}

// zeroPowerUpdate returns the update that removes the validator known to Tendermint by pk.
func zeroPowerUpdate(pk cryptotypes.PubKey) abci.ValidatorUpdate {
	tmPk, err := cryptocodec.ToTmProtoPublicKey(pk)
	if err != nil {
		panic(err)
	}
	return abci.ValidatorUpdate{PubKey: tmPk, Power: 0}
}
