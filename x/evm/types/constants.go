package types

import "math"

const MaxAssociateCustomMessageLength = 64

// ShellEVMTxType is the TxType of a receipt that carries the logs a Cosmos transaction's CosmWasm
// events translate to, rather than an EVM execution. The receipt store holds such receipts for blocks
// before v6.9.
const ShellEVMTxType = math.MaxUint32
