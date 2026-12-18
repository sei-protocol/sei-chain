package app

import (
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

// epochSnapshotApp serves the current snapshot of a test epoch registry and a fixed chain ID.
type epochSnapshotApp struct {
	Application
	snapshot func() *types.EpochRegistry
	chainID  abevm.ChainID
}

func (a epochSnapshotApp) EpochRegistry() (*types.EpochRegistry, error) {
	return a.snapshot(), nil
}

func (a epochSnapshotApp) EvmChainID() uint64 { return uint64(a.chainID) }

// TestEpochApp returns an EVM proxy on types.TestChainID whose epoch registry is registry's
// current snapshot. Intended for use in tests only.
func TestEpochApp(registry interface{ Snapshot() *types.EpochRegistry }) *Proxy {
	return NewProxy(epochSnapshotApp{snapshot: registry.Snapshot, chainID: types.TestChainID})
}

// TestEpochAppOnChain returns an EVM proxy on chainID whose epoch registry is a copy of registry's
// current snapshot with every committee rebuilt on chainID. Intended for use in tests only.
func TestEpochAppOnChain(registry interface{ Snapshot() *types.EpochRegistry }, chainID abevm.ChainID) *Proxy {
	snapshot := func() *types.EpochRegistry { return types.TestRegistryOnChain(registry.Snapshot(), chainID) }
	return NewProxy(epochSnapshotApp{snapshot: snapshot, chainID: chainID})
}
