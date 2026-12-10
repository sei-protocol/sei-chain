package producer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/avail"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

type txSpec struct {
	SigningKey      [32]byte
	Address         common.Address
	Nonce           uint64
	GasWanted       uint64
	GasPrice        uint64
	GasEstimated    uint64
	RequiredBalance uint64
	ShouldFail      bool
	ID              common.Hash
	Payload         [32]byte
	Value           uint64
	// PaddingLen zero bytes follow the encoded spec in the transaction's data.
	PaddingLen uint32
	// AuthorityKey, when set, makes the transaction a set-code transaction carrying one
	// authorization signed with it.
	AuthorityKey [32]byte
}

func (tx *txSpec) transaction() *ethtypes.Transaction {
	if tx.AuthorityKey != ([32]byte{}) {
		return tx.setCodeTransaction()
	}
	return tx.transactionWithGasPrice(new(big.Int).SetUint64(tx.GasPrice))
}

// data returns the encoded spec followed by PaddingLen zero bytes.
func (tx *txSpec) data() []byte {
	data := utils.OrPanic1(binary.Append(nil, binary.BigEndian, tx))
	return append(data, make([]byte, tx.PaddingLen)...)
}

func (tx *txSpec) transactionWithGasPrice(price *big.Int) *ethtypes.Transaction {
	return tx.signTransaction(&ethtypes.LegacyTx{
		Nonce: tx.Nonce, Gas: tx.GasWanted, GasPrice: price, Value: new(big.Int).SetUint64(tx.Value), Data: tx.data(),
	})
}

func (tx *txSpec) transactionWithFeeCaps(tip, fee uint64) *ethtypes.Transaction {
	return tx.signTransaction(&ethtypes.DynamicFeeTx{
		ChainID: big.NewInt(1), Nonce: tx.Nonce, Gas: tx.GasWanted,
		GasTipCap: new(big.Int).SetUint64(tip), GasFeeCap: new(big.Int).SetUint64(fee),
		Value: new(big.Int).SetUint64(tx.Value), Data: tx.data(),
	})
}

// setCodeTransaction returns tx as a set-code transaction carrying one authorization signed with
// AuthorityKey.
func (tx *txSpec) setCodeTransaction() *ethtypes.Transaction {
	authorityKey := utils.OrPanic1(crypto.ToECDSA(tx.AuthorityKey[:]))
	auth := utils.OrPanic1(ethtypes.SignSetCode(authorityKey, ethtypes.SetCodeAuthorization{
		ChainID: *uint256.NewInt(1),
		Address: common.Address{1},
	}))
	return tx.signTransaction(&ethtypes.SetCodeTx{
		ChainID:   uint256.NewInt(1),
		Nonce:     tx.Nonce,
		Gas:       tx.GasWanted,
		GasFeeCap: uint256.NewInt(tx.GasPrice),
		GasTipCap: uint256.NewInt(tx.GasPrice),
		To:        common.Address{2},
		Value:     uint256.NewInt(tx.Value),
		Data:      tx.data(),
		AuthList:  []ethtypes.SetCodeAuthorization{auth},
	})
}

func (tx *txSpec) signTransaction(data ethtypes.TxData) *ethtypes.Transaction {
	unsigned := ethtypes.NewTx(data)
	key := utils.OrPanic1(crypto.ToECDSA(tx.SigningKey[:]))
	return utils.OrPanic1(ethtypes.SignTx(unsigned, ethtypes.LatestSignerForChainID(big.NewInt(1)), key))
}

func (tx *txSpec) encode() []byte { return utils.OrPanic1(tx.transaction().MarshalBinary()) }

func decodeTxSpec(raw []byte) (*txSpec, error) {
	tx := new(ethtypes.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return nil, err
	}
	return decodeTxSpecData(tx.Data())
}

func decodeTxSpecData(data []byte) (*txSpec, error) {
	var tx txSpec
	n, err := binary.Decode(data, binary.BigEndian, &tx)
	if err != nil {
		return nil, err
	}
	if len(data) != n+int(tx.PaddingLen) {
		return nil, fmt.Errorf("bad length")
	}
	return &tx, nil
}

func (tx *txSpec) asResponse() abevm.CheckTxResp {
	return abevm.CheckTxResp{GasEstimated: tx.GasEstimated}
}

func (env *testEnv) genTx(rng utils.Rng, addr common.Address, nonce uint64) abevm.EvmTxRaw {
	return env.parseTx(env.genTxSpec(rng, addr, nonce).encode())
}

func (env *testEnv) epochParams() *types.EpochParams {
	return env.state.epochParams()
}

func (env *testEnv) genTxSpec(rng utils.Rng, addr common.Address, nonce uint64) *txSpec {
	params := env.epochParams()
	gasBase := int(params.MaxGasWanted() / params.MaxTxs())
	gasJitter := min(gasBase, 10)
	return &txSpec{
		Address:    addr,
		SigningKey: env.accounts.SigningKey(addr),
		Nonce:      nonce,
		// We randomize the gas in a way that both gas wanted and tx count limit have a chance of being exercised.
		GasWanted:    min(params.MaxGasWanted(), uint64(gasBase-gasJitter+rng.Intn(2*gasJitter))),
		GasEstimated: uint64(rng.Int63n(int64(params.MaxGas()))),
		ID:           common.Hash(utils.GenBytes(rng, len(common.Hash{}))),
		Payload:      [32]byte(utils.GenBytes(rng, 32)),
	}
}

type testAppInner struct {
	keys    map[common.Address][32]byte
	nonces  map[common.Address]uint64
	appHash types.AppHash
	// balances CheckTx reports, for the accounts that have one.
	balances  map[common.Address]uint256.Int
	delegated map[common.Address]bool
}

// Application tracking evm nonces.
type testApp struct {
	abevm.Application
	inner   utils.Mutex[*testAppInner]
	checked utils.AtomicSend[uint64]
}

func newTestApp() *testApp {
	return &testApp{
		checked: utils.NewAtomicSend[uint64](0),
		inner: utils.NewMutex(&testAppInner{
			keys:      map[common.Address][32]byte{},
			nonces:    map[common.Address]uint64{},
			balances:  map[common.Address]uint256.Int{},
			delegated: map[common.Address]bool{},
		}),
	}
}

// SetBalance makes CheckTx report balance for addr.
func (a *testApp) SetBalance(addr common.Address, balance uint64) {
	for inner := range a.inner.Lock() {
		inner.balances[addr] = *uint256.NewInt(balance)
	}
}

// SetNonce sets addr's committed nonce.
func (a *testApp) SetNonce(addr common.Address, nonce uint64) {
	for inner := range a.inner.Lock() {
		inner.nonces[addr] = nonce
	}
}

// SetDelegated makes CheckTx report that addr holds an EIP-7702 delegation.
func (a *testApp) SetDelegated(addr common.Address) {
	for inner := range a.inner.Lock() {
		inner.delegated[addr] = true
	}
}

func (a *testApp) NewAccount(rng utils.Rng) (common.Address, uint64) {
	key := utils.OrPanic1(crypto.ToECDSA(utils.GenBytes(rng, 32)))
	addr := crypto.PubkeyToAddress(key.PublicKey)
	nonce := uint64(rng.Intn(10000))
	for inner := range a.inner.Lock() {
		inner.nonces[addr] = nonce
		inner.keys[addr] = [32]byte(crypto.FromECDSA(key))
	}
	return addr, nonce
}

func (a *testApp) SigningKey(addr common.Address) [32]byte {
	for inner := range a.inner.Lock() {
		return inner.keys[addr]
	}
	panic("unreachable")
}

