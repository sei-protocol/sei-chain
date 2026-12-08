package types

import (
	"errors"
	"fmt"
)

// maxChainIDLen is the maximum length in bytes of a chain ID, equal to MaxChainIDLen of the
// Tendermint types package.
const maxChainIDLen = 50

// ChainID is the validated chain ID of a node.
type ChainID struct {
	chainID string
}

// NewChainID returns the ChainID of chainID. It returns an error for an empty chain ID and for a
// chain ID longer than 50 bytes.
func NewChainID(chainID string) (ChainID, error) {
	if chainID == "" {
		return ChainID{}, errEmptyChainID
	}
	if len(chainID) > maxChainIDLen {
		return ChainID{}, fmt.Errorf("chain ID %q is %d bytes, want at most %d", chainID, len(chainID), maxChainIDLen)
	}
	return ChainID{chainID: chainID}, nil
}

// String returns the chain ID.
func (c ChainID) String() string { return c.chainID }

// errEmptyChainID is the error for an empty chain ID.
var errEmptyChainID = errors.New("empty chain ID")

// Validate returns an error for the empty ChainID.
func (c ChainID) Validate() error {
	if c.chainID == "" {
		return errEmptyChainID
	}
	return nil
}

// ErrWrongChainID is the error for a message or a value that names a chain ID other than the
// local one.
type ErrWrongChainID struct {
	Got  string
	Want string
}

// Error implements error.
func (e ErrWrongChainID) Error() string {
	return fmt.Sprintf("wrong chain ID: got %q, want %q", e.Got, e.Want)
}

// Check returns nil when got equals c, ErrWrongChainID when got differs from c, and an error when c
// is the zero ChainID.
func (c ChainID) Check(got string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if got != c.chainID {
		return ErrWrongChainID{Got: got, Want: c.chainID}
	}
	return nil
}
