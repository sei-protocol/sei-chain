package app_test

import (
	"testing"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/signing"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/testutil/processblock"
	"github.com/stretchr/testify/require"
)

// newTimeoutHeightApp returns an app with a funded sender and a message it can send.
func newTimeoutHeightApp(t *testing.T) (*processblock.App, sdk.AccAddress, sdk.Msg) {
	t.Helper()
	a := processblock.NewTestApp(t)
	processblock.CommonPreset(a)
	sender := a.NewSignableAccount("sender")
	a.FundAccount(sender, 100000000)
	msg := banktypes.NewMsgSend(sender, a.NewAccount(), sdk.NewCoins(sdk.NewInt64Coin("usei", 100)))
	// CheckTx reads the committed state, so a block commits the sender.
	a.RunBlock(nil)
	return a, sender, msg
}

// TestCheckTxReportsTimeoutHeight compares the timeout height that CheckTx reports with the one the sender signed.
func TestCheckTxReportsTimeoutHeight(t *testing.T) {
	a, sender, msg := newTimeoutHeightApp(t)
	timeoutHeight := uint64(a.LastBlockHeight() + 1)

	check := checkTxs(t, a, []signing.Tx{a.SignWithTimeoutHeight(sender, timeoutHeight, 200000, msg)})[0]
	require.Equal(t, uint32(abci.CodeTypeOK), check.Code, check.Log)
	require.Equal(t, tmutils.Some(timeoutHeight), check.TimeoutHeight)

	// A block resets the sequence number that signing advanced.
	a.RunBlock(nil)
	check = checkTxs(t, a, []signing.Tx{a.Sign(sender, 200000, msg)})[0]
	require.Equal(t, uint32(abci.CodeTypeOK), check.Code, check.Log)
	require.Equal(t, tmutils.None[uint64](), check.TimeoutHeight)
}

// TestExecutionEnforcesTimeoutHeight executes a transaction at its timeout height and another one
// a height too late. Execution refuses the late one without a fee although CheckTx accepts it, so
// the proposer has to leave it out of the block.
func TestExecutionEnforcesTimeoutHeight(t *testing.T) {
	a, sender, msg := newTimeoutHeightApp(t)
	timeoutHeight := uint64(a.LastBlockHeight() + 1)

	result := a.RunBlockDetailed([]signing.Tx{a.SignWithTimeoutHeight(sender, timeoutHeight, 200000, msg)})[0]
	require.Equal(t, uint32(abci.CodeTypeOK), result.Code, result.Log)

	late := []signing.Tx{a.SignWithTimeoutHeight(sender, timeoutHeight, 200000, msg)}
	check := checkTxs(t, a, late)[0]
	require.Equal(t, uint32(abci.CodeTypeOK), check.Code, check.Log)
	balance := a.BankKeeper.GetBalance(a.Ctx(), sender, "usei")
	result = a.RunBlockDetailed(late)[0]
	require.Equal(t, sdkerrors.ErrTxTimeoutHeight.ABCICode(), result.Code, result.Log)
	require.Equal(t, balance, a.BankKeeper.GetBalance(a.Ctx(), sender, "usei"))
}
