package types

import (
	"errors"
	"fmt"
)

// ChainID is the validated chain ID of a node.
type ChainID struct {
	chainID uint64
}

// NewChainID returns the ChainID of chainID. It returns an error for chain ID 0.
func NewChainID(chainID uint64) (ChainID, error) {
	if chainID == 0 {
		return ChainID{}, errZeroChainID
	}
	return ChainID{chainID: chainID}, nil
}

// Number returns the chain ID as a number.
func (c ChainID) Number() uint64 { return c.chainID }

// String returns the chain ID in decimal.
func (c ChainID) String() string { return fmt.Sprint(c.chainID) }

// errZeroChainID is the error for chain ID 0.
var errZeroChainID = errors.New("chain ID 0")

// Validate returns an error for the zero ChainID.
func (c ChainID) Validate() error {
	if c.chainID == 0 {
		return errZeroChainID
	}
	return nil
}

// ErrWrongChainID is the error for a message or a value that names a chain ID other than the
// local one.
type ErrWrongChainID struct {
	Got  uint64
	Want uint64
}

// Error implements error.
func (e ErrWrongChainID) Error() string {
	return fmt.Sprintf("wrong chain ID: got %d, want %d", e.Got, e.Want)
}

// Check returns nil when got equals c, ErrWrongChainID when got differs from c, and an error when c
// is the zero ChainID.
func (c ChainID) Check(got uint64) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if got != c.chainID {
		return ErrWrongChainID{Got: got, Want: c.chainID}
	}
	return nil
}
