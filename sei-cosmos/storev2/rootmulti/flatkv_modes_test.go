package rootmulti

// WriteMode / Query path coverage: SS, proof, missing-key, async restart.

import (
	"context"
	"fmt"
	"testing"

	storerootmulti "github.com/sei-protocol/sei-chain/sei-cosmos/store/rootmulti"
	"github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Query with SS enabled
// ---------------------------------------------------------------------------

func TestFlatKVQueryWithSSAndReadMode(t *testing.T) {
	scCfg := dualWriteConfig()
	ssCfg := seidbconfig.DefaultStateStoreConfig()
	ssCfg.Enable = true
	ssCfg.AsyncWriteBuffer = 0

	store, storeKeys := newTestRootMultiWithSS(t, t.TempDir(), scCfg, ssCfg)
	defer func() { require.NoError(t, store.Close()) }()

	evmData := newEVMTestData(0x88)

	cms := store.CacheMultiStore()
	cms.GetKVStore(storeKeys["acc"]).Set([]byte("acct1"), []byte{1})
	cms.GetKVStore(storeKeys["evm"]).Set(evmData.storKey, makeSlot(0x01, 0xAA))
	cms.Write()
	c1 := finalizeBlock(t, store)
	require.Equal(t, int64(1), c1.version)

	cms = store.CacheMultiStore()
	cms.GetKVStore(storeKeys["acc"]).Set([]byte("acct1"), []byte{2})
	cms.GetKVStore(storeKeys["evm"]).Set(evmData.storKey, makeSlot(0x02, 0xBB))
	cms.Write()
	c2 := finalizeBlock(t, store)
	require.Equal(t, int64(2), c2.version)

	waitUntilSSVersion(t, store, c2.version)

	resp := store.Query(context.Background(), abci.RequestQuery{
		Path:   "/acc/key",
		Data:   []byte("acct1"),
		Height: c1.version,
		Prove:  false,
	})
	require.EqualValues(t, 0, resp.Code, "cosmos query failed: %s", resp.Log)
	require.Equal(t, []byte{1}, resp.Value)

	resp = store.Query(context.Background(), abci.RequestQuery{
		Path:   "/evm/key",
		Data:   evmData.storKey,
		Height: c1.version,
		Prove:  false,
	})
	require.EqualValues(t, 0, resp.Code, "evm query failed: %s", resp.Log)
	require.Equal(t, makeSlot(0x01, 0xAA), resp.Value)

	resp = store.Query(context.Background(), abci.RequestQuery{
		Path:   "/evm/key",
		Data:   evmData.storKey,
		Height: c2.version,
		Prove:  false,
	})
	require.EqualValues(t, 0, resp.Code, "evm latest query failed: %s", resp.Log)
	require.Equal(t, makeSlot(0x02, 0xBB), resp.Value)

	// Proof path (SC).
	resp = store.Query(context.Background(), abci.RequestQuery{
		Path:   "/evm/key",
		Data:   evmData.storKey,
		Height: c1.version,
		Prove:  true,
	})
	require.EqualValues(t, 0, resp.Code, "evm proof query failed: %s", resp.Log)
	require.Equal(t, makeSlot(0x01, 0xAA), resp.Value)
	require.NotNil(t, resp.ProofOps, "proof should be present")
	require.NotEmpty(t, resp.ProofOps.Ops, "proof ops should not be empty")

	// Actually verify the ics23 proof against the v1 app hash. The rootmulti
	// proof is composed of (inner) iavl commitment op for the key + (outer)
	// simple-merkle commitment op keyed by the store name. The decoded proof
	// operators consume the keypath from the last key to the first, so the
	// keypath must be "/<storeName>/<keybytes>". Binary keys are hex-encoded
	// via the "x:" prefix.
	prt := storerootmulti.DefaultProofRuntime()
	keypath := fmt.Sprintf("/evm/x:%X", evmData.storKey)
	require.NoError(t,
		prt.VerifyValue(resp.ProofOps, c1.hash, keypath, makeSlot(0x01, 0xAA)),
		"ics23 proof must verify against the v1 app hash")

	require.Error(t,
		prt.VerifyValue(resp.ProofOps, c1.hash, keypath, makeSlot(0x01, 0xBB)),
		"proof verification must reject a tampered value")
}

// ---------------------------------------------------------------------------
// Query for non-existent keys — read path error / empty-value semantics
//
// TestFlatKVQueryWithSSAndReadMode covers the happy path for Query; this
// test pins the rootmulti Query behavior for keys that were never written,
// across the three interesting code paths: cosmos module (acc), EVM module
// via the SS path (Prove=false), and EVM module via the SC path
// (Prove=true, which falls back to SC since SS cannot produce proofs). A
// regression in any of these that started returning stale values or a
// non-zero error code for a missing key would be a silent consensus /
// client-compat bug, so we assert Code=0 and Value=nil explicitly.
// ---------------------------------------------------------------------------

func TestFlatKVQueryNonExistentKey(t *testing.T) {
	scCfg := dualWriteConfig()
	ssCfg := seidbconfig.DefaultStateStoreConfig()
	ssCfg.Enable = true
	ssCfg.AsyncWriteBuffer = 0

	store, storeKeys := newTestRootMultiWithSS(t, t.TempDir(), scCfg, ssCfg)
	defer func() { require.NoError(t, store.Close()) }()

	// Commit one block so the store has a version > 0 to query against.
	// We write to acc/evm so the queried keys below are genuinely absent
	// (not just "pre-any-write").
	evmData := newEVMTestData(0x99)
	cms := store.CacheMultiStore()
	cms.GetKVStore(storeKeys["acc"]).Set([]byte("acct1"), []byte{1})
	cms.GetKVStore(storeKeys["evm"]).Set(evmData.storKey, makeSlot(0x01, 0xAA))
	cms.Write()
	c1 := finalizeBlock(t, store)
	require.Equal(t, int64(1), c1.version)

	waitUntilSSVersion(t, store, c1.version)

	// Missing acc key — cosmos module path, no proof.
	resp := store.Query(context.Background(), abci.RequestQuery{
		Path:   "/acc/key",
		Data:   []byte("missing-acct"),
		Height: c1.version,
		Prove:  false,
	})
	require.EqualValuesf(t, 0, resp.Code, "non-existent acc query should succeed: %s", resp.Log)
	require.Nil(t, resp.Value, "non-existent acc key should return nil value")

	// Missing evm key — SS path, no proof. Uses an evm storage-kind key that
	// was never written.
	missingEVM := newEVMTestData(0xAA)
	resp = store.Query(context.Background(), abci.RequestQuery{
		Path:   "/evm/key",
		Data:   missingEVM.storKey,
		Height: c1.version,
		Prove:  false,
	})
	require.EqualValuesf(t, 0, resp.Code, "non-existent evm query should succeed: %s", resp.Log)
	require.Nil(t, resp.Value, "non-existent evm key should return nil value")

	// Missing evm key — SC path, proof requested. ics23 should produce an
	// absence proof; Code=0 with nil Value is the expected shape.
	resp = store.Query(context.Background(), abci.RequestQuery{
		Path:   "/evm/key",
		Data:   missingEVM.storKey,
		Height: c1.version,
		Prove:  true,
	})
	require.EqualValuesf(t, 0, resp.Code, "non-existent evm proof query should succeed: %s", resp.Log)
	require.Nil(t, resp.Value, "non-existent evm key should return nil value even with proof")
	require.NotNilf(t, resp.ProofOps, "absence proof should be present for Prove=true")
}

// ---------------------------------------------------------------------------
// TestFlatKVSSAsyncRestartConsistency: SS async writes + restart
//
// TestFlatKVQueryWithSSAndReadMode keeps SS in synchronous mode
// (AsyncWriteBuffer = 0) and only looks at a single live store. That leaves
// two integration gaps:
//
//   * The production deployment sets AsyncWriteBuffer = 100 by default. SS
//     commits race behind SC and are only "flushed" on a best-effort basis
//     (Pebble is opened with NoSync), so this path was never driven through
//     rootmulti with more than a couple of commits and a subsequent reopen.
//
//   * On store reopen, composite.NewCompositeStateStore invokes
//     RecoverCompositeStateStore, which replays the SS changelog from the
//     current SS version forward. The integration-level path that actually
//     triggers this replay on the happy "clean shutdown + reopen" path is
//     otherwise untested at the rootmulti layer; only sei-db level tests
//     exercise it.
//
// This test therefore configures SS with AsyncWriteBuffer > 0, commits
// several blocks (including an EVM-touching block at a retained height),
// waits for SS to catch up, closes and reopens the store, and verifies that
// historical cosmos and EVM reads via rootmulti (SS path, no proof) still
// return the originally committed values.
//
// NOTE: a true kill-9 crash cannot be simulated without a subprocess because
// the in-process Close() drains the async queue. For kill-9 style coverage
// of SS see sei-db/state_db/ss/composite/recovery_test.go
// (TestRecoverCompositeStateStore, TestSyncEVMStoreBehind).
// ---------------------------------------------------------------------------

func TestFlatKVSSAsyncRestartConsistency(t *testing.T) {
	home := t.TempDir()

	scCfg := dualWriteConfig()
	ssCfg := seidbconfig.DefaultStateStoreConfig()
	ssCfg.Enable = true
	ssCfg.AsyncWriteBuffer = 100 // production default

	openStore := func() (*Store, map[string]*types.KVStoreKey) {
		return newTestRootMultiWithSS(t, home, scCfg, ssCfg)
	}

	store, storeKeys := openStore()

	evmData := newEVMTestData(0x89)

	type committed struct {
		version  int64
		accVal   []byte
		evmVal   []byte
		appHash  []byte
		hasEVM   bool
		hasCosmo bool
	}
	history := make(map[int64]committed)

	// Drive N commits: EVM-only on odd blocks, cosmos-only on even blocks so
	// both SS routes (evm_ss and cosmos_ss) are exercised.
	const numBlocks = 6
	for block := 1; block <= numBlocks; block++ {
		cms := store.CacheMultiStore()
		b := byte(block)

		var acc, evmVal []byte
		var hasEVM, hasCosmo bool

		if block%2 == 1 {
			evmVal = makeSlot(b, 0xA1)
			cms.GetKVStore(storeKeys["evm"]).Set(evmData.storKey, evmVal)
			hasEVM = true
		} else {
			acc = []byte{b, 0x33}
			cms.GetKVStore(storeKeys["acc"]).Set([]byte("acct1"), acc)
			hasCosmo = true
		}

		cms.Write()
		_, err := store.GetWorkingHash()
		require.NoError(t, err)
		cid := store.Commit(true)

		history[cid.Version] = committed{
			version:  cid.Version,
			accVal:   acc,
			evmVal:   evmVal,
			appHash:  cid.Hash,
			hasEVM:   hasEVM,
			hasCosmo: hasCosmo,
		}
	}

	// Wait for SS to catch up, then close. Close is expected to drain the
	// async queue; a true crash window is not in scope at this layer.
	latestVersion := int64(numBlocks)
	waitUntilSSVersion(t, store, latestVersion)
	require.NoError(t, store.Close())

	// Reopen. This triggers RecoverCompositeStateStore's WAL replay path.
	store2, _ := openStore()
	defer func() { require.NoError(t, store2.Close()) }()

	require.Equal(t, latestVersion, store2.LastCommitID().Version,
		"SC version after reopen should equal the last committed version")
	require.Equal(t, history[latestVersion].appHash, store2.lastCommitInfo.Hash(),
		"app hash after reopen should match the last committed app hash")

	// SS must have caught up (replay completed); otherwise historical SS
	// queries below will observe a stale view.
	waitUntilSSVersion(t, store2, latestVersion)

	// Historical SS reads for the committed versions must return the
	// originally committed values.
	for v := int64(1); v <= latestVersion; v++ {
		rec := history[v]
		if rec.hasCosmo {
			resp := store2.Query(context.Background(), abci.RequestQuery{
				Path:   "/acc/key",
				Data:   []byte("acct1"),
				Height: v,
				Prove:  false,
			})
			require.EqualValuesf(t, 0, resp.Code, "cosmos query v%d failed: %s", v, resp.Log)
			require.Equalf(t, rec.accVal, resp.Value,
				"SS cosmos value at v%d should match committed value", v)
		}
		if rec.hasEVM {
			resp := store2.Query(context.Background(), abci.RequestQuery{
				Path:   "/evm/key",
				Data:   evmData.storKey,
				Height: v,
				Prove:  false,
			})
			require.EqualValuesf(t, 0, resp.Code, "evm query v%d failed: %s", v, resp.Log)
			require.Equalf(t, rec.evmVal, resp.Value,
				"SS evm value at v%d should match committed value", v)
		}
	}
}

// TestFlatKVOnlyProofQueryReturnsNotSupported checks that a proof query against a store served from
// flatkv returns ErrNotSupported at the latest and at a historical height.
func TestFlatKVOnlyProofQueryReturnsNotSupported(t *testing.T) {
	store, storeKeys := newTestRootMulti(t, t.TempDir(), flatKVOnlyConfig())
	defer func() { require.NoError(t, store.Close()) }()
	evmData := newEVMTestData(0x5A)
	c1 := simulateFlatKVOnlyBlock(t, store, storeKeys, 1, evmData)
	simulateFlatKVOnlyBlock(t, store, storeKeys, 2, evmData)

	for _, tc := range []struct {
		path   string
		key    []byte
		height int64
	}{
		{"/acc/key", []byte("acct1"), 0},
		{"/evm/key", evmData.storKey, 0},
		{"/acc/key", []byte("acct1"), c1.version},
	} {
		var resp abci.ResponseQuery
		require.NotPanics(t, func() {
			resp = store.Query(context.Background(), abci.RequestQuery{Path: tc.path, Data: tc.key, Height: tc.height, Prove: true})
		})
		require.Equalf(t, sdkerrors.ErrNotSupported.ABCICode(), resp.Code, "%s at %d: %s", tc.path, tc.height, resp.Log)
		require.Equal(t, sdkerrors.ErrNotSupported.Codespace(), resp.Codespace)
		require.Contains(t, resp.Log, "state proofs not supported")
	}
}
