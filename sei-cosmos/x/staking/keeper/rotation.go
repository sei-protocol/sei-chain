package keeper

import (
	"bytes"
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

// setRotationHistory records that pk belonged to valAddr. Its expiry starts at
// the last height pk can sign, ValidatorUpdateDelay blocks after this one.
func (k Keeper) setRotationHistory(ctx sdk.Context, pk cryptotypes.PubKey, valAddr sdk.ValAddress) {
	addr := sdk.GetConsAddress(pk)
	h := types.ConsPubKeyRotationHistory{
		ValidatorAddress: valAddr.String(),
		PubKeyType:       pk.Type(),
	}
	lastSigned := ctx.BlockHeight() + sdk.ValidatorUpdateDelay
	store := ctx.KVStore(k.storeKey)
	store.Set(types.GetConsAddrRotationHistoryKey(addr), k.cdc.MustMarshal(&h))
	store.Set(types.GetRotationHistoryStartKey(addr), sdk.Uint64ToBigEndian(uint64(lastSigned))) //nolint:gosec // block heights are nonnegative
}

// PruneRotationHistory starts the expiry of rotation history whose old key has
// signed its last block, and deletes history whose expiry time and height have
// both passed.
func (k Keeper) PruneRotationHistory(ctx sdk.Context) {
	k.startRotationHistoryExpiry(ctx)
	k.deleteExpiredRotationHistory(ctx)
}

// startRotationHistoryExpiry sets the expiry of each rotation history whose old
// key's last signing height has been reached, counted from this block.
func (k Keeper) startRotationHistoryExpiry(ctx sdk.Context) {
	store := ctx.KVStore(k.storeKey)
	it := sdk.KVStorePrefixIterator(store, types.RotationHistoryStartKey)
	defer func() { _ = it.Close() }()
	var started []sdk.ConsAddress
	for ; it.Valid(); it.Next() {
		if int64(sdk.BigEndianToUint64(it.Value())) <= ctx.BlockHeight() { //nolint:gosec // stored from a nonnegative int64
			started = append(started, sdk.ConsAddress(it.Key()[len(types.RotationHistoryStartKey)+1:]))
		}
	}
	maxAge, maxAgeBlocks := k.evidenceMaxAge(ctx)
	for _, addr := range started {
		store.Delete(types.GetRotationHistoryStartKey(addr))
		h, found := k.getRotationHistory(ctx, addr)
		if !found {
			continue
		}
		h.ExpiryTime = ctx.BlockTime().Add(maxAge)
		h.ExpiryHeight = ctx.BlockHeight() + maxAgeBlocks
		store.Set(types.GetConsAddrRotationHistoryKey(addr), k.cdc.MustMarshal(&h))
		store.Set(types.GetRotationHistoryQueueKey(h.ExpiryTime, addr), addr)
	}
}

// deleteExpiredRotationHistory deletes rotation history whose expiry time and
// height have both passed, and the queue entries of history since replaced.
func (k Keeper) deleteExpiredRotationHistory(ctx sdk.Context) {
	store := ctx.KVStore(k.storeKey)
	// Evidence is valid while its age equals the max age, so only entries before this block's time are due.
	it := store.Iterator(types.RotationHistoryQueueKey, types.GetRotationHistoryQueueKey(ctx.BlockTime(), nil))
	defer func() { _ = it.Close() }()
	var done [][]byte
	for ; it.Valid(); it.Next() {
		addr := sdk.ConsAddress(it.Value())
		if h, found := k.getRotationHistory(ctx, addr); found && bytes.Equal(it.Key(), types.GetRotationHistoryQueueKey(h.ExpiryTime, addr)) {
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

// deleteRotationHistory deletes the rotation history of valAddr's rotated-away keys.
func (k Keeper) deleteRotationHistory(ctx sdk.Context, valAddr sdk.ValAddress) {
	store := ctx.KVStore(k.storeKey)
	it := sdk.KVStorePrefixIterator(store, types.ConsAddrRotationHistoryKey)
	defer func() { _ = it.Close() }()
	var owned [][]byte
	for ; it.Valid(); it.Next() {
		var h types.ConsPubKeyRotationHistory
		k.cdc.MustUnmarshal(it.Value(), &h)
		if h.ValidatorAddress == valAddr.String() {
			owned = append(owned, it.Key())
		}
	}
	for _, key := range owned {
		store.Delete(key)
	}
}

// evidenceMaxAge returns the age in time and in blocks that evidence must both
// exceed to be too old to submit.
func (k Keeper) evidenceMaxAge(ctx sdk.Context) (time.Duration, int64) {
	if cp := ctx.ConsensusParams(); cp != nil && cp.Evidence != nil {
		return cp.Evidence.MaxAgeDuration, cp.Evidence.MaxAgeNumBlocks
	}
	return k.UnbondingTime(ctx), 0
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

func (k Keeper) deleteLastConsPubKeyRotation(ctx sdk.Context, valAddr sdk.ValAddress) {
	ctx.KVStore(k.storeKey).Delete(types.GetLastConsPubKeyRotationKey(valAddr))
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