type accountApp interface {
	abevm.Application
	SigningKey(common.Address) [32]byte
}

func (a *testApp) Cfg() *Config {
	return &Config{}
}

func (a *testApp) EvmChainID() uint64 { return 1 }

func (a *testApp) EvmNonce(addr common.Address) uint64 {
	for inner := range a.inner.Lock() {
		return inner.nonces[addr]
	}
	panic("unreachable")
}

// EvmCommittedNonce matches EvmNonce: the test app has no commit in flight.
func (a *testApp) EvmCommittedNonce(addr common.Address) uint64 {
	return a.EvmNonce(addr)
}

func (a *testApp) CheckTx(tx abevm.EvmTx) (abevm.CheckTxResp, error) {
	defer func() {
		for range a.inner.Lock() {
			a.checked.Store(a.checked.Load() + 1)
		}
	}()
	spec, err := decodeTxSpecData(tx.Data())
	if err != nil {
		return abevm.CheckTxResp{}, err
	}
	resp := spec.asResponse()
	for inner := range a.inner.Lock() {
		resp.CommittedNonce = inner.nonces[tx.Sender()]
		if balance, ok := inner.balances[tx.Sender()]; ok {
			resp.SenderBalance = utils.Some(balance)
		}
		resp.SenderDelegated = inner.delegated[tx.Sender()]
	}
	return resp, nil
}

func (a *testApp) FinalizeBlock(_ context.Context, req abevm.FinalizeBlockReq) (abevm.FinalizeBlockResp, error) {
	for inner := range a.inner.Lock() {
		for _, txRaw := range req.Txs {
			tx, err := decodeTxSpecData(txRaw.Data())
			if err != nil {
				return abevm.FinalizeBlockResp{}, fmt.Errorf("decodeTxSpec(): %w", err)
			}
			if inner.nonces[tx.Address] == tx.Nonce && !tx.ShouldFail {
				inner.nonces[tx.Address] += 1
			}
		}
		h := sha256.Sum256(slices.Concat(req.Hash[:], inner.appHash[:]))
		inner.appHash = h[:]
		return abevm.FinalizeBlockResp{}, nil
	}
	panic("unreachable")
}

type testEnvInner struct {
	sequenced map[common.Address][]*txSpec
}

// Single node consensus network for testing mempool behavior.
type testEnv struct {
	state     *State
	consensus *consensus.State
	data      *data.State
	app       *abevm.Proxy
	signer    *abevm.Signer
	accounts  accountApp

	inner           utils.Mutex[*testEnvInner]
	executionPaused utils.Watch[*bool]
}

func (env *testEnv) Run(ctx context.Context) error {
	return utils.IgnoreCancel(scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.Spawn(func() error { return env.data.Run(ctx) })
		s.Spawn(func() error { return env.consensus.Run(ctx) })
		s.Spawn(func() error { return consensus.RunTestNetwork(ctx, utils.Slice(env.consensus)) })
		s.Spawn(func() error { return env.state.Run(ctx) })
		// Process blocks.
		stats := blockStats{}
		laneBlocks := 0
		firstBlock := env.data.Anchor().Load().Epochs[0].RoadRange().First
		for i := firstBlock; ; i += 1 {
			// Wait for the next block to be finalized.
			b, err := env.data.RoadBlock(ctx, i)
			if err != nil {
				return fmt.Errorf("env.data.RoadBlock(): %w", err)
			}

			qc, err := env.data.QC(ctx, i)
			if err != nil {
				return err
			}
			if len(qc.Headers()) > 0 {
				for paused, ctrl := range env.executionPaused.Lock() {
					if err := ctrl.WaitUntil(ctx, func() bool { return !*paused }); err != nil {
						return err
					}
				}
			}
			for offset := range qc.Headers() {
				block, err := env.data.Block(ctx, types.LaneBlockPos{Height: i, Offset: uint64(offset)})
				if err != nil {
					return err
				}
				// Check that adding first transaction to the previous block would exceed the limit.
				if laneBlocks > 0 {
					tx, err := decodeTxSpec(block.Payload().Txs()[0])
					if err != nil {
						return fmt.Errorf("decodeTxSpec(): %w", err)
					}
					if stats.Push(tx, env.epochParams()) {
						return fmt.Errorf("block sealed too early")
					}
				}

				// Check that block does not exceed limits.
				stats = blockStats{}
				for _, txRaw := range block.Payload().Txs() {
					tx, err := decodeTxSpec(txRaw)
					if err != nil {
						return fmt.Errorf("decodeTxSpec(): %w", err)
					}
					for inner := range env.inner.Lock() {
						inner.sequenced[tx.Address] = append(inner.sequenced[tx.Address], tx)
					}
					if !stats.Push(tx, env.epochParams()) {
						return fmt.Errorf("block sealed too late")
					}
				}

				laneBlocks++
			}

			// Mark block as executed.
			raw := make([]abevm.RawTx, len(b.Txs()))
			for i, tx := range b.Txs() {
				raw[i] = tx
			}
			txs := utils.OrPanic1(env.signer.ParseTxs(raw))
			env.signer.ForgetTxs(txs)
			_, err = env.app.FinalizeBlock(ctx, abevm.FinalizeBlockReq{Txs: txs, Hash: common.Hash(b.Header().Hash())})
			if err != nil {
				return fmt.Errorf("app.FinalizeBlock(): %w", err)
			}
			appHash := env.app.Info().LastBlockAppHash
			if err := env.data.PushAppHash(ctx, i, appHash); err != nil {
				return err
			}
		}
	}))
}

func newTestEnv(t testing.TB, rng utils.Rng, cfg *Config, app accountApp) *testEnv {
	params := types.DefaultEpochParams()
	paramsBuilder := params.ToBuilder()
	paramsBuilder.RoadInterval = time.Hour
	paramsBuilder.ViewTimeout = 2 * time.Hour
	params = utils.OrPanic1(paramsBuilder.Build())
	return newTestEnvWithParams(t, rng, cfg, app, params)
}

func newTestEnvWithParams(t testing.TB, rng utils.Rng, cfg *Config, app accountApp, params *types.EpochParams) *testEnv {
	env, _, _ := newTestEnvN(t, rng, 1, cfg, app, params)
	return env
}

func newTestEnvN(t testing.TB, rng utils.Rng, n int, cfg *Config, app accountApp, params *types.EpochParams) (*testEnv, *epoch.TestRegistry, []types.SecretKey) {
	registry, keys := epoch.GenRegistryWithParams(rng, n, params)
	store := blockstore.NewTestStore(t)
	dataState := utils.OrPanic1(data.NewState(&data.Config{App: abevm.TestEpochApp(registry)}, store))
	var consensusState *consensus.State
	consensusState = utils.OrPanic1(consensus.NewState(&consensus.Config{
		SpecLimiter: func(ctx context.Context, spec types.ConsensusSpec) error {
			return consensusState.Avail().TestWaitForLaneQCs(ctx, spec)
		},
		Key:         keys[0],
		ViewTimeout: consensus.TestViewTimeout,

		PersistentStateDir: utils.None[string](),
	}, dataState))
	evm := abevm.NewProxy(app)
	signer := newTestSigner(app.EvmChainID(), 0)
	return &testEnv{
		executionPaused: utils.NewWatch(new(bool)),
		data:            dataState,
		consensus:       consensusState,
		state:           NewState(cfg, consensusState, evm),
		app:             evm,
		signer:          signer,
		accounts:        app,
		inner: utils.NewMutex(&testEnvInner{
			sequenced: map[common.Address][]*txSpec{},
		}),
	}, registry, keys
}

