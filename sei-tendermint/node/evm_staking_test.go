package node

import (
	"context"
	"crypto/ecdsa"
	"encoding/binary"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethcore "github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// stakingTestEpochLength is the epoch length of the staking test chains: epoch
// e holds roads 3e+1 through 3e+3, and the end of epoch e derives epoch e+2's
// committee.
const stakingTestEpochLength atypes.RoadHeight = 3

// stakingTestUnbondingTime is the unbonding time of the staking test chains,
// one block.
const stakingTestUnbondingTime = time.Second

// stakingTestGasPrice is the gas price of every staking test transaction.
const stakingTestGasPrice = 100_000_000_000

// stakingTestDelegatorFunds is the delegator's balance at genesis.
var stakingTestDelegatorFunds = sei(1_000)

// sei returns n SEI in wei.
func sei(n int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), big.NewInt(1_000_000_000_000_000_000))
}

// seiAmount returns n SEI in wei, as an autobahn config amount.
func seiAmount(n int64) hexutil.U256 {
	return hexutil.U256(*uint256.MustFromBig(sei(n)))
}

// testAccount is an EVM account with a key to sign for it.
type testAccount struct {
	key     *ecdsa.PrivateKey
	address common.Address
}

// newTestAccount returns the account whose key is derived from seed.
func newTestAccount(t *testing.T, seed string) testAccount {
	t.Helper()
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte(seed)))
	require.NoError(t, err)
	return testAccount{key: key, address: crypto.PubkeyToAddress(key.PublicKey)}
}

// stakingTestChain is an EVM-only application started from an autobahn config
// that runs gov and staking, with two validators: A self-delegating 30 SEI and
// B self-delegating 20 SEI.
type stakingTestChain struct {
	t         *testing.T
	app       abevm.Application
	storage   *bootstrap.GigaStorageManager
	ethSigner ethtypes.Signer
	signer    *abevm.Signer
	height    int64
	nonces    map[common.Address]uint64
	a, b      config.AutobahnValidator
	opA, opB  testAccount
	// delegator holds stakingTestDelegatorFunds and no stake at genesis.
	delegator testAccount
}

// newStakingTestChain builds a genesis document with evm_governance and
// evm_staking, whose staking params edits change, starts an application from it
// as a node does, and initializes the chain at height 1.
func newStakingTestChain(t *testing.T, edits ...func(*chainparams.Staking)) *stakingTestChain {
	t.Helper()
	return newStakingTestChainWith(t, func(*types.AutobahnParams) {}, edits...)
}

