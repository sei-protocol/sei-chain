package keeper

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/binary"
	"slices"
	"strconv"

	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
)

// committedKey is a key a validator has committed to, at the height it was committed.
type committedKey struct {
	pk       cryptotypes.PubKey
	consAddr sdk.ConsAddress
	height   int64
}

// CommitConsKey commits the validator at valAddr to pk, a key of a committable
// scheme, for operator, the validator's operator account, after checking proof,
// pk's, and activeSig, the active key's, signature over the commitment sign
// bytes.
func (k Keeper) CommitConsKey(ctx sdk.Context, operator sdk.AccAddress, valAddr sdk.ValAddress, pk cryptotypes.PubKey, proof, activeSig []byte) error {
	validator, err := k.operatorValidator(ctx, operator, valAddr)
	if err != nil {
		return err
	}
	if _, err := cryptocodec.ToTmPubKeyInterface(pk); err != nil {
		return sdkerrors.Wrap(types.ErrValidatorPubKeyTypeNotSupported, err.Error())
	}
	if !types.IsConsPubKeyCommittable(pk.Type()) {
		return sdkerrors.Wrapf(types.ErrValidatorPubKeyTypeNotSupported, "%s cannot be committed to", pk.Type())
	}
	activePk, err := validator.ConsPubKey()
	if err != nil {
		return err
	}
	activeAddr := sdk.GetConsAddress(activePk)
	if err := k.checkKeyOpSignature(ctx, tmcrypto.AuthKindValRotate, valAddr, activeAddr, pk, activePk, activeSig); err != nil {
		return sdkerrors.Wrap(err, "active key signature")
	}
	if err := k.checkKeyOpSignature(ctx, tmcrypto.AuthKindValPop, valAddr, activeAddr, pk, pk, proof); err != nil {
		return err
	}
	if err := k.checkConsPubKeyUnused(ctx, pk); err != nil {
		return err
	}
	keys, err := k.committedKeys(ctx, validator)
	if err != nil {
		return err
	}
	if len(keys) >= types.MaxConsPubKeyCommitments {
		return sdkerrors.Wrapf(types.ErrMaxConsPubKeyCommitments, "at most %d", types.MaxConsPubKeyCommitments)
	}
	if err := k.setCommitment(ctx, valAddr, pk, ctx.BlockHeight()); err != nil {
		return err
	}
	k.incrementConsKeySequence(ctx, valAddr)
	return nil
}

// DecommitConsKey removes the validator at valAddr's commitment to pk, which
// must not be its active key, for operator, the validator's operator account,
// after checking activeSig, the active key's signature over the decommitment
// sign bytes.
func (k Keeper) DecommitConsKey(ctx sdk.Context, operator sdk.AccAddress, valAddr sdk.ValAddress, pk cryptotypes.PubKey, activeSig []byte) error {
	validator, err := k.operatorValidator(ctx, operator, valAddr)
	if err != nil {
		return err
	}
	consAddr := sdk.GetConsAddress(pk)
	active, err := validator.GetConsAddr()
	if err != nil {
		return err
	}
	if consAddr.Equals(active) {
		return types.ErrConsPubKeyActive
	}
	key, found, err := k.committedKey(ctx, validator, consAddr)
	if err != nil {
		return err
	}
	if !found {
		return types.ErrConsPubKeyNotCommitted
	}
	activeKey, err := k.activeKey(ctx, validator)
	if err != nil {
		return err
	}
	if !k.mayDecommitWith(ctx, activeKey) {
		return sdkerrors.Wrapf(types.ErrConsPubKeyNotEligible, "the active %s key cannot remove committed keys", activeKey.pk.Type())
	}
	if err := k.checkKeyOpSignature(ctx, tmcrypto.AuthKindValDecommit, valAddr, active, pk, activeKey.pk, activeSig); err != nil {
		return sdkerrors.Wrap(err, "active key signature")
	}
	k.removeCommitment(ctx, valAddr, key)
	k.incrementConsKeySequence(ctx, valAddr)
	return nil
}

