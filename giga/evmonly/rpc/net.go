package rpc

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

type netAPI struct {
	backend Backend
}

func (api *netAPI) Version(_ context.Context) string {
	return fmt.Sprintf("%d", api.backend.EvmChainID())
}

// PeerCount returns the number of remote nodes this node exchanges blocks with.
func (api *netAPI) PeerCount(_ context.Context) hexutil.Uint {
	return hexutil.Uint(api.backend.PeerCount()) //nolint:gosec // a peer count is never negative
}
