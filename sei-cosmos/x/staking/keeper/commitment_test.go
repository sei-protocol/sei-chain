package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"

	seiapp "github.com/sei-protocol/sei-chain/app"
	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

// newOperator returns a funded operator address that has no validator.
func (f *rotationFixture) newOperator() sdk.ValAddress {
	addrs := seiapp.AddTestAddrsIncremental(f.app, f.sh.Ctx, len(f.vals)+1, f.app.StakingKeeper.TokensFromConsensusPower(f.sh.Ctx, 1000))
	return sdk.ValAddress(addrs[len(f.vals)])
}

// createValidatorMsg returns the message creating a validator at val with pk,
// proved by pk's own signature at nonce.
func (f *rotationFixture) createValidatorMsg(t *testing.T, val sdk.ValAddress, pk cryptotypes.PubKey, nonce uint64) *types.MsgCreateValidator {
	t.Helper()
	msg := f.sh.CreateValidatorMsg(val, pk, f.app.StakingKeeper.TokensFromConsensusPower(f.sh.Ctx, 10))
	msg.ValidatorKeyNonce = nonce
	popMsg, err := types.KeyOpMessage(tmcrypto.AuthKindValPop, f.sh.Ctx.ChainID(), val, nil, nonce, pk)
	require.NoError(t, err)
	msg.PubkeyProof = f.priv(t, pk).SignRaw(popMsg).Bytes()
	return msg
}

func (f *rotationFixture) createValidator(msg *types.MsgCreateValidator) error {
	_, err := f.msgs().CreateValidator(sdk.WrapSDKContext(f.sh.Ctx), msg)
	return err
}

func TestCreateValidatorWithACommittableKey(t *testing.T) {
	f := newRotationFixture(t)
	val := f.newOperator()
	_, pk := f.key(t, string(tmcrypto.KeyTypeMLDSA44), "created")

	require.ErrorIs(t, f.createValidator(f.createValidatorMsg(t, val, pk, 1)), types.ErrInvalidConsPubKeyProof,
		"a proof at another nonce")
	badProof := f.createValidatorMsg(t, val, pk, 0)
	badProof.PubkeyProof[0] ^= 1
	require.ErrorIs(t, f.createValidator(badProof), types.ErrInvalidConsPubKeyProof)
	_, notAllowed := f.key(t, string(tmcrypto.KeyTypeMLDSA65), "not allowed")
	require.ErrorIs(t, f.createValidator(f.createValidatorMsg(t, val, notAllowed, 0)), types.ErrValidatorPubKeyTypeNotSupported)

	require.NoError(t, f.createValidator(f.createValidatorMsg(t, val, pk, 0)))
	commitments, err := f.app.StakingKeeper.GetConsPubKeyCommitments(f.sh.Ctx, val)
	require.NoError(t, err)
	require.Len(t, commitments, 1, "the validator is committed to its key")
	committed, err := commitments[0].PubKey()
	require.NoError(t, err)
	require.True(t, pk.Equals(committed))
	require.Equal(t, f.sh.Ctx.BlockHeight(), commitments[0].Height)
}

func TestKeyCommitCutoffFreezesStake(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	val := f.newOperator()
	_, pk := f.key(t, string(tmcrypto.KeyTypeMLDSA44), "after cutoff")
	msg := f.createValidatorMsg(t, val, pk, 0)
	require.NoError(t, k.InitConsKeyGenesis(f.sh.Ctx, &types.GenesisState{KeyCommitCutoffHeight: f.sh.Ctx.BlockHeight()}))
	require.Equal(t, f.sh.Ctx.BlockHeight(), k.KeyCommitCutoffHeight(f.sh.Ctx))

	ctx := sdk.WrapSDKContext(f.sh.Ctx)
	del := sdk.AccAddress(f.vals[0])
	coin := sdk.NewCoin(k.BondDenom(f.sh.Ctx), k.TokensFromConsensusPower(f.sh.Ctx, 1))
	require.ErrorIs(t, f.createValidator(msg), types.ErrStakeFrozen)
	_, err := f.msgs().Delegate(ctx, types.NewMsgDelegate(del, f.vals[1], coin))
	require.ErrorIs(t, err, types.ErrStakeFrozen)
	_, err = f.msgs().BeginRedelegate(ctx, types.NewMsgBeginRedelegate(del, f.vals[0], f.vals[1], coin))
	require.ErrorIs(t, err, types.ErrStakeFrozen)
	_, err = f.msgs().Undelegate(ctx, types.NewMsgUndelegate(del, f.vals[0], coin))
	require.ErrorIs(t, err, types.ErrStakeFrozen)

	require.NoError(t, k.InitConsKeyGenesis(f.sh.Ctx, &types.GenesisState{}))
	require.Zero(t, k.KeyCommitCutoffHeight(f.sh.Ctx))
	require.NoError(t, f.createValidator(msg), "lifting the cutoff unfreezes stake")
}

func TestInitConsKeyGenesis(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	val := f.vals[0]
	_, pk := f.key(t, string(tmcrypto.KeyTypeMLDSA44), "genesis")
	pkAny, err := codectypes.NewAnyWithValue(pk)
	require.NoError(t, err)
	genesis := func(valAddr string, c types.ConsPubKeyCommitment) *types.GenesisState {
		return &types.GenesisState{ConsPubKeyCommitments: []types.ValidatorConsPubKeyCommitments{{
			ValidatorAddress: valAddr, Commitments: []types.ConsPubKeyCommitment{c}, Sequence: 4,
		}}}
	}

	require.Error(t, k.InitConsKeyGenesis(f.sh.Ctx, genesis("bad", types.ConsPubKeyCommitment{Pubkey: pkAny, Height: 3})))
	require.Error(t, k.InitConsKeyGenesis(f.sh.Ctx, genesis(val.String(), types.ConsPubKeyCommitment{Pubkey: &codectypes.Any{TypeUrl: pkAny.TypeUrl}, Height: 3})),
		"a commitment whose key is not unpacked")

	require.NoError(t, k.InitConsKeyGenesis(f.sh.Ctx, genesis(val.String(), types.ConsPubKeyCommitment{Pubkey: pkAny, Height: 3})))
	require.Equal(t, uint64(4), k.ConsKeySequence(f.sh.Ctx, val))
	commitments, err := k.GetConsPubKeyCommitments(f.sh.Ctx, val)
	require.NoError(t, err)
	var heights []int64
	for _, c := range commitments {
		committed, err := c.PubKey()
		require.NoError(t, err)
		if committed.Equals(pk) {
			heights = append(heights, c.Height)
		}
	}
	require.Equal(t, []int64{3}, heights)
}