// mayDecommitWith reports whether active, a validator's active key, may
// remove the validator's other committed keys: only an eligible key of a
// scheme the scheduled key transition, if any, keeps may.
func (k Keeper) mayDecommitWith(ctx sdk.Context, active committedKey) bool {
	return k.isEligible(ctx, active) && k.keptByKeyTransition(ctx, active.pk.Type())
}

// removeCommitment removes the validator at valAddr's commitment to key and
// emits the removal.
func (k Keeper) removeCommitment(ctx sdk.Context, valAddr sdk.ValAddress, key committedKey) {
	store := ctx.KVStore(k.storeKey)
	store.Delete(types.GetConsPubKeyCommitmentKey(valAddr, key.consAddr))
	store.Delete(types.GetCommittedConsAddrKey(key.consAddr))
	ctx.EventManager().EmitEvent(types.NewKeyEvent(types.EventTypeDecommitConsPubKey,
		valAddr.String(), key.consAddr.String(), key.pk.Type(),
		strconv.FormatInt(key.height, 10), pubKeyAttribute(key.pk),
	))
}

// ActivateConsKey makes pk, a key the validator at valAddr has committed to
// and that is activatable under the allowed schemes and cutoff, its active key,
// for operator, the validator's operator account, after checking proof, pk's
// signature over the activation sign bytes. A validator may activate a key once
// per unbonding period.
func (k Keeper) ActivateConsKey(ctx sdk.Context, operator sdk.AccAddress, valAddr sdk.ValAddress, pk cryptotypes.PubKey, proof []byte) error {
	validator, err := k.operatorValidator(ctx, operator, valAddr)
	if err != nil {
		return err
	}
	key, found, err := k.committedKey(ctx, validator, sdk.GetConsAddress(pk))
	if err != nil {
		return err
	}
	if !found {
		return types.ErrConsPubKeyNotCommitted
	}
	active, err := validator.GetConsAddr()
	if err != nil {
		return err
	}
	if key.consAddr.Equals(active) {
		return types.ErrConsPubKeyActive
	}
	if !k.isActivatable(ctx, key) {
		return sdkerrors.Wrapf(types.ErrConsPubKeyNotEligible, "%s committed at height %d", pk.Type(), key.height)
	}
	if last, found := k.getLastConsPubKeyRotation(ctx, valAddr); found {
		if ctx.BlockTime().Before(last.Add(k.UnbondingTime(ctx))) {
			return sdkerrors.Wrapf(types.ErrConsPubKeyRotationLimit, "last activation at %s", last)
		}
	}
	if err := k.checkKeyOpSignature(ctx, tmcrypto.AuthKindValActivate, valAddr, active, pk, pk, proof); err != nil {
		return err
	}
	k.incrementConsKeySequence(ctx, valAddr)
	return k.activate(ctx, validator, key, false)
}

// activate makes key the validator's active key: it moves the consensus address
// index, records the old address so lookups and evidence still resolve to the
// validator, and, for a bonded validator, queues the key swap for Tendermint.
func (k Keeper) activate(ctx sdk.Context, validator types.Validator, key committedKey, automatic bool) error {
	valAddr := validator.GetOperator()
	old, err := k.activeKey(ctx, validator)
	if err != nil {
		return err
	}
	oldPk, oldConsAddr := old.pk, old.consAddr
	if err := k.keepReplacedKey(ctx, valAddr, old); err != nil {
		return err
	}

	pkAny, err := codectypes.NewAnyWithValue(key.pk)
	if err != nil {
		return err
	}
	store := ctx.KVStore(k.storeKey)
	store.Delete(types.GetValidatorByConsAddrKey(oldConsAddr))
	validator.ConsensusPubkey = pkAny
	k.SetValidator(ctx, validator)
	if err := k.SetValidatorByConsAddr(ctx, validator); err != nil {
		return err
	}
	k.setRotationHistory(ctx, oldPk, valAddr)
	k.setLastConsPubKeyRotation(ctx, valAddr, ctx.BlockTime())
	if validator.IsBonded() && !k.hasPendingConsPubKeyRotation(ctx, valAddr) {
		// Tendermint still knows the validator by the key it had at the start of the block.
		k.setPendingConsPubKeyRotation(ctx, valAddr, oldPk)
	}

	k.AfterValidatorConsKeyUpdated(ctx, oldConsAddr, key.consAddr, valAddr)
	ctx.EventManager().EmitEvent(types.NewKeyEvent(types.EventTypeActivateConsPubKey,
		valAddr.String(), oldConsAddr.String(), key.consAddr.String(),
		oldPk.Type(), key.pk.Type(), strconv.FormatBool(automatic), pubKeyAttribute(oldPk), pubKeyAttribute(key.pk),
	))
	return nil
}