// newStakingTestChainWith is newStakingTestChain with editGenesis applied to
// the Autobahn genesis parameters before the application starts from it.
func newStakingTestChainWith(t *testing.T, editGenesis func(*types.AutobahnParams), edits ...func(*chainparams.Staking)) *stakingTestChain {
	t.Helper()
	c := &stakingTestChain{
		t:         t,
		nonces:    map[common.Address]uint64{},
		a:         makeValidator([]byte("staking-validator-a"), []byte("staking-node-a"), "localhost:26660"),
		b:         makeValidator([]byte("staking-validator-b"), []byte("staking-node-b"), "localhost:26661"),
		opA:       newTestAccount(t, "staking-operator-a"),
		opB:       newTestAccount(t, "staking-operator-b"),
		delegator: newTestAccount(t, "staking-delegator"),
	}

	fc := defaultFileConfig(t, []config.AutobahnValidator{c.a, c.b})
	params := staking.DefaultParams()
	params.UnbondingTime = uint64(stakingTestUnbondingTime)
	for _, edit := range edits {
		edit(&params)
	}

	// Each operator holds its self-delegation and 1 SEI for gas.
	autobahn := types.AutobahnParams{
		EVMChainID:  utils.Some(jsonutil.Uint64(testEVMChainID)),
		EpochLength: utils.Some(jsonutil.Uint64(stakingTestEpochLength)),
		EVMAlloc: map[common.Address]types.EVMGenesisAccount{
			c.opA.address:       stakingTestAccount(sei(31)),
			c.opB.address:       stakingTestAccount(sei(21)),
			c.delegator.address: stakingTestAccount(stakingTestDelegatorFunds),
		},
		Validators: []types.AutobahnGenesisValidator{
			{
				ValidatorKey: c.a.ValidatorKey,
				EVMVoter:     utils.Some(common.HexToAddress("0xc1")),
				EVMStake:     utils.Some(types.EVMGenesisStake{Operator: c.opA.address, SelfDelegation: seiAmount(30), MinSelfDelegation: seiAmount(1)}),
			},
			{
				ValidatorKey: c.b.ValidatorKey,
				EVMVoter:     utils.Some(common.HexToAddress("0xc2")),
				EVMStake:     utils.Some(types.EVMGenesisStake{Operator: c.opB.address, SelfDelegation: seiAmount(20), MinSelfDelegation: seiAmount(1)}),
			},
		},
		EVMGovernance: utils.Some(types.EVMGovernance{Params: types.NewEVMGovernanceParams(gov.DefaultParams())}),
		EVMStaking:    utils.Some(types.EVMStaking{Params: utils.Some(types.NewEVMStakingParams(params))}),
	}
	editGenesis(&autobahn)
	genDoc := &types.GenesisDoc{InitialHeight: 1, Autobahn: utils.Some(autobahn)}
	app, manager, _, err := makeEVMApplication(storageContext(t), &config.Config{
		AutobahnConfigFile: writeAutobahnConfig(t, fc),
	}, gigaconfig.DefaultConfig, genDoc)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, app.AwaitCommits())
		require.NoError(t, manager.Close())
	})
	require.NoError(t, app.InitChain(abevm.InitConfig{InitialHeight: 1, GasLimit: 30_000_000}))
	c.app, c.storage = app, manager
	c.ethSigner = ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(app.EvmChainID()))
	c.signer = abevm.NewSigner(c.ethSigner, 1024, 0)
	return c
}

// stakingTestAccount returns an evm_alloc account holding balance wei.
func stakingTestAccount(balance *big.Int) types.EVMGenesisAccount {
	return types.EVMGenesisAccount{Balance: utils.Some(hexutil.U256(*uint256.MustFromBig(balance)))}
}

// finalize finalizes the next block, holding txs.
func (c *stakingTestChain) finalize(txs ...[]byte) {
	c.t.Helper()
	c.height++
	raw := make([]abevm.RawTx, len(txs))
	for i, tx := range txs {
		raw[i] = tx
	}
	parsed, err := c.signer.ParseTxs(raw)
	require.NoError(c.t, err)
	//nolint:gosec // G115: test heights are positive.
	hash := common.BytesToHash(crypto.Keccak256(binary.BigEndian.AppendUint64([]byte("block-"), uint64(c.height))))
	// Storage closes only once it holds the app hash of every block it committed.
	require.NoError(c.t, c.storage.AppHashBuilder().ReportBlockHash(c.t.Context(), uint64(c.height), hash)) //nolint:gosec // G115: test heights are positive.
	_, err = c.app.FinalizeBlock(c.t.Context(), abevm.FinalizeBlockReq{
		Txs:    parsed,
		Hash:   hash,
		Height: atypes.RoadHeight(c.height),
		Time:   time.Unix(1_700_000_000+c.height, 0),
	})
	require.NoError(c.t, err)
}

// finalizeThrough finalizes empty blocks up to and including height.
func (c *stakingTestChain) finalizeThrough(height int64) {
	c.t.Helper()
	for c.height < height {
		c.finalize()
	}
}

// createValidatorTx returns from's signed createValidator call for a validator
// with consensus key key, self-delegating self.
func (c *stakingTestChain) createValidatorTx(from testAccount, key [32]byte, self *big.Int) []byte {
	c.t.Helper()
	percent := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(10_000_000_000_000_000)) }
	return c.stakingTx(from, self, staking.CreateValidatorMethod, key, staking.Description{Moniker: "created"}, percent(10), percent(20), percent(1), sei(1))
}

// stakingTx returns from's signed call of staking's method, sending value.
func (c *stakingTestChain) stakingTx(from testAccount, value *big.Int, method string, args ...any) []byte {
	c.t.Helper()
	raw := signedStakingTx(c.t, c.ethSigner, from, c.nonces[from.address], value, method, args...)
	c.nonces[from.address]++
	return raw
}

