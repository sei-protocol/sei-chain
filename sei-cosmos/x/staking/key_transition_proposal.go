package staking

import (
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	govtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/gov/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/keeper"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

var _ govtypes.Content = &types.KeyTransitionProposal{}

func init() {
	govtypes.RegisterProposalType(types.ProposalTypeKeyTransition)
	govtypes.RegisterProposalTypeCodec(&types.KeyTransitionProposal{}, "cosmos-sdk/KeyTransitionProposal")
}

// NewKeyTransitionProposalHandler returns the governance handler of key
// transition proposals.
func NewKeyTransitionProposalHandler(k keeper.Keeper) govtypes.Handler {
	return func(ctx sdk.Context, content govtypes.Content) error {
		switch c := content.(type) {
		case *types.KeyTransitionProposal:
			return k.HandleKeyTransitionProposal(ctx, c)
		default:
			return sdkerrors.Wrapf(sdkerrors.ErrUnknownRequest, "unrecognized staking proposal content type: %T", c)
		}
	}
}