// keepReplacedKey keeps old, the key an activation replaces, as a committed
// key when its scheme is committable, and otherwise removes its commitment,
// since such a key can be neither activated nor decommitted again.
func (k Keeper) keepReplacedKey(ctx sdk.Context, valAddr sdk.ValAddress, old committedKey) error {
	if types.IsConsPubKeyCommittable(old.pk.Type()) {
		// The active key's commitment height is implicit for validators that predate commitments.
		return k.ensureCommitment(ctx, valAddr, old.pk)
	}
	if ctx.KVStore(k.storeKey).Has(types.GetConsPubKeyCommitmentKey(valAddr, old.consAddr)) {
		k.removeCommitment(ctx, valAddr, old)
	}
	return nil
}

// GetConsPubKeyCommitments returns the keys the validator at valAddr has
// committed to, earliest first, its active key included.
func (k Keeper) GetConsPubKeyCommitments(ctx sdk.Context, valAddr sdk.ValAddress) ([]types.ConsPubKeyCommitment, error) {
	validator, found := k.GetValidator(ctx, valAddr)
	if !found {
		return nil, types.ErrNoValidatorFound
	}
	keys, err := k.committedKeys(ctx, validator)
	if err != nil {
		return nil, err
	}
	out := make([]types.ConsPubKeyCommitment, 0, len(keys))
	for _, key := range keys {
		pkAny, err := codectypes.NewAnyWithValue(key.pk)
		if err != nil {
			return nil, err
		}
		out = append(out, types.ConsPubKeyCommitment{Pubkey: pkAny, Height: key.height})
	}
	return out, nil
}

// operatorValidator returns the validator at valAddr for a key operation by
// operator, which must be its operator account. It fails for a tombstoned
// validator.
func (k Keeper) operatorValidator(ctx sdk.Context, operator sdk.AccAddress, valAddr sdk.ValAddress) (types.Validator, error) {
	validator, found := k.GetValidator(ctx, valAddr)
	if !found {
		return types.Validator{}, types.ErrNoValidatorFound
	}
	if err := checkOperator(operator, valAddr); err != nil {
		return types.Validator{}, err
	}
	if err := k.checkNotTombstoned(ctx, validator); err != nil {
		return types.Validator{}, err
	}
	return validator, nil
}

// committedKeys returns validator's committed keys, earliest first and ties by
// consensus address. Its active key is among them, committed at height 0 when
// it predates commitments.
func (k Keeper) committedKeys(ctx sdk.Context, validator types.Validator) ([]committedKey, error) {
	activePk, err := validator.ConsPubKey()
	if err != nil {
		return nil, err
	}
	activeAddr := sdk.GetConsAddress(activePk)
	keys := []committedKey{}
	sawActive := false
	it := sdk.KVStorePrefixIterator(ctx.KVStore(k.storeKey), types.GetConsPubKeyCommitmentsKey(validator.GetOperator()))
	defer func() { _ = it.Close() }()
	for ; it.Valid(); it.Next() {
		var c types.ConsPubKeyCommitment
		k.cdc.MustUnmarshal(it.Value(), &c)
		if err := c.UnpackInterfaces(k.cdc); err != nil {
			return nil, err
		}
		pk, err := c.PubKey()
		if err != nil {
			return nil, err
		}
		consAddr := sdk.GetConsAddress(pk)
		sawActive = sawActive || consAddr.Equals(activeAddr)
		keys = append(keys, committedKey{pk: pk, consAddr: consAddr, height: c.Height})
	}
	if !sawActive {
		keys = append(keys, committedKey{pk: activePk, consAddr: activeAddr, height: 0})
	}
	slices.SortFunc(keys, func(a, b committedKey) int {
		if c := cmp.Compare(a.height, b.height); c != 0 {
			return c
		}
		return bytes.Compare(a.consAddr, b.consAddr)
	})
	return keys, nil
}