// waitForMempool returns the next active session mempool.
func (env *testEnv) waitForMempool(ctx context.Context) (*mempool, error) {
	mp, err := env.state.mempool.Wait(ctx, func(mp utils.Option[*mempool]) bool { return mp.IsPresent() })
	if err != nil {
		return nil, err
	}
	return mp.OrPanic("active session"), nil
}

func TestInsertTx_TooLargeTx(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, app.Cfg(), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		// Tx with size exceeding block limit.
		key := utils.OrPanic1(crypto.ToECDSA(utils.GenBytes(rng, 32)))
		signed := utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
			Data: utils.GenBytes(rng, int(types.MaxTxsBytesPerLaneBlock+1)),
		}), ethtypes.LatestSignerForChainID(big.NewInt(1)), key))
		tx := utils.OrPanic1(signed.MarshalBinary())
		// Should be rejected by mempool.
		err := env.state.InsertTx(ctx, env.parseTx(tx))
		if !errors.Is(err, errOversizedData) {
			return fmt.Errorf("unexpected error: got %v, want %v", err, errOversizedData)
		}
		if pendingTxCount(env.state) != 0 {
			return fmt.Errorf("expected no unconfirmed transactions")
		}
		return nil
	}))
}

func TestInsertTx_GasWantedExceeded(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	cfg := app.Cfg()
	env := newTestEnv(t, rng, cfg, app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		// Tx with gas wanted exceeding block limit
		addr, nonce := app.NewAccount(rng)
		tx := env.genTxSpec(rng, addr, nonce)
		tx.GasWanted = env.epochParams().MaxGasWanted() + 1
		// Should be rejected by mempool.
		err := env.state.InsertTx(ctx, env.parseTx(tx.encode()))
		if !errors.Is(err, errGasLimit) {
			return fmt.Errorf("unexpected error: got %v, want %v", err, errGasLimit)
		}
		if pendingTxCount(env.state) != 0 {
			return fmt.Errorf("expected no unconfirmed transactions")
		}
		return nil
	}))
}

func TestInsertTx_GasEstimatedExceeded(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	cfg := app.Cfg()
	paramsBuilder := types.DefaultEpochParams().ToBuilder()
	paramsBuilder.RoadInterval = time.Hour
	paramsBuilder.ViewTimeout = 2 * time.Hour
	paramsBuilder.MaxGas = 10000
	paramsBuilder.MaxGasWanted = paramsBuilder.MaxGas * 2
	params := utils.OrPanic1(paramsBuilder.Build())
	env := newTestEnvWithParams(t, rng, cfg, app, params)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		// Tx with gas wanted exceeding block limit
		addr, nonce := app.NewAccount(rng)
		tx := env.genTxSpec(rng, addr, nonce)
		tx.GasEstimated = params.MaxGas() + 1
		tx.GasWanted = tx.GasEstimated
		// Should be rejected by mempool.
		err := env.state.InsertTx(ctx, env.parseTx(tx.encode()))
		if !errors.Is(err, errGasLimit) {
			return fmt.Errorf("unexpected error: got %v, want %v", err, errGasLimit)
		}
		if pendingTxCount(env.state) != 0 {
			return fmt.Errorf("expected no unconfirmed transactions")
		}
		return nil
	}))
}

func TestInsertTx_AppRejectsTx(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, app.Cfg(), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		// The Ethereum envelope is valid, but the test app rejects its payload.
		key := utils.OrPanic1(crypto.ToECDSA(utils.GenBytes(rng, 32)))
		signed := utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{Data: utils.GenBytes(rng, 1)}), ethtypes.LatestSignerForChainID(big.NewInt(1)), key))
		tx := utils.OrPanic1(signed.MarshalBinary())
		_, err := decodeTxSpec(tx)
		if err == nil {
			return fmt.Errorf("expected an error")
		}
		// Should be rejected by app.
		err = env.state.InsertTx(ctx, env.parseTx(tx))
		if !errors.Is(err, abevm.ErrTxRejected) {
			return fmt.Errorf("unexpected successful CheckTx response")
		}
		if app.checked.Load() != 1 {
			return fmt.Errorf("expected application rejection")
		}
		if pendingTxCount(env.state) != 0 {
			return fmt.Errorf("expected no unconfirmed transactions")
		}
		return nil
	}))
}

func TestInsertTx_ConcurrentSequentialNonces(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, app.Cfg(), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		const (
			accountCount = 5
			txCount      = 20
		)
		type account struct {
			addr  common.Address
			start uint64
			rng   utils.Rng
		}
		accounts := make([]account, accountCount)
		for i := range accounts {
			accounts[i] = account{rng: rng.Split()}
			accounts[i].addr, accounts[i].start = app.NewAccount(rng)
		}

		if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			for _, account := range accounts {
				s.Spawn(func() error {
					for nonce := account.start; nonce < account.start+txCount; nonce++ {
						if err := env.state.InsertTx(ctx, env.genTx(account.rng, account.addr, nonce)); err != nil {
							return fmt.Errorf("InsertTx(): %w", err)
						}
					}
					return nil
				})
			}
			return nil
		}); err != nil {
			return err
		}

		for _, account := range accounts {
			if err := utils.TestDiff(account.start+txCount, env.state.EvmNextPendingNonce(account.addr)); err != nil {
				return err
			}
		}
		return nil
	}))
}

func TestInsertTx_BadNonceRejected(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, app.Cfg(), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)

		for _, tc := range []struct {
			nonce uint64
			err   error
		}{{nonce - 1, errNonceTooLow}, {nonce + 1, errNonceTooHigh}} {
			err := env.state.InsertTx(ctx, env.genTx(rng, addr, tc.nonce))
			if !errors.Is(err, tc.err) {
				return fmt.Errorf("unexpected error: got %v, want %v", err, tc.err)
			}
		}
		err := env.state.InsertTx(ctx, env.genTx(rng, addr, nonce))
		if err != nil {
			return err
		}

		for _, tc := range []struct {
			nonce uint64
			err   error
		}{{nonce, errReplaceUnderpriced}, {nonce + 2, errNonceTooHigh}} {
			err := env.state.InsertTx(ctx, env.genTx(rng, addr, tc.nonce))
			if !errors.Is(err, tc.err) {
				return fmt.Errorf("unexpected error: got %v, want %v", err, tc.err)
			}
		}
		return nil
	}))
}

func TestInsertTx_ResubmissionAlreadyKnown(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, app.Cfg(), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)
		tx := env.genTx(rng, addr, nonce)
		if err := env.state.InsertTx(ctx, tx); err != nil {
			return err
		}
		if err := env.state.InsertTx(ctx, tx); !errors.Is(err, errAlreadyKnown) {
			return fmt.Errorf("InsertTx() of the same transaction: got %v, want %v", err, errAlreadyKnown)
		}
		// A different transaction at the same nonce needs a higher tip.
		if err := env.state.InsertTx(ctx, env.genTx(rng, addr, nonce)); !errors.Is(err, errReplaceUnderpriced) {
			return fmt.Errorf("unexpected error: got %v, want %v", err, errReplaceUnderpriced)
		}
		return nil
	}))
}

// sealPendingBlock seals the pending block and waits until it is published.
func (env *testEnv) sealPendingBlock(ctx context.Context, mp *mempool) error {
	var lane types.LaneID
	var n types.LaneHeight
	for m, ctrl := range mp.inner.Lock() {
		lane, n = m.lane, m.next
		m.SealBlock()
		ctrl.Updated()
	}
	_, err := env.consensus.Avail().Block(ctx, lane, n)
	return err
}

