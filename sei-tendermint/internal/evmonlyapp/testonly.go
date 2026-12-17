package evmonlyapp

import (
	"encoding/binary"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
)

// EpochRegistryRowForTesting returns the module, key and value of the FlatKV row that holds
// registry. Intended for use in tests only.
func EpochRegistryRowForTesting(registry *atypes.EpochRegistry) (string, []byte, []byte) {
	return epochRegistryModule, []byte(epochRegistryKey), epoch.Encode(registry)
}

// CursorRowForTesting returns the module, key and value of the cursor row of block height, with the
// genesis base fees. Intended for use in tests only.
func CursorRowForTesting(height int64) (string, []byte, []byte) {
	cursor := evmOnlyCursor{height: abevm.EvmHeight(height), baseFees: genesisBaseFees()}
	return evmOnlyCursorModule, []byte(evmOnlyCursorKey), cursor.encode()
}

// ChainIDRowForTesting returns the module, key and value of the chain ID row that the application
// commits with every block on chain chainID. Intended for use in tests only.
func ChainIDRowForTesting(chainID uint64) (string, []byte, []byte) {
	return evmOnlyCursorModule, []byte(evmOnlyChainIDKey), binary.BigEndian.AppendUint64(nil, chainID)
}

// GenesisAllocRowForTesting returns the module, key and value of the row that records alloc as the
// one the chain started with. Intended for use in tests only.
func GenesisAllocRowForTesting(alloc GenesisAlloc) (string, []byte, []byte) {
	change := alloc.miscChange()
	return change.Module, change.Key, change.Value
}