// committedKey returns validator's committed key at consAddr.
func (k Keeper) committedKey(ctx sdk.Context, validator types.Validator, consAddr sdk.ConsAddress) (committedKey, bool, error) {
	keys, err := k.committedKeys(ctx, validator)
	if err != nil {
		return committedKey{}, false, err
	}
	for _, key := range keys {
		if key.consAddr.Equals(consAddr) {
			return key, true, nil
		}
	}
	return committedKey{}, false, nil
}

// activeKey returns validator's active key as a committed key, committed at
// height 0 when it predates commitments.
func (k Keeper) activeKey(ctx sdk.Context, validator types.Validator) (committedKey, error) {
	pk, err := validator.ConsPubKey()
	if err != nil {
		return committedKey{}, err
	}
	key := committedKey{pk: pk, consAddr: sdk.GetConsAddress(pk)}
	bz := ctx.KVStore(k.storeKey).Get(types.GetConsPubKeyCommitmentKey(validator.GetOperator(), key.consAddr))
	if bz != nil {
		var c types.ConsPubKeyCommitment
		k.cdc.MustUnmarshal(bz, &c)
		key.height = c.Height
	}
	return key, nil
}

// earliestActivatable returns validator's earliest committed key that is
// activatable under allowed and cutoff.
func (k Keeper) earliestActivatable(ctx sdk.Context, validator types.Validator, allowed []string, cutoff int64) (committedKey, bool, error) {
	keys, err := k.committedKeys(ctx, validator)
	if err != nil {
		return committedKey{}, false, err
	}
	for _, key := range keys {
		if types.IsConsPubKeyActivatable(key.pk.Type(), key.height, allowed, cutoff) {
			return key, true, nil
		}
	}
	return committedKey{}, false, nil
}

// isEligible reports whether key is eligible under the consensus parameters'
// allowed schemes and the key commit cutoff height.
func (k Keeper) isEligible(ctx sdk.Context, key committedKey) bool {
	return types.IsConsPubKeyEligible(key.pk.Type(), key.height, allowedPubKeyTypes(ctx, key.pk), k.KeyCommitCutoffHeight(ctx))
}

// isActivatable reports whether key is activatable under the consensus
// parameters' allowed schemes and the key commit cutoff height, and kept by
// the scheduled key transition.
func (k Keeper) isActivatable(ctx sdk.Context, key committedKey) bool {
	return types.IsConsPubKeyActivatable(key.pk.Type(), key.height, allowedPubKeyTypes(ctx, key.pk), k.KeyCommitCutoffHeight(ctx)) &&
		k.keptByKeyTransition(ctx, key.pk.Type())
}

// keptByKeyTransition reports whether the scheduled key transition, if any,
// allows keyType.
func (k Keeper) keptByKeyTransition(ctx sdk.Context, keyType string) bool {
	t, found := k.GetKeyTransition(ctx)
	return !found || slices.Contains(t.PubKeyTypes, keyType)
}

