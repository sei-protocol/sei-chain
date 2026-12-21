package processblock

import (
	"github.com/sei-protocol/sei-chain/sei-cosmos/codec"
	"github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/hd"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/tx/signing"
	xauthsigning "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/signing"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/tx"
)

var InterfaceReg = types.NewInterfaceRegistry()
var Marshaler = codec.NewProtoCodec(InterfaceReg)
var TxConfig = tx.NewTxConfig(Marshaler, tx.DefaultSignModes)

// defaultGasLimit is the gas limit of transactions signed with Sign.
const defaultGasLimit = 1000000

func (a *App) Sign(account sdk.AccAddress, fee int64, msgs ...sdk.Msg) xauthsigning.Tx {
	return a.sign(account, nil, defaultGasLimit, fee, msgs...)
}

// SignWithGasLimit signs a transaction with gas limit gasLimit.
func (a *App) SignWithGasLimit(account sdk.AccAddress, gasLimit uint64, fee int64, msgs ...sdk.Msg) xauthsigning.Tx {
	return a.sign(account, nil, gasLimit, fee, msgs...)
}

// SignWithFeeGranter signs a transaction that nominates feeGranter to pay its
// fee. Passing a feeGranter other than account produces the wire shape a
// feegrant-using client sent before the module was removed.
func (a *App) SignWithFeeGranter(account, feeGranter sdk.AccAddress, fee int64, msgs ...sdk.Msg) xauthsigning.Tx {
	return a.sign(account, feeGranter, defaultGasLimit, fee, msgs...)
}

func (a *App) sign(account, feeGranter sdk.AccAddress, gasLimit uint64, fee int64, msgs ...sdk.Msg) xauthsigning.Tx {
	txBuilder := TxConfig.NewTxBuilder()
	if err := txBuilder.SetMsgs(msgs...); err != nil {
		panic(err)
	}
	txBuilder.SetGasLimit(gasLimit)
	txBuilder.SetFeeAmount([]sdk.Coin{
		sdk.NewCoin("usei", sdk.NewInt(fee)),
	})
	if feeGranter != nil {
		txBuilder.SetFeeGranter(feeGranter)
	}

	acc := a.AccountKeeper.GetAccount(a.Ctx(), account)
	seqNum := acc.GetSequence()
	if delta, ok := a.accToSeqDelta[account.String()]; ok {
		seqNum += delta
	}
	privKey := GetKey(a.accToMnemonic[account.String()])

	signerData := xauthsigning.SignerData{
		ChainID:       "tendermint_test",
		AccountNumber: acc.GetAccountNumber(),
		Sequence:      seqNum,
	}
	sigData := signing.SingleSignatureData{
		SignMode:  TxConfig.SignModeHandler().DefaultMode(),
		Signature: nil,
	}
	sig := signing.SignatureV2{
		PubKey:   privKey.PubKey(),
		Data:     &sigData,
		Sequence: seqNum,
	}
	if err := txBuilder.SetSignatures(sig); err != nil {
		panic(err)
	}
	bytesToSign, err := TxConfig.SignModeHandler().GetSignBytes(TxConfig.SignModeHandler().DefaultMode(), signerData, txBuilder.GetTx())
	if err != nil {
		panic(err)
	}
	sigBytes, err := privKey.Sign(bytesToSign)
	if err != nil {
		panic(err)
	}
	sigData = signing.SingleSignatureData{
		SignMode:  TxConfig.SignModeHandler().DefaultMode(),
		Signature: sigBytes,
	}
	sig = signing.SignatureV2{
		PubKey:   privKey.PubKey(),
		Data:     &sigData,
		Sequence: seqNum,
	}

	err = txBuilder.SetSignatures(sig)
	if err != nil {
		panic(err)
	}
	if _, ok := a.accToSeqDelta[account.String()]; ok {
		a.accToSeqDelta[account.String()]++
	} else {
		a.accToSeqDelta[account.String()] = 1
	}
	return txBuilder.GetTx()
}

func GetKey(mnemonic string) cryptotypes.PrivKey {
	algo := hd.Secp256k1
	hdpath := hd.CreateHDPath(sdk.GetConfig().GetCoinType(), 0, 0).String()
	derivedPriv, _ := algo.Derive()(mnemonic, "", hdpath)
	privKey := algo.Generate()(derivedPriv)

	return privKey
}
