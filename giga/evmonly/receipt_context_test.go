package evmonly

import (
	"context"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
)

func newReceiptContext(ctx context.Context, height int64) sdk.Context {
	return sdk.NewContext(nil, tmproto.Header{Height: height}, false).WithContext(ctx)
}