func TestInsertTx_RestartedRangeSurvivesOlderPrune(t *testing.T) {
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, app.Cfg(), app)
	env.pauseExecution()
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}
		addr, nonce := app.NewAccount(rng)
		var first types.LaneHeight
		for m := range mp.inner.Lock() {
			first = m.first
		}
		for _, n := range []uint64{nonce, nonce + 1} {
			if err := env.state.InsertTx(ctx, env.genTx(rng, addr, n)); err != nil {
				return err
			}
			if err := env.sealPendingBlock(ctx, mp); err != nil {
				return err
			}
		}
		// Simulate pruning a transaction that did not advance the committed nonce.
		env.state.pruneMempool(mp, first+1)
		var last abevm.EvmTxRaw
		for _, n := range []uint64{nonce, nonce + 1} {
			spec := env.genTxSpec(rng, addr, n)
			spec.GasPrice = 1
			last = env.parseTx(spec.encode())
			if err := env.state.InsertTx(ctx, last); err != nil {
				return err
			}
			if err := env.sealPendingBlock(ctx, mp); err != nil {
				return err
			}
		}
		env.state.pruneMempool(mp, first+2)
		if got := env.state.EvmNextPendingNonce(addr); got != nonce+2 {
			return fmt.Errorf("pruning older range changed pending nonce: got %v, want %v", got, nonce+2)
		}
		if err := env.state.InsertTx(ctx, last); !errors.Is(err, errAlreadyKnown) {
			return fmt.Errorf("pruning older range removed pending transaction: got %v, want %v", err, errAlreadyKnown)
		}
		env.state.pruneMempool(mp, first+4)
		for m := range mp.inner.Lock() {
			if len(m.pendingRanges) != 0 || len(m.pendingTxs) != 0 {
				return fmt.Errorf("pruning latest range left pending entries")
			}
		}
		return nil
	}))
}

func TestInsertTx_StaleSuffixAfterNonceGap(t *testing.T) {
	for _, sameTx := range []bool{true, false} {
		t.Run(fmt.Sprintf("same_tx=%t", sameTx), func(t *testing.T) {
			rng := utils.TestRng()
			app := newTestApp()
			env := newTestEnv(t, rng, app.Cfg(), app)
			env.pauseExecution()
			require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
				s.SpawnBg(func() error { return env.Run(ctx) })
				mp, err := env.waitForMempool(ctx)
				if err != nil {
					return err
				}
				addr, nonce := app.NewAccount(rng)
				var first types.LaneHeight
				for m := range mp.inner.Lock() {
					first = m.first
				}
				suffix := env.genTxSpec(rng, addr, nonce+1)
				suffix.GasPrice = 100
				for _, tx := range []abevm.EvmTxRaw{env.genTx(rng, addr, nonce), env.parseTx(suffix.encode())} {
					if err := env.state.InsertTx(ctx, tx); err != nil {
						return err
					}
					if err := env.sealPendingBlock(ctx, mp); err != nil {
						return err
					}
				}
				// Simulate pruning the failed prefix while its suffix remains tracked.
				env.state.pruneMempool(mp, first+1)
				if !sameTx {
					suffix.GasPrice = 0
				}
				tx := env.parseTx(suffix.encode())
				if err := env.state.InsertTx(ctx, tx); !errors.Is(err, errNonceTooHigh) {
					return fmt.Errorf("resubmission before gap repair: got %v, want %v", err, errNonceTooHigh)
				}
				if err := env.state.InsertTx(ctx, env.genTx(rng, addr, nonce)); err != nil {
					return fmt.Errorf("gap repair: %w", err)
				}
				if err := env.state.InsertTx(ctx, tx); err != nil {
					return fmt.Errorf("resubmission after gap repair: %w", err)
				}
				if err := env.state.InsertTx(ctx, tx); !errors.Is(err, errAlreadyKnown) {
					return fmt.Errorf("resubmission in current range: got %v, want %v", err, errAlreadyKnown)
				}
				return nil
			}))
		})
	}
}

func TestGethIsUnderpriced(t *testing.T) {
	maxTip := new(uint256.Int).SetAllOne()
	additionOverflowTip := new(uint256.Int).Div(maxTip, uint256.NewInt(10))
	additionOverflowTip.AddUint64(additionOverflowTip, 1)
	for _, tc := range []struct {
		old, new *uint256.Int
		want     bool
	}{
		{uint256.NewInt(0), uint256.NewInt(0), true},
		{uint256.NewInt(0), uint256.NewInt(1), false},
		{uint256.NewInt(9), uint256.NewInt(9), true},
		{uint256.NewInt(9), uint256.NewInt(10), false},
		{uint256.NewInt(19), uint256.NewInt(20), false},
		{uint256.NewInt(100), uint256.NewInt(109), true},
		{uint256.NewInt(100), uint256.NewInt(110), false},
		{uint256.NewInt(121), uint256.NewInt(132), true},
		{uint256.NewInt(121), uint256.NewInt(133), false},
		{uint256.NewInt(1), maxTip, false},              // Multiplication overflow.
		{uint256.NewInt(1), additionOverflowTip, false}, // Addition overflow.
		{new(uint256.Int).SubUint64(maxTip, 1), maxTip, true},
		{maxTip, uint256.NewInt(0), true},
		{maxTip, maxTip, true},
	} {
		require.Equal(t, tc.want, gethIsUnderpriced(tc.old, tc.new))
	}
}

func TestInsertTx_HigherTipReplacement(t *testing.T) {
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, app.Cfg(), app)
	env.pauseExecution()
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}
		type attempt struct {
			price   uint64
			wantErr error // nil means the transaction should be accepted.
		}
		for _, attempts := range [][]attempt{
			{
				{0, nil},
				{0, errReplaceUnderpriced},
				{1, nil},
				{2, nil},
				{9, nil},
				{9, errReplaceUnderpriced},
				{10, nil},
				{100, nil},
			},
			{
				{19, nil},
				{19, errReplaceUnderpriced},
				{20, nil}, // Geth rounds 19 * 110 / 100 down to 20.
			},
			{
				{100, nil},
				{109, errReplaceUnderpriced},
				{110, nil}, // Exactly 10% is sufficient.
				{120, errReplaceUnderpriced},
				{121, nil}, // The threshold follows the latest accepted replacement.
				{132, errReplaceUnderpriced},
				{133, nil}, // Geth rounds 121 * 110 / 100 down to 133.
				{134, errReplaceUnderpriced},
				{148, nil},
			},
		} {
			addr, nonce := app.NewAccount(rng)
			var first types.LaneHeight
			for m := range mp.inner.Lock() {
				first = m.first
			}
			var want [][]byte
			var latest abevm.EvmTxRaw
			for _, tc := range attempts {
				spec := env.genTxSpec(rng, addr, nonce)
				spec.GasPrice = tc.price
				tx := env.parseTx(spec.encode())
				err := env.state.InsertTx(ctx, tx)
				if !errors.Is(err, tc.wantErr) {
					return fmt.Errorf("replacement tip %d: got %v, want %v", tc.price, err, tc.wantErr)
				}
				if err != nil {
					continue
				}
				latest = tx
				want = append(want, tx.Raw())
			}
			if got := env.state.EvmNextPendingNonce(addr); got != nonce+1 {
				return fmt.Errorf("replacement advanced pending nonce: got %v, want %v", got, nonce+1)
			}
			if err := env.state.InsertTx(ctx, latest); !errors.Is(err, errAlreadyKnown) {
				return fmt.Errorf("replacement resubmission: got %v, want %v", err, errAlreadyKnown)
			}
			for m := range mp.inner.Lock() {
				if err := utils.TestDiff(want, m.nextBlock.txs); err != nil {
					return err
				}
			}
			if err := env.sealPendingBlock(ctx, mp); err != nil {
				return err
			}
			env.state.pruneMempool(mp, first+1)
			for m := range mp.inner.Lock() {
				if len(m.pendingRanges) != 0 || len(m.pendingTxs) != 0 {
					return fmt.Errorf("pruning original occurrence left replacement tracking")
				}
			}
		}
		// Check large tips, including a threshold above the largest possible tip.
		addr, nonce := app.NewAccount(rng)
		maxPrice := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
		for _, tc := range []struct {
			price   *big.Int
			wantErr error // nil means the transaction should be accepted.
		}{
			{new(big.Int).Lsh(big.NewInt(1), 252), nil},
			{new(big.Int).Lsh(big.NewInt(9), 252), nil},
			{new(big.Int).Lsh(big.NewInt(15), 252), nil},
			{maxPrice, errReplaceUnderpriced},
		} {
			spec := env.genTxSpec(rng, addr, nonce)
			// A gas limit of 1 keeps the cost of a price up to max uint256 within 256 bits.
			spec.GasWanted, spec.GasEstimated = 1, 1
			raw, err := spec.transactionWithGasPrice(tc.price).MarshalBinary()
			if err != nil {
				return err
			}
			if err := env.state.InsertTx(ctx, env.parseTx(raw)); !errors.Is(err, tc.wantErr) {
				return fmt.Errorf("replacement tip %s: got %v, want %v", tc.price, err, tc.wantErr)
			}
		}
		return nil
	}))
}

