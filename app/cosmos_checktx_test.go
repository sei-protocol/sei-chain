package app_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/app"
	anteante "github.com/sei-protocol/sei-chain/app/ante"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/tx"
	kmultisig "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/multisig"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/secp256k1"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types/multisig"
	"github.com/sei-protocol/sei-chain/sei-cosmos/testutil/testdata"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	txtypes "github.com/sei-protocol/sei-chain/sei-cosmos/types/tx"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/tx/signing"
	authsigning "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/signing"
	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/stretchr/testify/require"
)

// TestReCheckTxSkipsSignatureVerification verifies that actual cryptographic
// signature verification is skipped when IsRecheckTx is true, so a tx signed
// with the wrong private key is accepted on recheck but rejected on DeliverTx.
func TestReCheckTxSkipsSignatureVerification(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})

	encodingConfig := app.MakeEncodingConfig()
	txConfig := encodingConfig.TxConfig

	// addr/pubKey are the legitimate account keys; wrongPrivKey belongs to a
	// different keypair — any signature it produces will fail verification
	// against pubKey.
	_, pubKey, addr := testdata.KeyTestPubAddr()
	wrongPrivKey, _, _ := testdata.KeyTestPubAddr()

	acc := authtypes.NewBaseAccount(addr, pubKey, 0, 0)
	signerAccounts := []authtypes.AccountI{acc}
	authParams := authtypes.DefaultParams()

	txBuilder := txConfig.NewTxBuilder()
	err := txBuilder.SetMsgs(testdata.NewTestMsg(addr))
	require.NoError(t, err)
	txBuilder.SetFeeAmount(testdata.NewTestFeeAmount())
	txBuilder.SetGasLimit(testdata.NewTestGasLimit())

	sigsV2 := []signing.SignatureV2{{
		PubKey: pubKey,
		Data: &signing.SingleSignatureData{
			SignMode:  txConfig.SignModeHandler().DefaultMode(),
			Signature: nil,
		},
		Sequence: 0,
	}}
	require.NoError(t, txBuilder.SetSignatures(sigsV2...))

	signerData := authsigning.SignerData{ChainID: "sei-test", AccountNumber: 0, Sequence: 0}
	sigV2, err := tx.SignWithPrivKey(txConfig.SignModeHandler().DefaultMode(), signerData, txBuilder, wrongPrivKey, txConfig, 0)
	require.NoError(t, err)
	require.NoError(t, txBuilder.SetSignatures(sigV2))

	signedTx := txBuilder.GetTx()

	gasCtx := ctx.WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))

	// ReCheckTx: VerifySignature is skipped entirely, so the wrong-key sig passes.
	recheckCtx := gasCtx.WithIsCheckTx(false).WithIsReCheckTx(true)
	_, err = anteante.CheckSignatures(recheckCtx, txConfig, signedTx, signerAccounts, authParams)
	require.NoError(t, err, "expected no error during ReCheckTx despite invalid signature")

	// DeliverTx: VerifySignature runs, so the wrong-key sig is rejected.
	deliverCtx := gasCtx.WithIsCheckTx(false)
	_, err = anteante.CheckSignatures(deliverCtx, txConfig, signedTx, signerAccounts, authParams)
	require.Error(t, err, "expected error during DeliverTx for invalid signature")
	require.Contains(t, err.Error(), "signature verification failed")
}