// checkKeyOpSignature charges the gas of verifying sig and returns an error
// unless sig is signer's signature over the key operation message of kind naming
// pk, for the validator at valAddr at its key operation sequence, with
// oldConsAddr its active key's address.
func (k Keeper) checkKeyOpSignature(ctx sdk.Context, kind byte, valAddr sdk.ValAddress, oldConsAddr sdk.ConsAddress, pk, signer cryptotypes.PubKey, sig []byte) error {
	msg, err := types.KeyOpMessage(kind, ctx.ChainID(), valAddr, oldConsAddr, k.ConsKeySequence(ctx, valAddr), pk)
	if err != nil {
		return sdkerrors.Wrap(types.ErrValidatorPubKeyTypeNotSupported, err.Error())
	}
	gas, ok := types.ConsKeyVerifyGas[signer.Type()]
	if !ok {
		return sdkerrors.Wrapf(types.ErrValidatorPubKeyTypeNotSupported, "%s", signer.Type())
	}
	ctx.GasMeter().ConsumeGas(gas, "consensus key signature verify: "+signer.Type())
	if !types.VerifyKeyOpSignature(signer, msg, sig) {
		return types.ErrInvalidConsPubKeyProof
	}
	return nil
}

// checkCreateConsPubKey returns an error unless pk, the key of a validator
// created at valAddr, is eligible and kept by the scheduled key transition and,
// when of a committable scheme, comes with proof, its signature over the
// creation message at key operation sequence nonce.
func (k Keeper) checkCreateConsPubKey(ctx sdk.Context, valAddr sdk.ValAddress, pk cryptotypes.PubKey, nonce uint64, proof []byte) error {
	key := committedKey{pk: pk, height: ctx.BlockHeight()}
	if !k.isEligible(ctx, key) || !k.keptByKeyTransition(ctx, pk.Type()) {
		return sdkerrors.Wrapf(types.ErrValidatorPubKeyTypeNotSupported,
			"got: %s, expected one of %s committed before height %d and kept by any scheduled key transition",
			pk.Type(), allowedPubKeyTypes(ctx, pk), k.KeyCommitCutoffHeight(ctx))
	}
	if !types.NeedsConsPubKeyProof(pk.Type()) {
		return nil
	}
	if sequence := k.ConsKeySequence(ctx, valAddr); nonce != sequence {
		return sdkerrors.Wrapf(types.ErrInvalidConsPubKeyProof, "validator key nonce %d, expected %d", nonce, sequence)
	}
	return k.checkKeyOpSignature(ctx, tmcrypto.AuthKindValPop, valAddr, nil, pk, pk, proof)
}

// checkOperator returns an error unless signer is valAddr's operator account.
func checkOperator(signer sdk.AccAddress, valAddr sdk.ValAddress) error {
	if !signer.Equals(sdk.AccAddress(valAddr)) {
		return sdkerrors.Wrapf(types.ErrNotValidatorOperator, "%s", signer)
	}
	return nil
}

// IsActiveConsPubKeyEligible reports whether the validator at valAddr's active
// key is eligible under the allowed schemes and the key commit cutoff height.
func (k Keeper) IsActiveConsPubKeyEligible(ctx sdk.Context, valAddr sdk.ValAddress) (bool, error) {
	validator, found := k.GetValidator(ctx, valAddr)
	if !found {
		return false, types.ErrNoValidatorFound
	}
	key, err := k.activeKey(ctx, validator)
	if err != nil {
		return false, err
	}
	return k.isEligible(ctx, key), nil
}

// allowedPubKeyTypes returns the consensus parameters' validator key types, or
// pk's type alone when there are no consensus parameters.
func allowedPubKeyTypes(ctx sdk.Context, pk cryptotypes.PubKey) []string {
	cp := ctx.ConsensusParams()
	if cp == nil || cp.Validator == nil {
		// InitChain runs without consensus parameters on the context. Tendermint
		// checks the genesis validator set against them, and later validator set
		// updates switch or jail a validator they would bond with a key the
		// parameters do not allow.
		return []string{pk.Type()}
	}
	return cp.Validator.PubKeyTypes
}