// transferTx returns from's signed transfer of value wei to to.
func (c *stakingTestChain) transferTx(from testAccount, to common.Address, value *big.Int) []byte {
	c.t.Helper()
	tx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    c.nonces[from.address],
		GasPrice: big.NewInt(stakingTestGasPrice),
		Gas:      21_000,
		To:       &to,
		Value:    value,
	}), c.ethSigner, from.key)
	require.NoError(c.t, err)
	c.nonces[from.address]++
	raw, err := tx.MarshalBinary()
	require.NoError(c.t, err)
	return raw
}

// signedStakingTx returns from's call of staking's method at nonce, sending
// value, signed with signer.
func signedStakingTx(t *testing.T, signer ethtypes.Signer, from testAccount, nonce uint64, value *big.Int, method string, args ...any) []byte {
	t.Helper()
	input, err := staking.ABI.Pack(method, args...)
	require.NoError(t, err)
	to := staking.Address
	tx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    nonce,
		GasPrice: big.NewInt(stakingTestGasPrice),
		Gas:      2_000_000,
		To:       &to,
		Value:    value,
		Data:     input,
	}), signer, from.key)
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return raw
}

// query runs a read-only call of staking's method against the current state.
func (c *stakingTestChain) query(method string, args ...any) ([]any, error) {
	c.t.Helper()
	return stakingQuery(c.t.Context(), c.app, method, args...)
}

// stakingQuery runs a read-only call of staking's method against app's current
// state.
func stakingQuery(ctx context.Context, app abevm.Application, method string, args ...any) ([]any, error) {
	return precompileQuery(ctx, app, staking.Address, staking.ABI, method, args...)
}

// precompileQuery runs a read-only call of method, from contract, at to against
// app's current state.
func precompileQuery(ctx context.Context, app abevm.Application, to common.Address, contract abi.ABI, method string, args ...any) ([]any, error) {
	input, err := contract.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	result, err := app.EvmCall(ctx, &ethcore.Message{
		To:        &to,
		GasLimit:  1_000_000,
		GasPrice:  new(uint256.Int),
		GasFeeCap: new(uint256.Int),
		GasTipCap: new(uint256.Int),
		Value:     new(uint256.Int),
		Data:      input,
	}, abevm.CallOverrides{})
	if err != nil {
		return nil, err
	}
	if result.Err != nil {
		return nil, result.Err
	}
	return contract.Methods[method].Outputs.Unpack(result.ReturnData)
}

// delegation returns delegator's delegation to validator, or false when it has none.
func (c *stakingTestChain) delegation(delegator, validator common.Address) (staking.Delegation, bool) {
	c.t.Helper()
	out, err := c.query(staking.DelegationMethod, delegator, validator)
	if err != nil {
		return staking.Delegation{}, false
	}
	return *abi.ConvertType(out[0], new(staking.Delegation)).(*staking.Delegation), true
}

// stagedOperations returns delegator's operations still staged.
func (c *stakingTestChain) stagedOperations(delegator common.Address) []staking.StagedOperation {
	c.t.Helper()
	staged, err := stagedOperations(c.t.Context(), c.app, delegator)
	require.NoError(c.t, err)
	return staged
}

// stagedOperations returns delegator's operations still staged in app's
// current state.
func stagedOperations(ctx context.Context, app abevm.Application, delegator common.Address) ([]staking.StagedOperation, error) {
	out, err := stakingQuery(ctx, app, staking.StagedOperationsMethod, delegator, []byte{})
	if err != nil {
		return nil, err
	}
	return *abi.ConvertType(out[0], new([]staking.StagedOperation)).(*[]staking.StagedOperation), nil
}

// balance returns addr's balance in the current state.
func (c *stakingTestChain) balance(addr common.Address) *big.Int {
	balance := c.app.EvmBalance(addr)
	return balance.ToBig()
}