// TestReCheckTxChecksSequenceNumber verifies that the account sequence check
// still runs when IsRecheckTx is true.  A tx whose sequence does not match the
// account should be rejected even during recheck.
func TestReCheckTxChecksSequenceNumber(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})

	encodingConfig := app.MakeEncodingConfig()
	txConfig := encodingConfig.TxConfig

	privKey, pubKey, addr := testdata.KeyTestPubAddr()

	// Account is at sequence 0; tx is signed with sequence 1 — a mismatch.
	acc := authtypes.NewBaseAccount(addr, pubKey, 0, 0)
	signerAccounts := []authtypes.AccountI{acc}
	authParams := authtypes.DefaultParams()

	txBuilder := txConfig.NewTxBuilder()
	err := txBuilder.SetMsgs(testdata.NewTestMsg(addr))
	require.NoError(t, err)
	txBuilder.SetFeeAmount(testdata.NewTestFeeAmount())
	txBuilder.SetGasLimit(testdata.NewTestGasLimit())

	sigsV2 := []signing.SignatureV2{{
		PubKey: pubKey,
		Data: &signing.SingleSignatureData{
			SignMode:  txConfig.SignModeHandler().DefaultMode(),
			Signature: nil,
		},
		Sequence: 1,
	}}
	require.NoError(t, txBuilder.SetSignatures(sigsV2...))

	signerData := authsigning.SignerData{ChainID: "sei-test", AccountNumber: 0, Sequence: 1}
	sigV2, err := tx.SignWithPrivKey(txConfig.SignModeHandler().DefaultMode(), signerData, txBuilder, privKey, txConfig, 1)
	require.NoError(t, err)
	require.NoError(t, txBuilder.SetSignatures(sigV2))

	signedTx := txBuilder.GetTx()

	gasCtx := ctx.WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))

	// ReCheckTx: sequence check runs before the recheck short-circuit, so the
	// mismatch must still be rejected.
	recheckCtx := gasCtx.WithIsCheckTx(false).WithIsReCheckTx(true)
	_, err = anteante.CheckSignatures(recheckCtx, txConfig, signedTx, signerAccounts, authParams)
	require.Error(t, err, "expected sequence mismatch error during ReCheckTx")
	require.Contains(t, err.Error(), "account sequence mismatch")

	// Sanity check: correct sequence passes on recheck.
	accSeq0 := authtypes.NewBaseAccount(addr, pubKey, 0, 1) // account already at seq 1
	_, err = anteante.CheckSignatures(recheckCtx, txConfig, signedTx, []authtypes.AccountI{accSeq0}, authParams)
	require.NoError(t, err, "expected no error when sequence matches on ReCheckTx")
}

// TestCheckSignaturesSkipsEventsOnCheckTx verifies that signature events
// (account sequence + signature bytes) are not built during CheckTx or
// ReCheckTx, but are built during DeliverTx.
func TestCheckSignaturesSkipsEventsOnCheckTx(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})

	encodingConfig := app.MakeEncodingConfig()
	txConfig := encodingConfig.TxConfig

	privKey, pubKey, addr := testdata.KeyTestPubAddr()

	acc := authtypes.NewBaseAccount(addr, pubKey, 0, 0)
	signerAccounts := []authtypes.AccountI{acc}
	authParams := authtypes.DefaultParams()

	// Build and sign a tx.
	txBuilder := txConfig.NewTxBuilder()
	err := txBuilder.SetMsgs(testdata.NewTestMsg(addr))
	require.NoError(t, err)
	txBuilder.SetFeeAmount(testdata.NewTestFeeAmount())
	txBuilder.SetGasLimit(testdata.NewTestGasLimit())

	// First pass: set empty sigs so signer info is populated.
	sigsV2 := []signing.SignatureV2{{
		PubKey: pubKey,
		Data: &signing.SingleSignatureData{
			SignMode:  txConfig.SignModeHandler().DefaultMode(),
			Signature: nil,
		},
		Sequence: 0,
	}}
	require.NoError(t, txBuilder.SetSignatures(sigsV2...))

	// Second pass: real signature.
	signerData := authsigning.SignerData{ChainID: "sei-test", AccountNumber: 0, Sequence: 0}
	sigV2, err := tx.SignWithPrivKey(txConfig.SignModeHandler().DefaultMode(), signerData, txBuilder, privKey, txConfig, 0)
	require.NoError(t, err)
	require.NoError(t, txBuilder.SetSignatures(sigV2))

	signedTx := txBuilder.GetTx()

	// Use an infinite gas meter so signature verification gas consumption doesn't
	// cause a panic when the context has no real store behind it.
	gasCtx := ctx.WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))

	// DeliverTx context: both flags false → events must be populated.
	deliverCtx := gasCtx.WithIsCheckTx(false)
	events, err := anteante.CheckSignatures(deliverCtx, txConfig, signedTx, signerAccounts, authParams)
	require.NoError(t, err)
	require.NotEmpty(t, events, "expected signature events in DeliverTx context")

	// CheckTx context → events must be empty.
	checkCtx := gasCtx.WithIsCheckTx(true)
	events, err = anteante.CheckSignatures(checkCtx, txConfig, signedTx, signerAccounts, authParams)
	require.NoError(t, err)
	require.Empty(t, events, "expected no signature events in CheckTx context")

	// ReCheckTx context → events must be empty.
	recheckCtx := gasCtx.WithIsCheckTx(false).WithIsReCheckTx(true)
	events, err = anteante.CheckSignatures(recheckCtx, txConfig, signedTx, signerAccounts, authParams)
	require.NoError(t, err)
	require.Empty(t, events, "expected no signature events in ReCheckTx context")
}