func TestInsertTx_DynamicFeeReplacement(t *testing.T) {
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, app.Cfg(), app)
	env.pauseExecution()
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}
		type attempt struct {
			tip, fee uint64
			wantErr  error
		}
		for _, attempts := range [][]attempt{
			{
				{100, 200, nil},
				{110, 199, errReplaceUnderpriced},
				{110, 200, errReplaceUnderpriced},
				{110, 219, errReplaceUnderpriced},
				{99, 220, errReplaceUnderpriced},
				{100, 220, errReplaceUnderpriced},
				{109, 220, errReplaceUnderpriced},
				{110, 220, nil},
				{120, 242, errReplaceUnderpriced},
				{121, 241, errReplaceUnderpriced},
				{121, 242, nil}, // Both thresholds follow the latest accepted replacement.
				{133, 266, nil}, // Both thresholds round down.
			},
			{
				{1, 9, nil},
				{2, 9, errReplaceUnderpriced},
				{1, 10, errReplaceUnderpriced},
				{2, 10, nil},
			},
			{
				{0, 0, nil},
				{0, 0, errReplaceUnderpriced},
				{0, 1, errReplaceUnderpriced},
				{1, 1, nil},
			},
		} {
			addr, nonce := app.NewAccount(rng)
			var latest abevm.EvmTxRaw
			for _, tc := range attempts {
				spec := env.genTxSpec(rng, addr, nonce)
				raw, err := spec.transactionWithFeeCaps(tc.tip, tc.fee).MarshalBinary()
				if err != nil {
					return err
				}
				tx := env.parseTx(raw)
				if err := env.state.InsertTx(ctx, tx); !errors.Is(err, tc.wantErr) {
					return fmt.Errorf("replacement tip %d, fee %d: got %v, want %v", tc.tip, tc.fee, err, tc.wantErr)
				}
				if tc.wantErr == nil {
					latest = tx
				}
			}
			if err := env.state.InsertTx(ctx, latest); !errors.Is(err, errAlreadyKnown) {
				return fmt.Errorf("replacement resubmission: got %v, want %v", err, errAlreadyKnown)
			}
			if got := env.state.EvmNextPendingNonce(addr); got != nonce+1 {
				return fmt.Errorf("replacement advanced pending nonce: got %v, want %v", got, nonce+1)
			}
		}
		return nil
	}))
}

func TestInsertTx_ReplacementsRespectBlockTxLimit(t *testing.T) {
	rng := utils.TestRng()
	app := newTestApp()
	paramsBuilder := types.DefaultEpochParams().ToBuilder()
	paramsBuilder.RoadInterval = time.Hour
	paramsBuilder.ViewTimeout = 2 * time.Hour
	paramsBuilder.MaxTxs = 1
	env := newTestEnvWithParams(t, rng, app.Cfg(), app, utils.OrPanic1(paramsBuilder.Build()))
	env.pauseExecution()
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}
		addr, nonce := app.NewAccount(rng)
		var want [][]byte
		for _, price := range []uint64{1, 2, 3, 4} {
			spec := env.genTxSpec(rng, addr, nonce)
			spec.GasWanted, spec.GasEstimated = minTxGas, minTxGas
			spec.GasPrice = price
			tx := env.parseTx(spec.encode())
			if err := env.state.InsertTx(ctx, tx); err != nil {
				return err
			}
			want = append(want, tx.Raw())
		}
		for m := range mp.inner.Lock() {
			var got [][]byte
			for n := m.first; n < m.next; n++ {
				b := m.blocks[n]
				if b.txCount() != 1 {
					return fmt.Errorf("sealed block holds %d transactions, want 1", b.txCount())
				}
				got = append(got, b.txs...)
			}
			if m.nextBlock.txCount() != 1 {
				return fmt.Errorf("pending block holds %d transactions, want 1", m.nextBlock.txCount())
			}
			got = append(got, m.nextBlock.txs...)
			if err := utils.TestDiff(want, got); err != nil {
				return err
			}
			if !m.CanSealBlock() {
				return fmt.Errorf("replacement-only block cannot be sealed")
			}
		}
		return nil
	}))
}

// waitUntilPruned waits until the transaction nonce leaves its pending range.
func waitUntilPruned(ctx context.Context, mp *mempool, tx abevm.EvmTx) error {
	for inner, ctrl := range mp.inner.Lock() {
		return ctrl.WaitUntil(ctx, func() bool {
			r, ok := inner.pendingRanges[tx.Sender()]
			return !ok || tx.Nonce() < r.first || tx.Nonce() >= r.next
		})
	}
	panic("unreachable")
}

// executingParams returns epoch params that seal every transaction into its own lane block right away,
// so it executes and is pruned without further inserts.
func executingParams() *types.EpochParams {
	paramsBuilder := types.DefaultEpochParams().ToBuilder()
	paramsBuilder.MaxTxs = 1
	return utils.OrPanic1(paramsBuilder.Build())
}

func TestInsertTx_ResendAfterPruneBadNonce(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnvWithParams(t, rng, app.Cfg(), app, executingParams())
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)
		tx := env.genTx(rng, addr, nonce)
		if err := env.state.InsertTx(ctx, tx); err != nil {
			return err
		}
		if err := waitUntilPruned(ctx, mp, tx.EvmTx()); err != nil {
			return err
		}
		// Once executed and pruned, the transaction's nonce is spent.
		if err := env.state.InsertTx(ctx, tx); !errors.Is(err, errNonceTooLow) {
			return fmt.Errorf("InsertTx() after pruning: got %v, want %v", err, errNonceTooLow)
		}
		return nil
	}))
}