// committee returns the voting weight of each member of epoch's committee.
func (c *stakingTestChain) committee(epoch atypes.EpochIndex) map[atypes.PublicKey]uint64 {
	c.t.Helper()
	registry, err := c.app.EpochRegistry()
	require.NoError(c.t, err)
	e, err := registry.Epoch(epoch)
	require.NoError(c.t, err)
	weights := map[atypes.PublicKey]uint64{}
	for lane := range e.Committee().Lanes().All() {
		weights[lane.Validator] = e.Committee().Weight(lane.Validator)
	}
	return weights
}

// weights returns the committee weights of A and B, leaving out a zero weight.
func (c *stakingTestChain) weights(a, b uint64) map[atypes.PublicKey]uint64 {
	weights := map[atypes.PublicKey]uint64{}
	if a > 0 {
		weights[c.a.ValidatorKey] = a
	}
	if b > 0 {
		weights[c.b.ValidatorKey] = b
	}
	return weights
}

func TestEVMOnlyStakingStartsFromTheAutobahnConfig(t *testing.T) {
	c := newStakingTestChain(t)
	_, err := c.query(staking.ParamsMethod)
	require.NoError(t, err, "staking serves queries before it starts")
	_, err = c.query(staking.DelegateMethod, c.opA.address)
	require.Error(t, err, "staking refuses calls before the first block bonds its validators")

	c.finalize()
	out, err := c.query(staking.ParamsMethod)
	require.NoError(t, err)
	params := *abi.ConvertType(out[0], new(staking.StakingParams)).(*staking.StakingParams)
	require.Equal(t, uint64(stakingTestUnbondingTime), params.UnbondingTime, "the first block writes evm_staking's params")
	out, err = c.query(staking.ValidatorsMethod, uint8(3), []byte{})
	require.NoError(t, err)
	bonded := *abi.ConvertType(out[0], new([]staking.Validator)).(*[]staking.Validator)
	require.Len(t, bonded, 2, "the first block bonds every evm_stake")
	for _, v := range bonded {
		switch v.Operator {
		case c.opA.address:
			require.Equal(t, common.BytesToHash(c.a.ValidatorKey.Bytes()), v.ConsensusPubkey)
			require.Equal(t, sei(30), v.Tokens)
		case c.opB.address:
			require.Equal(t, common.BytesToHash(c.b.ValidatorKey.Bytes()), v.ConsensusPubkey)
			require.Equal(t, sei(20), v.Tokens)
		default:
			t.Fatalf("unexpected bonded validator %s", v.Operator)
		}
	}
	require.Equal(t, sei(1), c.balance(c.opA.address), "the operator's balance pays its self-delegation")

	c.finalizeThrough(3)
	require.Equal(t, c.weights(1, 1), c.committee(0), "the configured validators commit epoch 0")
	require.Equal(t, c.weights(1, 1), c.committee(1), "and epoch 1")
	require.Equal(t, c.weights(30, 20), c.committee(2), "the end of epoch 0 derives epoch 2 from staking")
}

func TestEVMOnlyStakingTakesSelfDelegationsBeforeTheFirstBlocksTransactions(t *testing.T) {
	c := newStakingTestChain(t)
	recipient := common.HexToAddress("0xdead")
	// A holds 31 SEI at genesis, 30 of them its self-delegation.
	c.finalize(c.transferTx(c.opA, recipient, sei(5)))

	out, err := c.query(staking.ValidatorsMethod, uint8(3), []byte{})
	require.NoError(t, err)
	require.Len(t, *abi.ConvertType(out[0], new([]staking.Validator)).(*[]staking.Validator), 2,
		"the first block bonds both validators whatever its transactions spend")
	require.Zero(t, c.balance(recipient).Sign(), "A's transfer met only the 1 SEI left after its self-delegation")
	require.Equal(t, sei(1), c.balance(c.opA.address))
}