func TestCosmosStatelessChecksRejectsInvalidNestedMultisigKey(t *testing.T) {
	for _, tc := range []struct {
		name           string
		malformedChild cryptotypes.PubKey
	}{
		{
			name:           "wrong length secp256k1 child",
			malformedChild: &secp256k1.PubKey{Key: bytes.Repeat([]byte{1}, secp256k1.PubKeySize+1)},
		},
		{
			name:           "correct length invalid secp256k1 child",
			malformedChild: &secp256k1.PubKey{Key: append([]byte{0x02}, bytes.Repeat([]byte{0xff}, secp256k1.PubKeySize-1)...)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testApp := app.Setup(t, false, false, false)
			ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})
			signedTx, _ := buildNestedMultisigTx(t, ctx, tc.malformedChild)

			err := anteante.CosmosStatelessChecks(signedTx, ctx.BlockHeight(), ctx.ConsensusParams(), authtypes.DefaultParams(), nil)
			require.Error(t, err)
			require.Contains(t, err.Error(), "invalid secp256k1 public key")
		})
	}
}

func TestCosmosStatelessChecksRejectsOversizedMultisigBeforePubKeyValidation(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})

	malformedChildren := make([]cryptotypes.PubKey, authtypes.DefaultTxSigLimit)
	for i := range malformedChildren {
		malformedChildren[i] = &secp256k1.PubKey{Key: append([]byte{0x02}, bytes.Repeat([]byte{0xff}, secp256k1.PubKeySize-1)...)}
	}
	signedTx, _ := buildNestedMultisigTx(t, ctx, malformedChildren...)

	err := anteante.CosmosStatelessChecks(signedTx, ctx.BlockHeight(), ctx.ConsensusParams(), authtypes.DefaultParams(), nil)
	require.Error(t, err)
	require.ErrorIs(t, err, sdkerrors.ErrTooManySignatures)
	require.NotContains(t, err.Error(), "invalid secp256k1 public key")
}

func TestCosmosStatelessChecksDoesNotAggregateTxSigLimitAcrossProvidedPubKeys(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})
	txConfig := app.MakeEncodingConfig().TxConfig
	txBuilder := txConfig.NewTxBuilder()

	multisigPubKeys := make([]cryptotypes.PubKey, authtypes.DefaultTxSigLimit)
	for i := range multisigPubKeys {
		_, pubKey, _ := testdata.KeyTestPubAddr()
		multisigPubKeys[i] = pubKey
	}
	multisigPubKey := kmultisig.NewLegacyAminoPubKey(1, multisigPubKeys)
	multisigAddr := sdk.AccAddress(multisigPubKey.Address())
	_, singlePubKey, singleAddr := testdata.KeyTestPubAddr()

	require.NoError(t, txBuilder.SetMsgs(testdata.NewTestMsg(multisigAddr, singleAddr)))
	txBuilder.SetFeeAmount(testdata.NewTestFeeAmount())
	txBuilder.SetGasLimit(testdata.NewTestGasLimit())
	require.NoError(t, txBuilder.SetSignatures(
		signing.SignatureV2{
			PubKey:   multisigPubKey,
			Data:     multisig.NewMultisig(len(multisigPubKeys)),
			Sequence: 0,
		},
		signing.SignatureV2{
			PubKey: singlePubKey,
			Data: &signing.SingleSignatureData{
				SignMode: txConfig.SignModeHandler().DefaultMode(),
			},
			Sequence: 0,
		},
	))

	err := anteante.CosmosStatelessChecks(txBuilder.GetTx(), ctx.BlockHeight(), ctx.ConsensusParams(), authtypes.DefaultParams(), nil)
	require.NoError(t, err)
}

func TestCosmosStatelessChecksRejectsDeepNestedMultisig(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})

	_, leafPubKey, _ := testdata.KeyTestPubAddr()
	nestedPubKey := leafPubKey
	for i := 0; i < 5; i++ {
		nestedPubKey = kmultisig.NewLegacyAminoPubKey(1, []cryptotypes.PubKey{nestedPubKey})
	}
	signedTx, _ := buildNestedMultisigTx(t, ctx, nestedPubKey)

	err := anteante.CosmosStatelessChecks(signedTx, ctx.BlockHeight(), ctx.ConsensusParams(), authtypes.DefaultParams(), nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "multisig public key nesting exceeds limit")
}

