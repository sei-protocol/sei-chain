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

// Check returns nil when got equals c, ErrWrongChainID when got differs from c, and an error when c
// is 0.
func (c ChainID) Check(got ChainID) error {
	if c == 0 {
		return errZeroChainID
	}
	if got != c {
		return ErrWrongChainID{Got: got, Want: c}
	}
	return nil
}