func TestInsertTx_ResendAfterNonceGapAccepted(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnvWithParams(t, rng, app.Cfg(), app, executingParams())
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)
		failing := env.genTxSpec(rng, addr, nonce)
		failing.ShouldFail = true
		next := env.genTxSpec(rng, addr, nonce+1)
		// Hold execution so both transactions are admitted before the failing one executes.
		env.pauseExecution()
		for _, tx := range []*txSpec{failing, next} {
			if err := env.state.InsertTx(ctx, env.parseTx(tx.encode())); err != nil {
				return err
			}
		}
		env.resumeExecution()
		if err := waitUntilPruned(ctx, mp, env.parseTx(failing.encode()).EvmTx()); err != nil {
			return err
		}
		// Wait for the suffix to leave pending tracking before resubmitting it.
		if err := waitUntilPruned(ctx, mp, env.parseTx(next.encode()).EvmTx()); err != nil {
			return err
		}
		// The failed transaction left a nonce gap, which resets the expected nonce.
		if got, want := env.state.EvmNextPendingNonce(addr), nonce; got != want {
			return fmt.Errorf("EvmNextPendingNonce() = %v, want %v", got, want)
		}
		// Until the gap is filled, the transaction after it is a bad nonce, not already known.
		if err := env.state.InsertTx(ctx, env.parseTx(next.encode())); !errors.Is(err, errNonceTooHigh) {
			return fmt.Errorf("InsertTx() before filling the gap: got %v, want %v", err, errNonceTooHigh)
		}
		if err := env.state.InsertTx(ctx, env.genTx(rng, addr, nonce)); err != nil {
			return fmt.Errorf("InsertTx() filling the gap: %w", err)
		}
		if err := env.state.InsertTx(ctx, env.parseTx(next.encode())); err != nil {
			return fmt.Errorf("InsertTx() after filling the gap: %w", err)
		}
		return nil
	}))
}

type blockStats struct {
	count        uint64
	sizeBytes    uint64
	gasWanted    uint64
	gasEstimated uint64
}

// Push increments the block stats.
// Returns true iff the block stats are within block limits.
func (s *blockStats) Push(tx *txSpec, params *types.EpochParams) bool {
	s.count += 1
	s.sizeBytes += uint64(len(tx.encode()))
	s.gasWanted += tx.GasWanted
	return s.count <= params.MaxTxs() &&
		s.sizeBytes <= types.MaxTxsBytesPerLaneBlock &&
		s.gasWanted <= params.MaxGasWanted() &&
		s.gasEstimated <= params.MaxGas()
}

func TestMempool_HappyPath(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	cfg := app.Cfg()
	paramsBuilder := types.DefaultEpochParams().ToBuilder()
	paramsBuilder.RoadInterval = time.Hour
	paramsBuilder.ViewTimeout = 2 * time.Hour
	paramsBuilder.MaxGas = 100
	paramsBuilder.MaxGasWanted = 100
	paramsBuilder.MaxTxs = 20
	params := utils.OrPanic1(paramsBuilder.Build())
	env := newTestEnvWithParams(t, rng, cfg, app, params)
	want := utils.NewMutex(map[common.Address][]*txSpec{})
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("env", func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}
		for range 10 {
			taskRng := rng.Split()
			// Independent tasks submitting txs for some account.
			s.Spawn(func() error {
				// Initialize nonce for random address.
				addr, nonce := app.NewAccount(taskRng)
				for round := range 5 {
					// Submit a sequence of txs with 1 which will fail to increment nonce.
					failAt := nonce + uint64(taskRng.Intn(20))
					for ; ; nonce += 1 {
						// Generate tx.
						tx := env.genTxSpec(taskRng, addr, nonce)
						tx.ShouldFail = nonce == failAt
						tx.GasPrice = uint64(round + 1) // Recovery attempts must outbid pending transactions from earlier rounds.

						if nonce <= failAt {
							// Check that nonce is as expected.
							if got, want := env.state.EvmNextPendingNonce(tx.Address), nonce; got != want {
								return fmt.Errorf("EvmNextPendingNonce() = %v, want %v", got, want)
							}
							// Insert tx.
							err := env.state.InsertTx(ctx, env.parseTx(tx.encode()))
							if err != nil {
								return fmt.Errorf("env.state.InsertTx(): %w", err)
							}
						} else {
							// As soon as execution reaches failAt tx (which may be multiple blocks after sequencing it)
							// the mempool will reset the expected nonce back to the current app state (i.e. to failAt).
							err := env.state.InsertTx(ctx, env.parseTx(tx.encode()))
							if errors.Is(err, errNonceTooHigh) {
								// Check that nonce was reverted to the last executed tx.
								nonce = failAt
								if got, want := env.state.EvmNextPendingNonce(tx.Address), nonce; got != want {
									return fmt.Errorf("EvmNextPendingNonce() = %v, want %v", got, want)
								}
								break
							}
							if err != nil {
								return fmt.Errorf("env.state.InsertTx(): %w", err)
							}
						}
						// At this point the tx is expected to be sequenced, no matter if it is executed or not.
						for want := range want.Lock() {
							want[addr] = append(want[addr], tx)
						}
					}
				}
				return nil
			})
		}
		return nil
	}))
	// Check that all the expected txs are sequenced:
	// txs after the last failed tx of each account are not guaranteed to be sequenced yet,
	// because we terminate the processing task as soon as insertion tasks stop.
	for want := range want.Lock() {
		for inner := range env.inner.Lock() {
			for addr, got := range inner.sequenced {
				require.Equal(t, want[addr][:len(got)], got)
			}
		}
	}
}

func TestProducer_LeaveCancelsAndRejoinStartsNewLane(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	cfg := app.Cfg()
	env, registry, keys := newTestEnvN(t, rng, 2, cfg, app, types.DefaultEpochParams())
	a, b := keys[0], keys[1]
	availState := env.consensus.Avail()

	lane0 := types.LaneID{Validator: a.Public(), Joined: 0}
	require.Equal(t, lane0, availState.LocalLane().OrPanic("genesis"))

	if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("avail", func() error {
			return utils.IgnoreCancel(availState.Run(ctx))
		})
		s.SpawnBgNamed("producer", func() error {
			return utils.IgnoreCancel(env.state.Run(ctx))
		})

		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}
		addr, nonce := app.NewAccount(rng)
		if err := env.state.InsertTx(ctx, env.genTx(rng, addr, nonce)); err != nil {
			return err
		}
		if _, err := availState.Block(ctx, lane0, 0); err != nil {
			return err
		}

		stuck := env.genTx(rng, addr, nonce+1)
		if err := env.state.InsertTx(ctx, stuck); err != nil {
			return err
		}

		if err := registry.PushEpoch(0, map[types.PublicKey]uint64{b.Public(): 1}); err != nil {
			return err
		}
		epLeave := registry.MustEpoch(2)
		if err := avail.TestAdvanceToEpoch(ctx, availState, keys, registry, epLeave.EpochIndex()); err != nil {
			return err
		}
		if err := availState.WaitUntilClosed(ctx, lane0); err != nil {
			return err
		}
		for {
			if !env.state.mempool.Load().IsPresent() {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Millisecond):
			}
		}

		if err := env.state.InsertTx(ctx, env.genTx(rng, addr, app.EvmNonce(addr))); !errors.Is(err, ErrNotProducing) {
			return fmt.Errorf("InsertTx after leave: got %v, want ErrNotProducing", err)
		}

		if err := registry.PushEpoch(1, map[types.PublicKey]uint64{a.Public(): 1, b.Public(): 1}); err != nil {
			return err
		}
		epJoin := registry.MustEpoch(3)
		if err := avail.TestAdvanceToEpoch(ctx, availState, keys, registry, epJoin.EpochIndex()); err != nil {
			return err
		}
		got, err := availState.WaitForNextLane(ctx, a.Public(), utils.Some(lane0))
		if err != nil {
			return err
		}
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}
		if err := env.state.InsertTx(ctx, env.genTx(rng, addr, app.EvmNonce(addr))); err != nil {
			return err
		}
		_, err = availState.Block(ctx, got, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Inserts without an active produce session return ErrNotProducing.
func TestInsertTx_WithoutSession(t *testing.T) {
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, app.Cfg(), app)
	tx := env.fullTx(rng, app).encode()
	err := env.state.InsertTx(t.Context(), env.parseTx(tx))
	require.ErrorIs(t, err, ErrNotProducing)
}