// TestCosmosStatelessChecksRefusesDisabledMsgTypes checks a transaction carrying a test
// message and a bank send against disabled type URL lists naming neither, another type, one
// of them, or both.
func TestCosmosStatelessChecksRefusesDisabledMsgTypes(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})
	txConfig := app.MakeEncodingConfig().TxConfig
	_, pubKey, addr := testdata.KeyTestPubAddr()
	testMsg := testdata.NewTestMsg(addr)
	send := banktypes.NewMsgSend(addr, addr, sdk.NewCoins(sdk.NewInt64Coin("usei", 1)))
	txBuilder := txConfig.NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(testMsg, send))
	txBuilder.SetFeeAmount(testdata.NewTestFeeAmount())
	txBuilder.SetGasLimit(testdata.NewTestGasLimit())
	require.NoError(t, txBuilder.SetSignatures(signing.SignatureV2{
		PubKey:   pubKey,
		Data:     &signing.SingleSignatureData{SignMode: txConfig.SignModeHandler().DefaultMode()},
		Sequence: 0,
	}))

	specs := map[string]struct {
		disabled   []string
		expRefused string
	}{
		"nothing disabled":      {},
		"another type disabled": {disabled: []string{sdk.MsgTypeURL(&stakingtypes.MsgDelegate{})}},
		"the bank send disabled": {
			disabled:   []string{sdk.MsgTypeURL(send)},
			expRefused: sdk.MsgTypeURL(send),
		},
		"both messages disabled": {
			disabled:   []string{sdk.MsgTypeURL(send), sdk.MsgTypeURL(testMsg)},
			expRefused: sdk.MsgTypeURL(testMsg),
		},
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			err := anteante.CosmosStatelessChecks(txBuilder.GetTx(), ctx.BlockHeight(), ctx.ConsensusParams(), authtypes.DefaultParams(), spec.disabled)
			if spec.expRefused == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, sdkerrors.ErrMsgTypeDisabled)
			require.Contains(t, err.Error(), spec.expRefused)
		})
	}
}

func TestCheckPubKeysRejectsInvalidNestedMultisigKey(t *testing.T) {
	for _, tc := range []struct {
		name           string
		malformedChild cryptotypes.PubKey
	}{
		{
			name:           "wrong length secp256k1 child",
			malformedChild: &secp256k1.PubKey{Key: bytes.Repeat([]byte{1}, secp256k1.PubKeySize+1)},
		},
		{
			name:           "correct length invalid secp256k1 child",
			malformedChild: &secp256k1.PubKey{Key: append([]byte{0x02}, bytes.Repeat([]byte{0xff}, secp256k1.PubKeySize-1)...)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testApp := app.Setup(t, false, false, false)
			ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})
			signedTx, addr := buildNestedMultisigTx(t, ctx, tc.malformedChild)

			acc := testApp.AccountKeeper.NewAccountWithAddress(ctx, addr)
			require.NoError(t, acc.SetAccountNumber(0))
			testApp.AccountKeeper.SetAccount(ctx, acc)

			_, err := anteante.CheckPubKeys(ctx, signedTx, testApp.AccountKeeper, authtypes.DefaultParams())
			require.Error(t, err)
			require.Contains(t, err.Error(), "invalid secp256k1 public key")

			storedAcc := testApp.AccountKeeper.GetAccount(ctx, addr)
			require.NotNil(t, storedAcc)
			require.Nil(t, storedAcc.GetPubKey())
		})
	}
}

