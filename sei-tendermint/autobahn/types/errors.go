package types

import (
	"errors"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// ErrNotFound indicates that requested data is not yet available.
var ErrNotFound = errors.New("not found")

// ErrUnexpectedHeight indicates a repeated, skipped, stale, or unrepresentable write height.
var ErrUnexpectedHeight = errors.New("unexpected road height")

// ErrMissingQC indicates that an application proposal has no stored CommitQC.
var ErrMissingQC = errors.New("missing CommitQC")

// ErrMissingAppProposal indicates that an AppQC has no stored application proposal.
var ErrMissingAppProposal = errors.New("missing AppProposal")

// ErrPruned indicates that requested data is outside retained history.
var ErrPruned = evm.ErrPruned

// ErrQCBlocksMismatch indicates inconsistent RoadBlock metadata, hash, or lane blocks.
var ErrQCBlocksMismatch = errors.New("QC blocks do not match headers")

// ErrParentMismatch indicates a road block header that does not follow the road block before it.
var ErrParentMismatch = errors.New("road block parent mismatch")