// fullTx returns a tx that alone fills a block, so every admitted one seals the previous block.
func (env *testEnv) fullTx(rng utils.Rng, app *testApp) *txSpec {
	addr, nonce := app.NewAccount(rng)
	tx := env.genTxSpec(rng, addr, nonce)
	tx.GasWanted = env.epochParams().MaxGasWanted()
	tx.GasEstimated = tx.GasWanted
	return tx
}

// fillMempool pauses execution, fills the active session, and returns its first transaction.
func (env *testEnv) fillMempool(ctx context.Context, rng utils.Rng, app *testApp) (abevm.EvmTxRaw, error) {
	env.pauseExecution()
	var first abevm.EvmTxRaw
	for i := range types.DefaultEpochParams().LaneBufferCap() + 1 {
		tx := env.parseTx(env.fullTx(rng, app).encode())
		if i == 0 {
			first = tx
		}
		if err := env.state.InsertTx(ctx, tx); err != nil {
			return abevm.EvmTxRaw{}, err
		}
	}
	return first, nil
}

// pauseExecution holds finalized blocks until execution is resumed.
func (env *testEnv) pauseExecution() {
	for paused, ctrl := range env.executionPaused.Lock() {
		*paused = true
		ctrl.Updated()
	}
}

// resumeExecution allows finalized blocks to execute.
func (env *testEnv) resumeExecution() {
	for paused, ctrl := range env.executionPaused.Lock() {
		*paused = false
		ctrl.Updated()
	}
}

func TestInsertTx_ReplacementPrunedWhileWaitingForCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		app := newTestApp()
		env := newTestEnv(t, rng, app.Cfg(), app)
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return env.Run(ctx) })
			if _, err := env.waitForMempool(ctx); err != nil {
				return err
			}
			original, err := env.fillMempool(ctx, rng, app)
			if err != nil {
				return err
			}
			spec := env.genTxSpec(rng, original.Sender(), original.Nonce())
			spec.GasPrice = 1
			replacement := env.parseTx(spec.encode())
			checked := app.checked.Load()
			var replacementErr error
			done := false
			task := s.Spawn1(func() (struct{}, error) {
				replacementErr = env.state.InsertTx(ctx, replacement)
				done = true
				return struct{}{}, nil
			})
			synctest.Wait()
			if done || app.checked.Load() != checked+1 {
				return fmt.Errorf("replacement did not reach the capacity wait after CheckTx")
			}
			env.resumeExecution()
			if _, err := task.Join(ctx); err != nil {
				return err
			}
			if !errors.Is(replacementErr, errNonceTooLow) {
				return fmt.Errorf("pruned replacement: got %v, want %v", replacementErr, errNonceTooLow)
			}
			if got := env.state.EvmNextPendingNonce(original.Sender()); got != original.Nonce()+1 {
				return fmt.Errorf("pruned replacement changed pending nonce: got %v, want %v", got, original.Nonce()+1)
			}
			// A subsequent insertion must acquire both the sender and capacity permits.
			return env.state.InsertTx(ctx, env.genTx(rng, original.Sender(), original.Nonce()+1))
		}))
	})
}

// Resuming execution frees capacity for waiting transactions.
func TestInsertTx_AdmissionAfterExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		app := newTestApp()
		env := newTestEnv(t, rng, app.Cfg(), app)
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return env.Run(ctx) })
			if _, err := env.waitForMempool(ctx); err != nil {
				return err
			}

			_, err := env.fillMempool(ctx, rng, app)
			if err != nil {
				return err
			}
			const n = 5
			if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				admitted := make(chan *txSpec, n)
				for range n {
					tx := env.fullTx(rng, app)
					s.Spawn(func() error {
						if err := env.state.InsertTx(ctx, env.parseTx(tx.encode())); err != nil {
							return err
						}
						return utils.Send(ctx, admitted, tx)
					})
				}
				synctest.Wait()
				if len(admitted) != 0 {
					return fmt.Errorf("transaction admitted while mempool was full")
				}
				env.resumeExecution()
				for range n {
					tx, err := utils.Recv(ctx, admitted)
					if err != nil {
						return err
					}
					if got, want := env.state.EvmNextPendingNonce(tx.Address), tx.Nonce+1; got != want {
						return fmt.Errorf("admitted transaction nonce: got %v, want %v", got, want)
					}
				}
				return nil
			}); err != nil {
				return err
			}
			return nil
		}))
	})
}

func (a *testApp) Info() *abevm.ResponseInfo {
	for inner := range a.inner.Lock() {
		return &abevm.ResponseInfo{LastBlockAppHash: slices.Clone(inner.appHash)}
	}
	panic("unreachable")
}

func newTestSigner(chainID uint64, workers int) *abevm.Signer {
	return abevm.NewSigner(ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(chainID)), 1024, workers)
}

func pendingTxCount(s *State) uint64 {
	mp, ok := s.mempool.Load().Get()
	if !ok {
		return 0
	}
	for m := range mp.inner.Lock() {
		if m.closed {
			return 0
		}
		return m.nextBlock.txCount()
	}
	panic("unreachable")
}

func (env *testEnv) parseTx(raw []byte) abevm.EvmTxRaw {
	return utils.OrPanic1(env.signer.ParseTx(raw))
}

func TestPruneMempoolBeyondHead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		app := newTestApp()
		env := newTestEnv(t, rng, app.Cfg(), app)
		av := env.consensus.Avail()
		mp := newMempool(av.ConsensusSpec().Load().Epoch, av.LocalLane().OrPanic("lane"), 10)
		for m := range mp.inner.Lock() {
			m.SealBlock()
			m.SealBlock()
		}

		// Execution includes heights this mempool never built.
		env.state.pruneMempool(mp, 14)
		_, err := mp.waitForPayload(t.Context(), 12)
		require.Error(t, err)

		// Further pruning must not visit the skipped heights either.
		env.state.pruneMempool(mp, 15)
		_, err = mp.waitForPayload(t.Context(), 14)
		require.Error(t, err)
		for m := range mp.inner.Lock() {
			m.SealBlock()
		}
		_, err = mp.waitForPayload(t.Context(), 15)
		require.NoError(t, err)
	})
}

func TestProducerUsesEpochInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		app := newTestApp()
		params := utils.OrPanic1(types.EpochParamsBuilder{
			EpochLength:   108_000,
			ViewTimeout:   1500 * time.Millisecond,
			RoadInterval:  10 * time.Millisecond,
			LaneRangeCap:  2,
			LaneBufferCap: 8,
			MaxGas:        100_000_000,
			MaxGasWanted:  50_000_000,
			MaxTxs:        types.MaxTxsPerLaneBlock,
		}.Build())
		env := newTestEnvWithParams(t, rng, app.Cfg(), app, params)
		av := env.consensus.Avail()
		lane := av.LocalLane().OrPanic("lane")
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
			sc.SpawnBg(func() error { return utils.IgnoreCancel(env.state.Run(ctx)) })
			if _, err := env.waitForMempool(ctx); err != nil {
				return err
			}
			addr, nonce := app.NewAccount(rng)
			if err := env.state.InsertTx(ctx, env.genTx(rng, addr, nonce)); err != nil {
				return err
			}
			synctest.Wait()
			start := time.Now()
			if _, err := av.Block(ctx, lane, 0); err != nil {
				return err
			}
			if elapsed := time.Since(start); elapsed != params.RoadInterval() {
				return fmt.Errorf("production took %v, want %v", elapsed, params.RoadInterval())
			}
			return nil
		}))
	})
}

