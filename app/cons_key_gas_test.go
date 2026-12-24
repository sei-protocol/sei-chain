package app_test

import (
	"testing"

	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/signing"
	stakingcli "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/client/cli"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/testutil/processblock"
	"github.com/stretchr/testify/require"
)

// TestConsKeyTxsFitCLIDefaultGas commits a bonded validator to a key and
// activates it, for every active key type and committable new key type, each
// within the gas limit the consensus key commands use when --gas is not given.
func TestConsKeyTxsFitCLIDefaultGas(t *testing.T) {
	for _, from := range tmcrypto.KeyTypes {
		for _, to := range stakingtypes.CommittableConsPubKeyTypes {
			t.Run(string(from)+"_to_"+to, func(t *testing.T) {
				a := processblock.NewTestApp(t)
				processblock.CommonPreset(a)
				activePriv, activePk := newConsKey(t, string(from))
				val := a.NewSignableValidator("operator", activePk)
				a.FundAccount(sdk.AccAddress(val), 100_000_000_000)
				a.NewDelegation(sdk.AccAddress(val), val, 7_000_000)
				cp := a.GetConsensusParams(a.Ctx())
				cp.Validator.PubKeyTypes = nil
				for _, kt := range tmcrypto.KeyTypes {
					cp.Validator.PubKeyTypes = append(cp.Validator.PubKeyTypes, string(kt))
				}
				a.StoreConsensusParams(a.Ctx(), cp)
				a.RunBlock(nil)
				validator, found := a.StakingKeeper.GetValidator(a.Ctx(), val)
				require.True(t, found)
				require.True(t, validator.IsBonded())

				priv, pk := newConsKey(t, to)
				chainID := a.Ctx().ChainID()
				activeAddr := sdk.GetConsAddress(activePk)
				nonce := a.StakingKeeper.ConsKeySequence(a.Ctx(), val)
				sign := func(signer tmcrypto.PrivKey, kind byte, nonce uint64) []byte {
					msg, err := stakingtypes.KeyOpMessage(kind, chainID, val, activeAddr, nonce, pk)
					require.NoError(t, err)
					return signer.SignRaw(msg).Bytes()
				}
				commit, err := stakingtypes.NewMsgCommitConsPubKey(sdk.AccAddress(val), val, pk,
					sign(priv, tmcrypto.AuthKindValPop, nonce), sign(activePriv, tmcrypto.AuthKindValRotate, nonce))
				require.NoError(t, err)
				activate, err := stakingtypes.NewMsgActivateConsPubKey(sdk.AccAddress(val), val, pk,
					sign(priv, tmcrypto.AuthKindValActivate, nonce+1))
				require.NoError(t, err)
				for _, msg := range []sdk.Msg{commit, activate} {
					tx := a.SignWithGasLimit(sdk.AccAddress(val), stakingcli.DefaultConsKeyGas, 10_000_000, msg)
					res := a.RunBlockDetailed([]signing.Tx{tx})
					require.Len(t, res, 1)
					require.Zero(t, res[0].Code, res[0].Log)
					t.Logf("%T gas used: %d of %d", msg, res[0].GasUsed, stakingcli.DefaultConsKeyGas)
				}
			})
		}
	}
}

func newConsKey(t *testing.T, keyType string) (tmcrypto.PrivKey, cryptotypes.PubKey) {
	t.Helper()
	priv, err := tmcrypto.GeneratePrivKey(tmcrypto.KeyType(keyType))
	require.NoError(t, err)
	pk, err := cryptocodec.FromTmPubKeyInterface(priv.Public())
	require.NoError(t, err)
	return priv, pk
}
