package evm

import "errors"

// ErrNotProducing refuses a transaction while the validator has no produce session.
var ErrNotProducing = errors.New("not producing")