// setCommitment records valAddr's commitment to pk at height and emits it.
func (k Keeper) setCommitment(ctx sdk.Context, valAddr sdk.ValAddress, pk cryptotypes.PubKey, height int64) error {
	pkAny, err := codectypes.NewAnyWithValue(pk)
	if err != nil {
		return err
	}
	consAddr := sdk.GetConsAddress(pk)
	store := ctx.KVStore(k.storeKey)
	store.Set(types.GetConsPubKeyCommitmentKey(valAddr, consAddr), k.cdc.MustMarshal(&types.ConsPubKeyCommitment{Pubkey: pkAny, Height: height}))
	store.Set(types.GetCommittedConsAddrKey(consAddr), valAddr)
	ctx.EventManager().EmitEvent(types.NewKeyEvent(types.EventTypeCommitConsPubKey,
		valAddr.String(), consAddr.String(), pk.Type(),
		strconv.FormatInt(height, 10), pubKeyAttribute(pk),
	))
	return nil
}

// pubKeyAttribute returns pk's raw bytes in base64, the form key events carry.
func pubKeyAttribute(pk cryptotypes.PubKey) string {
	return base64.StdEncoding.EncodeToString(pk.Bytes())
}

// ensureCommitment records valAddr's commitment to its active key pk at height
// 0 when it predates commitments.
func (k Keeper) ensureCommitment(ctx sdk.Context, valAddr sdk.ValAddress, pk cryptotypes.PubKey) error {
	if ctx.KVStore(k.storeKey).Has(types.GetConsPubKeyCommitmentKey(valAddr, sdk.GetConsAddress(pk))) {
		return nil
	}
	return k.setCommitment(ctx, valAddr, pk, 0)
}

// checkConsPubKeyUnused returns an error if any validator uses, used, or has
// committed to pk.
func (k Keeper) checkConsPubKeyUnused(ctx sdk.Context, pk cryptotypes.PubKey) error {
	consAddr := sdk.GetConsAddress(pk)
	// GetValidatorByConsAddr also finds recently rotated-away keys.
	if _, found := k.GetValidatorByConsAddr(ctx, consAddr); found {
		return types.ErrValidatorPubKeyExists
	}
	if ctx.KVStore(k.storeKey).Has(types.GetCommittedConsAddrKey(consAddr)) {
		return types.ErrValidatorPubKeyExists
	}
	return nil
}

// checkNotTombstoned returns an error if validator is tombstoned.
func (k Keeper) checkNotTombstoned(ctx sdk.Context, validator types.Validator) error {
	consAddr, err := validator.GetConsAddr()
	if err != nil {
		return err
	}
	if k.tombstones != nil && k.tombstones.IsTombstoned(ctx, consAddr) {
		return types.ErrValidatorTombstoned
	}
	return nil
}

// ConsKeySequence returns the sequence the validator at valAddr's next commit,
// decommit or activation signs.
func (k Keeper) ConsKeySequence(ctx sdk.Context, valAddr sdk.ValAddress) uint64 {
	bz := ctx.KVStore(k.storeKey).Get(types.GetConsKeySequenceKey(valAddr))
	if bz == nil {
		return 0
	}
	return sdk.BigEndianToUint64(bz)
}

func (k Keeper) setConsKeySequence(ctx sdk.Context, valAddr sdk.ValAddress, sequence uint64) {
	ctx.KVStore(k.storeKey).Set(types.GetConsKeySequenceKey(valAddr), sdk.Uint64ToBigEndian(sequence))
}

func (k Keeper) incrementConsKeySequence(ctx sdk.Context, valAddr sdk.ValAddress) {
	k.setConsKeySequence(ctx, valAddr, k.ConsKeySequence(ctx, valAddr)+1)
}

// deleteCommitments removes every key commitment of the validator at valAddr.
func (k Keeper) deleteCommitments(ctx sdk.Context, valAddr sdk.ValAddress) {
	store := ctx.KVStore(k.storeKey)
	keys, consAddrs := k.commitmentEntries(store, valAddr)
	for i := range keys {
		store.Delete(keys[i])
		store.Delete(types.GetCommittedConsAddrKey(consAddrs[i]))
	}
}

