package types

import (
	"fmt"
)

// ChainID is the chain ID that every signed Autobahn message names. 0 is not a valid chain ID.
type ChainID uint64

// ErrWrongChainID is the error for a message or a value that names a chain ID other than the
// local one.
type ErrWrongChainID struct {
	Got  ChainID
	Want ChainID
}

// Error implements error.
func (e ErrWrongChainID) Error() string {
	return fmt.Sprintf("wrong chain ID: got %d, want %d", e.Got, e.Want)
}

// Verify returns ErrWrongChainID when c differs from want, and nil otherwise.
func (c ChainID) Verify(want ChainID) error {
	if c != want {
		return ErrWrongChainID{Got: c, Want: want}
	}
	return nil
}
