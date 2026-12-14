# Sei's EVM RPC

Sei provides the standard [Ethereum JSON-RPC API](https://ethereum.org/en/developers/docs/apis/json-rpc/).

## Ethereum endpoints

The `eth_*` methods provide the EVM-compatible view of the chain. They process EVM
transactions, ignore Cosmos-native transactions, and preserve compatibility with
Ethereum tools. They replace removed legacy methods only where the underlying data
is EVM-originated.

## Address mapping

There are no `sei_*` methods. To map between a Sei address and its associated EVM
address, call the Addr precompile at `0x0000000000000000000000000000000000001004`
through `eth_call`: `getEvmAddr(string)` returns the EVM address associated with a
`sei1…` address, and `getSeiAddr(address)` returns the reverse. Both revert when the
address is not associated.

There is no JSON-RPC method for discovering synthetic logs from Cosmos-originated
transactions, or for mapping an EVM transaction to the Cosmos transaction that
carried it.
