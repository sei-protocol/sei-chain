package precompiles

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// FeeCollector is the coinbase EVM-only blocks pay their fees to. It is V2's
// EVM coinbase, the EVM address of the fee_collector module account: a CREATE
// address of the ecrecover precompile, so no key controls it and no contract
// can be deployed to it.
var FeeCollector = crypto.CreateAddress(common.BytesToAddress([]byte{1}), 42)

// Escrow returns the account the precompile at owner holds name's funds in, an
// address no key controls.
func Escrow(owner common.Address, name string) common.Address {
	return common.BytesToAddress(crypto.Keccak256([]byte("sei.evmonly.escrow"), owner[:], []byte(name))[12:])
}
