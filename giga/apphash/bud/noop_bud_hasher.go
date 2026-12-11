package bud

import (
	"context"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types/mutation"
)

var _ BUDHasher = (*noOpBUDHasher)(nil)

// noOpBUDHasher is a BUDHasher that hashes and reports nothing.
type noOpBUDHasher struct{}

// NewNoOpBUDHasher returns a BUDHasher that hashes and reports nothing.
func NewNoOpBUDHasher() BUDHasher {
	return &noOpBUDHasher{}
}

func (n *noOpBUDHasher) Submit(context.Context, abevm.RoadHeight, []mutation.Mutation) error {
	// intentional no-op
	return nil
}

func (n *noOpBUDHasher) Flush(context.Context) error {
	// intentional no-op
	return nil
}

func (n *noOpBUDHasher) Close() error {
	// intentional no-op
	return nil
}
