package evm

import "errors"

// ErrNotProducing refuses a transaction while the validator has no produce session.
var ErrNotProducing = errors.New("not producing")

// ErrTxRejected identifies a transaction rejected during decoding or admission.
var ErrTxRejected = errors.New("transaction rejected")
