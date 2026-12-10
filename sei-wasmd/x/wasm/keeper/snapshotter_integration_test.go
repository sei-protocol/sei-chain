package keeper_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	dbm "github.com/tendermint/tm-db"

	"github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/sei-cosmos/baseapp"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	"github.com/sei-protocol/sei-chain/sei-cosmos/snapshots"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmcfg "github.com/sei-protocol/sei-chain/sei-tendermint/config"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-wasmd/x/wasm"
	"github.com/sei-protocol/sei-chain/sei-wasmd/x/wasm/keeper"
	"github.com/sei-protocol/sei-chain/sei-wasmd/x/wasm/types"
)

func TestSnapshotter(t *testing.T) {
	specs := map[string]struct {
		wasmFiles []string
	}{
		"single contract": {
			wasmFiles: []string{"./testdata/reflect.wasm"},
		},
		"multiple contract": {
			wasmFiles: []string{"./testdata/reflect.wasm", "./testdata/burner.wasm", "./testdata/reflect.wasm"},
		},
		"duplicate contracts": {
			wasmFiles: []string{"./testdata/reflect.wasm", "./testdata/reflect.wasm"},
		},
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			// setup source app
			srcWasmApp := newGenesisSnapshotApp(t)
			creator := sdk.AccAddress(ed25519.GenPrivKey().PubKey().Address())

			// store wasm codes in the next block before its hash is taken
			header := tmproto.Header{
				ChainID: srcWasmApp.ChainID,
				Height:  srcWasmApp.LastBlockHeight() + 1,
				Time:    time.Now(),
			}
			ctx, writeCodes := srcWasmApp.NewUncachedContext(false, header).CacheContext()
			wasmKeeper := srcWasmApp.WasmKeeper
			contractKeeper := keeper.NewDefaultPermissionKeeper(&wasmKeeper)

			srcCodeIDToChecksum := make(map[uint64][]byte, len(spec.wasmFiles))
			for i, v := range spec.wasmFiles {
				wasmCode, err := os.ReadFile(v)
				require.NoError(t, err)
				codeID, err := contractKeeper.Create(ctx, creator, wasmCode, nil)
				require.NoError(t, err)
				require.Equal(t, uint64(i+1), codeID)
				hash := sha256.Sum256(wasmCode)
				srcCodeIDToChecksum[codeID] = hash[:]
			}
			writeCodes()
			// create snapshot
			_, err := srcWasmApp.FinalizeBlock(
				context.Background(), &abci.RequestFinalizeBlock{Header: &header})
			require.NoError(t, err)
			_, err = srcWasmApp.Commit(context.Background())
			require.NoError(t, err)
			snapshotHeight := uint64(srcWasmApp.LastBlockHeight())
			snapshot, err := srcWasmApp.SnapshotManager().Create(snapshotHeight)
			require.NoError(t, err)
			assert.NotNil(t, snapshot)

			// when snapshot imported into dest app instance
			destWasmApp := newSnapshotApp(t)
			require.NoError(t, destWasmApp.SnapshotManager().Restore(*snapshot))
			for i := uint32(0); i < snapshot.Chunks; i++ {
				chunkBz, err := srcWasmApp.SnapshotManager().LoadChunk(snapshot.Height, snapshot.Format, i)
				require.NoError(t, err)
				end, err := destWasmApp.SnapshotManager().RestoreChunk(chunkBz)
				require.NoError(t, err)
				if end {
					break
				}
			}

			// then all wasm contracts are imported
			wasmKeeper = destWasmApp.WasmKeeper
			ctx = destWasmApp.NewUncachedContext(false, tmproto.Header{
				ChainID: "foo",
				Height:  destWasmApp.LastBlockHeight() + 1,
				Time:    time.Now(),
			})

			destCodeIDToChecksum := make(map[uint64][]byte, len(spec.wasmFiles))
			wasmKeeper.IterateCodeInfos(ctx, func(id uint64, info types.CodeInfo) bool {
				bz, err := wasmKeeper.GetByteCode(ctx, id)
				require.NoError(t, err)
				hash := sha256.Sum256(bz)
				destCodeIDToChecksum[id] = hash[:]
				assert.Equal(t, hash[:], info.CodeHash)
				return false
			})
			assert.Equal(t, srcCodeIDToChecksum, destCodeIDToChecksum)
		})
	}
}

// snapshotAppOpts are TestAppOpts for a node that can take a state sync snapshot at any
// committed height.
type snapshotAppOpts struct {
	app.TestAppOpts
}

func (o snapshotAppOpts) Get(key string) interface{} {
	switch key {
	case app.FlagSCSnapshotInterval:
		return uint32(1)
	case app.FlagSCSnapshotMinTimeInterval:
		return uint32(0)
	case app.FlagSCAsyncCommitBuffer:
		return 0
	}
	return o.TestAppOpts.Get(key)
}

// newSnapshotApp returns an App with an empty store that keeps state sync snapshots.
func newSnapshotApp(t *testing.T) *app.App {
	snapshotStore, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
	require.NoError(t, err)
	a := app.New(dbm.NewMemDB(), nil, true, map[int64]bool{}, t.TempDir(), 1, false, tmcfg.TestConfig(),
		app.MakeEncodingConfig(), wasm.EnableAllProposals, snapshotAppOpts{}, app.EmptyWasmOpts, nil,
		baseapp.SetSnapshotStore(snapshotStore), baseapp.SetSnapshotKeepRecent(2))
	t.Cleanup(func() { require.NoError(t, a.Close()) })
	return a
}

// newGenesisSnapshotApp returns a newSnapshotApp with the default genesis committed.
func newGenesisSnapshotApp(t *testing.T) *app.App {
	a := newSnapshotApp(t)
	genesis, err := json.Marshal(app.NewDefaultGenesisState(a.AppCodec()))
	require.NoError(t, err)
	_, err = a.InitChain(&abci.RequestInitChain{
		ConsensusParams: app.DefaultConsensusParams,
		ChainId:         a.ChainID,
		AppStateBytes:   genesis,
	})
	require.NoError(t, err)
	a.SetProcessProposalStateToCommit()
	_, err = a.Commit(context.Background())
	require.NoError(t, err)
	return a
}
