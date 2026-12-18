package types

import (
	"fmt"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// ErrWrongChainID is the error for a chain ID that differs from the one it must match.
type ErrWrongChainID struct {
	Got  abevm.ChainID
	Want abevm.ChainID
}

func (e ErrWrongChainID) Error() string {
	return fmt.Sprintf("wrong chain ID: got %d, want %d", e.Got, e.Want)
}

// VerifyChainID returns ErrWrongChainID when got differs from want.
func VerifyChainID(got, want abevm.ChainID) error {
	if got != want {
		return ErrWrongChainID{Got: got, Want: want}
	}
	return nil
}