func TestEVMOnlyStakingDelegateWeighsInTwoEpochsLater(t *testing.T) {
	c := newStakingTestChain(t)
	c.finalizeThrough(3)

	c.finalize(c.stakingTx(c.delegator, sei(10), staking.DelegateMethod, c.opA.address)) // road 4, epoch 1
	staged := c.stagedOperations(c.delegator.address)
	require.Len(t, staged, 1)
	require.Equal(t, uint64(2), staged[0].Epoch, "an operation takes effect at the end of the epoch after its own")
	require.Equal(t, sei(10), staged[0].Amount)
	_, ok := c.delegation(c.delegator.address, c.opA.address)
	require.False(t, ok, "a staged delegation is not a delegation yet")
	require.Less(t, c.balance(c.delegator.address).Cmp(new(big.Int).Sub(stakingTestDelegatorFunds, sei(10))), 0,
		"the delegation and its gas leave the delegator's balance when it is staged")

	c.finalizeThrough(6)
	require.Equal(t, c.weights(30, 20), c.committee(2), "epoch 2 was derived before the delegation")
	require.Equal(t, c.weights(40, 20), c.committee(3), "the end of epoch 1 derives epoch 3 with it")

	c.finalizeThrough(9)
	delegation, ok := c.delegation(c.delegator.address, c.opA.address)
	require.True(t, ok, "the end of epoch 2 applies it")
	require.Equal(t, sei(10), delegation.Balance)
	require.Empty(t, c.stagedOperations(c.delegator.address))
	require.Equal(t, c.weights(40, 20), c.committee(4))
}

func TestEVMOnlyStakingRedelegateMovesWeightBetweenValidators(t *testing.T) {
	c := newStakingTestChain(t)
	c.finalize()
	c.finalize(c.stakingTx(c.delegator, sei(10), staking.DelegateMethod, c.opA.address)) // road 2, epoch 0
	c.finalizeThrough(6)
	require.Equal(t, c.weights(40, 20), c.committee(3))
	_, ok := c.delegation(c.delegator.address, c.opA.address)
	require.True(t, ok)

	c.finalize(c.stakingTx(c.delegator, nil, staking.RedelegateMethod, c.opA.address, c.opB.address, sei(10))) // road 7, epoch 2
	require.Len(t, c.stagedOperations(c.delegator.address), 1)
	c.finalizeThrough(9)
	require.Equal(t, c.weights(30, 30), c.committee(4), "the end of epoch 2 derives epoch 4 with the redelegation")

	c.finalizeThrough(12)
	_, ok = c.delegation(c.delegator.address, c.opA.address)
	require.False(t, ok, "the end of epoch 3 moves the whole delegation off A")
	delegation, ok := c.delegation(c.delegator.address, c.opB.address)
	require.True(t, ok)
	require.Equal(t, sei(10), delegation.Balance)
	require.Equal(t, c.weights(30, 30), c.committee(5))
}

func TestEVMOnlyStakingUndelegateShrinksTheCommitteeAndReturnsTheTokens(t *testing.T) {
	c := newStakingTestChain(t)
	c.finalize()
	c.finalize(c.stakingTx(c.delegator, sei(10), staking.DelegateMethod, c.opA.address)) // road 2, epoch 0
	c.finalizeThrough(6)

	c.finalize(c.stakingTx(c.delegator, nil, staking.UndelegateMethod, c.opA.address, sei(4))) // road 7, epoch 2
	c.finalizeThrough(9)
	require.Equal(t, c.weights(36, 20), c.committee(4), "the end of epoch 2 derives epoch 4 with the undelegation")

	c.finalizeThrough(12)
	delegation, ok := c.delegation(c.delegator.address, c.opA.address)
	require.True(t, ok)
	require.Equal(t, sei(6), delegation.Balance, "the end of epoch 3 applies it")
	out, err := c.query(staking.UnbondingDelegationMethod, c.delegator.address, c.opA.address)
	require.NoError(t, err)
	unbonding := *abi.ConvertType(out[0], new(staking.UnbondingDelegation)).(*staking.UnbondingDelegation)
	require.Len(t, unbonding.Entries, 1)
	require.Equal(t, sei(4), unbonding.Entries[0].Balance)

	before := c.balance(c.delegator.address)
	c.finalize() // road 13, past the unbonding time
	require.Equal(t, new(big.Int).Add(before, sei(4)), c.balance(c.delegator.address), "the tokens return once the unbonding time has passed")
	_, err = c.query(staking.UnbondingDelegationMethod, c.delegator.address, c.opA.address)
	require.Error(t, err, "the completed entry is gone")
}

