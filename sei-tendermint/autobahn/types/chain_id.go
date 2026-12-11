package types

import (
	"errors"
	"fmt"
)

// ChainID is the chain ID that every signed Autobahn message names. 0 is not a valid chain ID.
type ChainID uint64

// errZeroChainID is the error for chain ID 0.
var errZeroChainID = errors.New("chain ID 0")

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

// Verify returns nil when c equals want, ErrWrongChainID when c differs from want, and an error
// when want is 0.
func (c ChainID) Verify(want ChainID) error {
	if want == 0 {
		return errZeroChainID
	}
	if c != want {
		return ErrWrongChainID{Got: c, Want: want}
	}
	return nil
}