// TestCheckPubKeysRefusesNewMultisigKey checks a multisig's transaction against its account,
// which is refused without storing the key while the account has none, and accepted once the
// account holds the multisig key.
func TestCheckPubKeysRefusesNewMultisigKey(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})
	signedTx, addr := buildNestedMultisigTx(t, ctx)
	acc := testApp.AccountKeeper.NewAccountWithAddress(ctx, addr)
	require.NoError(t, acc.SetAccountNumber(0))
	testApp.AccountKeeper.SetAccount(ctx, acc)

	_, err := anteante.CheckPubKeys(ctx, signedTx, testApp.AccountKeeper, authtypes.DefaultParams())
	require.ErrorIs(t, err, sdkerrors.ErrNewMultisigDisabled)
	require.Contains(t, err.Error(), addr.String())
	require.Nil(t, testApp.AccountKeeper.GetAccount(ctx, addr).GetPubKey())

	pubKeys, err := signedTx.(authsigning.SigVerifiableTx).GetPubKeys()
	require.NoError(t, err)
	acc = testApp.AccountKeeper.GetAccount(ctx, addr)
	require.NoError(t, acc.SetPubKey(pubKeys[0]))
	testApp.AccountKeeper.SetAccount(ctx, acc)

	_, err = anteante.CheckPubKeys(ctx, signedTx, testApp.AccountKeeper, authtypes.DefaultParams())
	require.NoError(t, err)
}

func buildNestedMultisigTx(t *testing.T, ctx sdk.Context, malformedPubKeys ...cryptotypes.PubKey) (sdk.Tx, sdk.AccAddress) {
	t.Helper()

	txConfig := app.MakeEncodingConfig().TxConfig
	txBuilder := txConfig.NewTxBuilder()

	priv, pubKey, _ := testdata.KeyTestPubAddr()
	pubKeys := append([]cryptotypes.PubKey{pubKey}, malformedPubKeys...)
	multisigPubKey := kmultisig.NewLegacyAminoPubKey(1, pubKeys)
	addr := sdk.AccAddress(multisigPubKey.Address())

	require.NoError(t, txBuilder.SetMsgs(testdata.NewTestMsg(addr)))
	txBuilder.SetFeeAmount(testdata.NewTestFeeAmount())
	txBuilder.SetGasLimit(testdata.NewTestGasLimit())
	require.NoError(t, txBuilder.SetSignatures(signing.SignatureV2{
		PubKey:   multisigPubKey,
		Data:     multisig.NewMultisig(len(pubKeys)),
		Sequence: 0,
	}))

	singleSig, err := tx.SignWithPrivKey(
		txConfig.SignModeHandler().DefaultMode(),
		authsigning.SignerData{
			ChainID:       ctx.ChainID(),
			AccountNumber: 0,
			Sequence:      0,
		},
		txBuilder,
		priv,
		txConfig,
		0,
	)
	require.NoError(t, err)

	multisigSig := multisig.NewMultisig(len(pubKeys))
	require.NoError(t, multisig.AddSignatureV2(multisigSig, singleSig, pubKeys))
	require.NoError(t, txBuilder.SetSignatures(signing.SignatureV2{
		PubKey:   multisigPubKey,
		Data:     multisigSig,
		Sequence: 0,
	}))

	return txBuilder.GetTx(), addr
}

// TestCheckPubKeysCountsEverySigner checks transactions against TxSigLimit whose signers'
// accounts hold their keys already or store them now, with the keys provided or left out, and
// with a stored multisig whose keys each count.
func TestCheckPubKeysCountsEverySigner(t *testing.T) {
	limit := int(authtypes.DefaultTxSigLimit)
	multisigPubKey := kmultisig.NewLegacyAminoPubKey(1, newTestPubKeys(limit-1))
	specs := map[string]struct {
		pubKeys  []cryptotypes.PubKey
		stored   bool
		omitKeys bool
		expErr   error
	}{
		"stored keys at the limit": {pubKeys: newTestPubKeys(limit), stored: true},
		"stored keys over the limit": {
			pubKeys: newTestPubKeys(limit + 1), stored: true, expErr: sdkerrors.ErrTooManySignatures,
		},
		"left out stored keys over the limit": {
			pubKeys: newTestPubKeys(limit + 1), stored: true, omitKeys: true, expErr: sdkerrors.ErrTooManySignatures,
		},
		"left out stored multisig at the limit": {
			pubKeys: append(newTestPubKeys(1), multisigPubKey), stored: true, omitKeys: true,
		},
		"left out stored multisig over the limit": {
			pubKeys: append(newTestPubKeys(2), multisigPubKey), stored: true, omitKeys: true, expErr: sdkerrors.ErrTooManySignatures,
		},
		"new keys over the limit": {pubKeys: newTestPubKeys(limit + 1), expErr: sdkerrors.ErrTooManySignatures},
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			testApp := app.Setup(t, false, false, false)
			ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})
			signedTx := buildMultiSignerTx(t, testApp, ctx, spec.pubKeys, spec.stored, spec.omitKeys)

			_, err := anteante.CheckPubKeys(ctx, signedTx, testApp.AccountKeeper, authtypes.DefaultParams())
			if spec.expErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, spec.expErr)
		})
	}
}