func TestEVMOnlyStakingUndelegatingAWholeStakeDropsTheValidatorFromTheCommittee(t *testing.T) {
	c := newStakingTestChain(t)
	c.finalize()
	c.finalize(c.stakingTx(c.opB, nil, staking.UndelegateMethod, c.opB.address, sei(20))) // road 2, epoch 0
	c.finalizeThrough(3)
	require.Equal(t, c.weights(1, 1), c.committee(1))
	require.Equal(t, c.weights(30, 0), c.committee(2), "B holds no power once its undelegation takes effect")

	c.finalizeThrough(6)
	require.Equal(t, c.weights(30, 0), c.committee(3))
	_, ok := c.delegation(c.opB.address, c.opB.address)
	require.False(t, ok, "the end of epoch 1 applies the undelegation")
}

// TestEVMOnlyStakingRefusesCreateValidatorByDefault starts from an autobahn
// config that leaves create_validator_enabled out and finds createValidator
// refused.
func TestEVMOnlyStakingRefusesCreateValidatorByDefault(t *testing.T) {
	c := newStakingTestChain(t)
	created := makeValidator([]byte("staking-validator-created"), []byte("staking-node-created"), "localhost:26662")
	c.finalizeThrough(3)

	c.finalize(c.createValidatorTx(c.delegator, [32]byte(created.ValidatorKey.Bytes()), sei(25)))
	_, err := c.query(staking.ValidatorMethod, c.delegator.address)
	require.Error(t, err, "the call creates no validator")
	require.Empty(t, c.stagedOperations(c.delegator.address), "and stages no self-delegation")
}

// TestEVMOnlyStakingCreatedValidatorWeighsInTwoEpochsLater turns validator
// creation on in the autobahn config and creates a validator whose consensus
// key no node's autobahn config lists. Its weight enters the committee though no
// node can dial it, since nodes find a committee member's address only in their
// autobahn config.
func TestEVMOnlyStakingCreatedValidatorWeighsInTwoEpochsLater(t *testing.T) {
	c := newStakingTestChain(t, func(p *chainparams.Staking) { p.CreateValidatorEnabled = true })
	created := makeValidator([]byte("staking-validator-created"), []byte("staking-node-created"), "localhost:26662")
	key := [32]byte(created.ValidatorKey.Bytes())
	c.finalizeThrough(3)

	c.finalize(c.createValidatorTx(c.delegator, key, sei(25))) // road 4, epoch 1
	out, err := c.query(staking.ValidatorMethod, c.delegator.address)
	require.NoError(t, err, "the validator exists once its call runs")
	v := *abi.ConvertType(out[0], new(staking.Validator)).(*staking.Validator)
	require.Equal(t, common.Hash(key), v.ConsensusPubkey)
	require.Equal(t, uint8(1), v.Status, "unbonded")
	require.Zero(t, v.Tokens.Sign(), "holding no stake until its self-delegation takes effect")
	staged := c.stagedOperations(c.delegator.address)
	require.Len(t, staged, 1)
	require.Equal(t, uint64(2), staged[0].Epoch)
	require.Equal(t, sei(25), staged[0].Amount)

	c.finalize(c.stakingTx(c.delegator, nil, staking.EditValidatorMethod, // road 5
		staking.Description{Moniker: "renamed"}, abi.MaxUint256, new(big.Int)))
	out, err = c.query(staking.ValidatorMethod, c.delegator.address)
	require.NoError(t, err)
	require.Equal(t, "renamed", abi.ConvertType(out[0], new(staking.Validator)).(*staking.Validator).Description.Moniker, "an edit takes effect at once")

	c.finalizeThrough(6)
	require.Equal(t, c.weights(30, 20), c.committee(2))
	want := c.weights(30, 20)
	want[created.ValidatorKey] = 25
	require.Equal(t, want, c.committee(3), "the end of epoch 1 derives epoch 3 with the created validator")

	c.finalizeThrough(9)
	out, err = c.query(staking.ValidatorMethod, c.delegator.address)
	require.NoError(t, err)
	v = *abi.ConvertType(out[0], new(staking.Validator)).(*staking.Validator)
	require.Equal(t, uint8(3), v.Status, "the end of epoch 2 bonds it")
	require.Equal(t, sei(25), v.Tokens)
	require.Equal(t, want, c.committee(4))
}
