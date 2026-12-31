package evmonlyapp

import (
	"encoding/binary"

	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
)

// EpochRegistryRowForTesting returns the module, key and value of the FlatKV row that holds
// registry. Intended for use in tests only.
func EpochRegistryRowForTesting(registry *atypes.EpochRegistry) (string, []byte, []byte) {
	return epochRegistryModule, []byte(epochRegistryKey), epoch.Encode(registry)
}

// BlockInfoChangesForTesting returns the block info writes of a block that ran at the genesis base fees with
// gasLimit and used no gas. Intended for use in tests only.
func BlockInfoChangesForTesting(gasLimit uint64) []gigatypes.MiscChange {
	cursor := evmOnlyCursor{gasLimit: gasLimit, baseFees: genesisBaseFees()}
	blockInfo := cursor.blockInfo(0)
	changes, err := blockInfo.MiscChanges()
	if err != nil {
		panic(err)
	}
	return changes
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