// TestCosmosStatelessChecksRefusesMoreSignersThanTxSigLimit checks transactions with signers at
// and over TxSigLimit, whose keys are provided, left out, or followed by a malformed key.
func TestCosmosStatelessChecksRefusesMoreSignersThanTxSigLimit(t *testing.T) {
	limit := int(authtypes.DefaultTxSigLimit)
	malformedPubKey := &secp256k1.PubKey{Key: append([]byte{0x02}, bytes.Repeat([]byte{0xff}, secp256k1.PubKeySize-1)...)}
	specs := map[string]struct {
		pubKeys  []cryptotypes.PubKey
		stored   bool
		omitKeys bool
		expErr   error
	}{
		"keys at the limit":   {pubKeys: newTestPubKeys(limit)},
		"keys over the limit": {pubKeys: newTestPubKeys(limit + 1), expErr: sdkerrors.ErrTooManySignatures},
		"left out stored keys over the limit": {
			pubKeys: newTestPubKeys(limit + 1), stored: true, omitKeys: true, expErr: sdkerrors.ErrTooManySignatures,
		},
		"malformed key over the limit": {
			pubKeys: append(newTestPubKeys(limit), malformedPubKey), expErr: sdkerrors.ErrTooManySignatures,
		},
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			testApp := app.Setup(t, false, false, false)
			ctx := testApp.NewContext(false, tmproto.Header{Height: 1, ChainID: "sei-test", Time: time.Now().UTC()})
			signedTx := buildMultiSignerTx(t, testApp, ctx, spec.pubKeys, spec.stored, spec.omitKeys)

			err := anteante.CosmosStatelessChecks(signedTx, ctx.BlockHeight(), ctx.ConsensusParams(), authtypes.DefaultParams(), nil)
			if spec.expErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, spec.expErr)
		})
	}
}

func newTestPubKeys(n int) []cryptotypes.PubKey {
	pubKeys := make([]cryptotypes.PubKey, n)
	for i := range pubKeys {
		_, pubKeys[i], _ = testdata.KeyTestPubAddr()
	}
	return pubKeys
}

// buildMultiSignerTx returns a transaction that the accounts of pubKeys all sign, storing each
// key on its account first when stored is set, and leaving the keys out of the transaction
// when omitKeys is set.
func buildMultiSignerTx(t *testing.T, testApp *app.App, ctx sdk.Context, pubKeys []cryptotypes.PubKey, stored, omitKeys bool) sdk.Tx {
	t.Helper()

	txConfig := app.MakeEncodingConfig().TxConfig
	signers := make([]sdk.AccAddress, len(pubKeys))
	sigs := make([]signing.SignatureV2, len(pubKeys))
	for i, pubKey := range pubKeys {
		signers[i] = sdk.AccAddress(pubKey.Address())
		acc := testApp.AccountKeeper.NewAccountWithAddress(ctx, signers[i])
		if stored {
			require.NoError(t, acc.SetPubKey(pubKey))
		}
		testApp.AccountKeeper.SetAccount(ctx, acc)
		var data signing.SignatureData = &signing.SingleSignatureData{SignMode: txConfig.SignModeHandler().DefaultMode()}
		if multisigPubKey, ok := pubKey.(*kmultisig.LegacyAminoPubKey); ok {
			data = multisig.NewMultisig(len(multisigPubKey.GetPubKeys()))
		}
		sigs[i] = signing.SignatureV2{PubKey: pubKey, Data: data}
	}

	txBuilder := txConfig.NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(testdata.NewTestMsg(signers...)))
	txBuilder.SetFeeAmount(testdata.NewTestFeeAmount())
	txBuilder.SetGasLimit(testdata.NewTestGasLimit())
	require.NoError(t, txBuilder.SetSignatures(sigs...))
	if omitKeys {
		for _, signerInfo := range txBuilder.GetTx().(interface{ GetProtoTx() *txtypes.Tx }).GetProtoTx().AuthInfo.SignerInfos {
			signerInfo.PublicKey = nil
		}
	}
	return txBuilder.GetTx()
}
