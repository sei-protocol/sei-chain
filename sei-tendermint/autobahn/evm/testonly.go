package evm

import (
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// TestEvmTx returns a transaction fixture with the given sender.
func TestEvmTx(tx *ethtypes.Transaction, sender common.Address) EvmTx {
	return EvmTx{tx: tx, sender: sender}
}

// TestSignedEvmTx parses a signed test transaction with the signer for its chain.
func TestSignedEvmTx(tx *ethtypes.Transaction) EvmTx {
	signer := NewSigner(ethtypes.LatestSignerForChainID(tx.ChainId()), 0, 1)
	return utils.OrPanic1(signer.ParseTx(utils.OrPanic1(tx.MarshalBinary()))).EvmTx()
}

// TestCountingSigner counts sender recovery calls made to an Ethereum signer.
type TestCountingSigner struct {
	ethtypes.Signer
	Calls atomic.Uint64
}

func (s *TestCountingSigner) Sender(tx *ethtypes.Transaction) (common.Address, error) {
	s.Calls.Add(1)
	return s.Signer.Sender(tx)
}

// epochSnapshotApp serves the current snapshot of a test epoch registry and a fixed chain ID.
type epochSnapshotApp struct {
	Application
	snapshot func() *types.EpochRegistry
	chainID  types.ChainID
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
func TestEpochAppOnChain(registry interface{ Snapshot() *types.EpochRegistry }, chainID types.ChainID) *Proxy {
	snapshot := func() *types.EpochRegistry { return types.TestRegistryOnChain(registry.Snapshot(), chainID) }
	return NewProxy(epochSnapshotApp{snapshot: snapshot, chainID: chainID})
}