func TestInsertTx_EpochShrinkGasLimit(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	largeParams := utils.OrPanic1(types.EpochParamsBuilder{
		EpochLength:   108_000,
		ViewTimeout:   2 * time.Hour,
		RoadInterval:  time.Hour,
		LaneRangeCap:  2,
		LaneBufferCap: 8,
		MaxGas:        100_000,
		MaxGasWanted:  100_000,
		MaxTxs:        10,
	}.Build())
	env := newTestEnvWithParams(t, rng, app.Cfg(), app, largeParams)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}
		// Admit a 50k-gas tx into nextBlock under the 100k cap.
		addr1, nonce1 := app.NewAccount(rng)
		tx1 := env.genTxSpec(rng, addr1, nonce1)
		tx1.GasWanted = 50_000
		tx1.GasEstimated = 50_000
		if err := env.state.InsertTx(ctx, env.parseTx(tx1.encode())); err != nil {
			return err
		}
		// Shrink the mempool's epoch gas cap to 30k while nextBlock already holds 50k.
		smallBuilder := largeParams.ToBuilder()
		smallBuilder.MaxGas = 30_000
		smallBuilder.MaxGasWanted = 30_000
		smallParams := utils.OrPanic1(smallBuilder.Build())
		for m, ctrl := range mp.inner.Lock() {
			m.epoch = types.NewEpoch(m.epoch.EpochIndex()+1, m.epoch.RoadRange().Next, m.epoch.Committee(), smallParams)
			ctrl.Updated()
		}
		// A 40k-gas tx passes the early check (which still sees 100k) but must be rejected under the lock.
		addr2, nonce2 := app.NewAccount(rng)
		txBig := env.genTxSpec(rng, addr2, nonce2)
		txBig.GasWanted = 40_000
		txBig.GasEstimated = 40_000
		if err := env.state.InsertTx(ctx, env.parseTx(txBig.encode())); !errors.Is(err, errGasLimit) {
			return fmt.Errorf("expected errGasLimit after epoch shrink, got %v", err)
		}
		// A 25k-gas tx must seal the oversized nextBlock without uint64 underflow and land in the new nextBlock.
		addr3, nonce3 := app.NewAccount(rng)
		txSmall := env.genTxSpec(rng, addr3, nonce3)
		txSmall.GasWanted = 25_000
		txSmall.GasEstimated = 25_000
		if err := env.state.InsertTx(ctx, env.parseTx(txSmall.encode())); err != nil {
			return fmt.Errorf("expected 25k tx to seal and succeed, got %v", err)
		}
		for m := range mp.inner.Lock() {
			if m.nextBlock.txCount() != 1 || m.nextBlock.gasWanted != 25_000 {
				return fmt.Errorf("unexpected nextBlock after shrink: count=%d gas=%d", m.nextBlock.txCount(), m.nextBlock.gasWanted)
			}
		}
		return nil
	}))
}

// Each gas limit is shrunk on its own through the registry and ConsensusSpec watcher,
// verifying rejection above the new limit and sealing when nextBlock already exceeds it.
func TestInsertTx_EpochShrinkThroughRegistry(t *testing.T) {
	type gas struct{ wanted, estimated uint64 }
	largeParams := utils.OrPanic1(types.EpochParamsBuilder{
		EpochLength:   108_000,
		ViewTimeout:   2 * time.Hour,
		RoadInterval:  time.Hour,
		LaneRangeCap:  2,
		LaneBufferCap: 8,
		MaxGas:        100_000,
		MaxGasWanted:  100_000,
		MaxTxs:        10,
	}.Build())
	for _, tc := range []struct {
		name     string
		shrink   func(b *types.EpochParamsBuilder)
		first    gas // admitted under largeParams; leaves nextBlock above the shrunk limit
		rejected gas // between the shrunk and initial limits; must fail with errGasLimit
		second   gas // within the shrunk limit; must seal nextBlock
	}{
		{
			name:     "MaxGas only",
			shrink:   func(b *types.EpochParamsBuilder) { b.MaxGas = 30_000 },
			first:    gas{wanted: 60_000, estimated: 40_000},
			rejected: gas{wanted: 50_000, estimated: 40_000},
			second:   gas{wanted: minTxGas, estimated: minTxGas},
		},
		{
			name:     "MaxGasWanted only",
			shrink:   func(b *types.EpochParamsBuilder) { b.MaxGasWanted = 30_000 },
			first:    gas{wanted: 40_000, estimated: 25_000},
			rejected: gas{wanted: 40_000, estimated: 25_000},
			second:   gas{wanted: minTxGas, estimated: minTxGas},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rng := utils.TestRng()
			app := newTestApp()
			smallBuilder := largeParams.ToBuilder()
			tc.shrink(&smallBuilder)
			smallParams := utils.OrPanic1(smallBuilder.Build())
			env, registry, keys := newTestEnvN(t, rng, 1, app.Cfg(), app, largeParams)
			availState := env.consensus.Avail()
			require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				s.SpawnBgNamed("avail", func() error {
					return utils.IgnoreCancel(availState.Run(ctx))
				})
				s.SpawnBgNamed("producer", func() error {
					return utils.IgnoreCancel(env.state.Run(ctx))
				})
				mp, err := env.waitForMempool(ctx)
				if err != nil {
					return err
				}
				addr1, nonce1 := app.NewAccount(rng)
				tx1 := env.genTxSpec(rng, addr1, nonce1)
				tx1.GasWanted = tc.first.wanted
				tx1.GasEstimated = tc.first.estimated
				if err := env.state.InsertTx(ctx, env.parseTx(tx1.encode())); err != nil {
					return err
				}
				if err := registry.PushEpochWithParams(0, map[types.PublicKey]uint64{keys[0].Public(): 1}, smallParams); err != nil {
					return err
				}
				nextEpoch := registry.MustEpoch(2).EpochIndex()
				if err := avail.TestAdvanceToEpoch(ctx, availState, keys, registry, nextEpoch); err != nil {
					return err
				}
				for m, ctrl := range mp.inner.Lock() {
					if err := ctrl.WaitUntil(ctx, func() bool { return m.epoch.EpochIndex() == nextEpoch }); err != nil {
						return fmt.Errorf("mempool never adopted the shrunk epoch: %w", err)
					}
				}
				addrRej, nonceRej := app.NewAccount(rng)
				txRej := env.genTxSpec(rng, addrRej, nonceRej)
				txRej.GasWanted = tc.rejected.wanted
				txRej.GasEstimated = tc.rejected.estimated
				if err := env.state.InsertTx(ctx, env.parseTx(txRej.encode())); !errors.Is(err, errGasLimit) {
					return fmt.Errorf("expected errGasLimit after shrink, got %v", err)
				}
				addr2, nonce2 := app.NewAccount(rng)
				tx2 := env.genTxSpec(rng, addr2, nonce2)
				tx2.GasWanted = tc.second.wanted
				tx2.GasEstimated = tc.second.estimated
				if err := env.state.InsertTx(ctx, env.parseTx(tx2.encode())); err != nil {
					return fmt.Errorf("expected second tx to seal and succeed, got %w", err)
				}
				for m := range mp.inner.Lock() {
					if m.nextBlock.txCount() != 1 || m.nextBlock.gasWanted != tc.second.wanted || m.nextBlock.gasEstimated != tc.second.estimated {
						return fmt.Errorf("unexpected nextBlock: count=%d wanted=%d estimated=%d",
							m.nextBlock.txCount(), m.nextBlock.gasWanted, m.nextBlock.gasEstimated)
					}
				}
				return nil
			}))
		})
	}
}