// commitmentEntries returns the store keys and consensus addresses of every key
// commitment of the validator at valAddr.
func (k Keeper) commitmentEntries(store sdk.KVStore, valAddr sdk.ValAddress) ([][]byte, []sdk.ConsAddress) {
	it := sdk.KVStorePrefixIterator(store, types.GetConsPubKeyCommitmentsKey(valAddr))
	defer func() { _ = it.Close() }()
	var keys [][]byte
	var consAddrs []sdk.ConsAddress
	for ; it.Valid(); it.Next() {
		var c types.ConsPubKeyCommitment
		k.cdc.MustUnmarshal(it.Value(), &c)
		if err := c.UnpackInterfaces(k.cdc); err != nil {
			panic(err)
		}
		pk, err := c.PubKey()
		if err != nil {
			panic(err)
		}
		keys = append(keys, it.Key())
		consAddrs = append(consAddrs, sdk.GetConsAddress(pk))
	}
	return keys, consAddrs
}

// KeyCommitCutoffHeight returns the height at and after which committed keys
// are not eligible, or 0 when there is no cutoff.
func (k Keeper) KeyCommitCutoffHeight(ctx sdk.Context) int64 {
	bz := ctx.KVStore(k.storeKey).Get(types.KeyCommitCutoffHeightKey)
	if bz == nil {
		return 0
	}
	return int64(binary.BigEndian.Uint64(bz)) //nolint:gosec // stored from a nonnegative int64
}

func (k Keeper) setKeyCommitCutoffHeight(ctx sdk.Context, height int64) {
	store := ctx.KVStore(k.storeKey)
	if height == 0 {
		store.Delete(types.KeyCommitCutoffHeightKey)
		return
	}
	store.Set(types.KeyCommitCutoffHeightKey, sdk.Uint64ToBigEndian(uint64(height))) //nolint:gosec // cutoff heights are nonnegative
}

// checkStakeNotFrozen returns an error while a key commit cutoff is in force.
func (k Keeper) checkStakeNotFrozen(ctx sdk.Context) error {
	if cutoff := k.KeyCommitCutoffHeight(ctx); cutoff != 0 {
		return sdkerrors.Wrapf(types.ErrStakeFrozen, "cutoff height %d", cutoff)
	}
	return nil
}

// switchOrJail activates validator's earliest committed key activatable under
// allowed and cutoff, or jails it without slashing when it has none.
func (k Keeper) switchOrJail(ctx sdk.Context, validator types.Validator, allowed []string, cutoff int64) {
	key, found, err := k.earliestActivatable(ctx, validator, allowed, cutoff)
	if err != nil {
		panic(err)
	}
	if found {
		if err := k.activate(ctx, validator, key, true); err != nil {
			panic(err)
		}
		return
	}
	pk, err := validator.ConsPubKey()
	if err != nil {
		panic(err)
	}
	if !validator.Jailed {
		k.jailValidator(ctx, validator)
	}
	ctx.EventManager().EmitEvent(types.NewKeyEvent(types.EventTypeNoEligibleConsPubKey,
		validator.GetOperator().String(), pk.Type(),
	))
}

// InitConsKeyGenesis sets the committed consensus keys, key operation
// sequences and key commit cutoff height of data.
func (k Keeper) InitConsKeyGenesis(ctx sdk.Context, data *types.GenesisState) error {
	for _, vc := range data.ConsPubKeyCommitments {
		valAddr, err := sdk.ValAddressFromBech32(vc.ValidatorAddress)
		if err != nil {
			return err
		}
		for _, c := range vc.Commitments {
			pk, err := c.PubKey()
			if err != nil {
				return err
			}
			if err := k.setCommitment(ctx, valAddr, pk, c.Height); err != nil {
				return err
			}
		}
		if vc.Sequence != 0 {
			k.setConsKeySequence(ctx, valAddr, vc.Sequence)
		}
	}
	k.setKeyCommitCutoffHeight(ctx, data.KeyCommitCutoffHeight)
	return nil
}
