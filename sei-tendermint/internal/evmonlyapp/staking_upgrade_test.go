package evmonlyapp

import (
	"crypto/ecdsa"
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/app/upgradenames"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/upgrade"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// stakingStartTestKey is the consensus key of the staking start test chains'
// only staked validator.
var stakingStartTestKey = ed25519.TestSecretKey([]byte("staking-start")).Public()

// stakingStartTestGenesis is a staking genesis whose only validator
// self-delegates 10 SEI from operator under stakingStartTestKey.
func stakingStartTestGenesis(operator common.Address) staking.Genesis {
	return staking.Genesis{
		Params:     staking.DefaultParams(),
		Validators: []staking.GenesisValidator{testGenesisValidator(operator, stakingStartTestKey, 10)},
	}
}

// stakingStartTestBalance is the genesis balance stakingStartTestAlloc gives
// each account it funds, 1,000,000 SEI.
var stakingStartTestBalance = testSei(1_000_000)

// stakingStartTestAlloc returns a genesis alloc at height 1 that gives
// stakingStartTestBalance to the anvil account and to each funded address, and
// nothing to any other account.
func stakingStartTestAlloc(t *testing.T, funded ...common.Address) GenesisAlloc {
	t.Helper()
	balances := map[common.Address]*uint256.Int{anvilAddress(t): uint256.MustFromBig(stakingStartTestBalance)}
	for _, address := range funded {
		balances[address] = uint256.MustFromBig(stakingStartTestBalance)
	}
	return GenesisAlloc{InitialHeight: 1, Accounts: balanceAlloc(balances)}
}

// signedStakingDelegateTx returns key's first transaction, delegating amount to
// operator through the staking precompile.
func signedStakingDelegateTx(t *testing.T, key *ecdsa.PrivateKey, operator common.Address, amount *big.Int) []byte {
	t.Helper()
	data, err := staking.ABI.Pack(staking.DelegateMethod, operator)
	require.NoError(t, err)
	to := staking.Address
	tx := ethtypes.NewTx(&ethtypes.LegacyTx{
		GasPrice: big.NewInt(evmOnlyMinGasPrice),
		Gas:      500_000,
		To:       &to,
		Value:    amount,
		Data:     data,
	})
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)), key)
	require.NoError(t, err)
	raw, err := signed.MarshalBinary()
	require.NoError(t, err)
	return raw
}

// openStakingStartTestNode opens an upgradeTestNode over storage at home. Its
// chain starts past every Giga upgrade but stakingStartUpgrade, commits its
// epochs of stakingTestEpochLength to configured until staking snapshots a set,
// and funds the accounts stakingStartTestAlloc funds for funded. With genesis
// the node runs staking and holds stakingStartUpgrade's handler; without it,
// the node is a binary that predates stakingStartUpgrade.
func openStakingStartTestNode(t *testing.T, home string, configured abevm.CommitteeWeights, genesis utils.Option[staking.Genesis], funded ...common.Address) upgradeTestNode {
	t.Helper()
	handlers := upgradeHandlers()
	delete(handlers, testUpgradeName)
	delete(handlers, testMinorUpgradeName)
	if !genesis.IsPresent() {
		delete(handlers, stakingStartUpgrade)
	}
	params := gov.DefaultParams()
	params.VotingPeriod = uint64(4 * time.Second)
	params.ExpeditedVotingPeriod = uint64(2 * time.Second)
	applied := slices.DeleteFunc(upgradenames.Giga(), func(name string) bool { return name == stakingStartUpgrade })
	registry := newGovRegistry(params, 0, gov.GenesisElectorate{anvilAddress(t): big.NewInt(1)}, GovUpgrades{Applied: applied}, genesis, handlers)
	storage := openEVMOnlyTestStorageAt(t, home)
	app, err := NewEVMOnlyApplication(
		evmOnlyTestChainID,
		storage,
		openEVMOnlyTestEpochsWithLength(t, storage, configured, 1, stakingTestEpochLength),
		gigaconfig.DefaultConfig.Execution,
		utils.Some(registry),
		utils.Some(stakingStartTestAlloc(t, funded...)),
		utils.Some(home),
	)
	require.NoError(t, err)
	return upgradeTestNode{app: app, storage: storage}
}

// stakingValidator returns staking's validator for operator, or an error when
// staking has none.
func stakingValidator(t *testing.T, app abevm.Application, operator common.Address) (staking.Validator, error) {
	t.Helper()
	out, err := precompileCall(t, app, staking.Address, staking.ABI, staking.ValidatorMethod, operator)
	if err != nil {
		return staking.Validator{}, err
	}
	return *abi.ConvertType(out[0], new(staking.Validator)).(*staking.Validator), nil
}

// appliedAt returns the height app's chain applied the upgrade name at, or 0.
func appliedAt(t *testing.T, app abevm.Application, name string) uint64 {
	t.Helper()
	out, err := precompileCall(t, app, upgrade.Address, upgrade.ABI, upgrade.AppliedPlanMethod, name)
	require.NoError(t, err)
	return out[0].(uint64)
}

// haltAtStakingStart runs node's chain from its first block to a halt at
// block 8, where an expedited proposal schedules stakingStartUpgrade, as a
// binary without its handler halts. Block 8 is in epoch 2, which block 9 closes.
func haltAtStakingStart(t *testing.T, node upgradeTestNode) {
	t.Helper()
	require.NoError(t, node.app.InitChain(evmOnlyTestInitChain()))
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 1))
	next := passUpgrade(t, node.app, 2, upgrade.Plan{Name: stakingStartUpgrade, Height: 8})
	runEVMOnlyTestBlocks(t, node.app, next, 7)
	_, err := node.app.FinalizeBlock(t.Context(), evmOnlyTestBlock(node.app, 8))
	var needed *upgrade.NeededError
	require.True(t, errors.As(err, &needed), "the binary without the handler halts on the plan: %v", err)
}

func TestStakingStartUpgradeStartsStakingOnAChainThatBeganWithoutIt(t *testing.T) {
	configuredKey := autobahnKey(ed25519.TestSecretKey([]byte("configured")).Public())
	configured := map[types.PublicKey]uint64{configuredKey: 1}
	operator := common.HexToAddress("0xc1")
	delegator, err := crypto.GenerateKey()
	require.NoError(t, err)
	funded := []common.Address{operator, crypto.PubkeyToAddress(delegator.PublicKey)}
	home := t.TempDir()
	old := openStakingStartTestNode(t, home, abevm.CommitteeWeights{configuredKey: 1}, utils.None[staking.Genesis](), funded...)
	haltAtStakingStart(t, old)
	old.close(t)

	node := openStakingStartTestNode(t, home, abevm.CommitteeWeights{configuredKey: 1}, utils.Some(stakingStartTestGenesis(operator)), funded...)
	t.Cleanup(func() { node.close(t) })
	_, err = stakingValidator(t, node.app, operator)
	require.Error(t, err, "staking has no validator before the upgrade")

	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 8))
	require.Equal(t, uint64(8), appliedAt(t, node.app, stakingStartUpgrade))
	validator, err := stakingValidator(t, node.app, operator)
	require.NoError(t, err, "the upgrade writes staking's genesis")
	require.Equal(t, uint8(3), validator.Status, "and the block's EndBlock bonds its validator")
	require.Equal(t, testSei(10), validator.Tokens)
	balance := node.app.EvmBalance(operator)
	require.Equal(t, uint256.MustFromBig(new(big.Int).Sub(stakingStartTestBalance, testSei(10))), &balance, "from the operator's balance")
	require.Equal(t, configured, committeeWeights(t, node.app, 3), "epoch 3 was derived before the upgrade")

	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 9))
	staked := map[types.PublicKey]uint64{autobahnKey(stakingStartTestKey): 10}
	require.Equal(t, staked, committeeWeights(t, node.app, 4), "epoch 2's close derives epoch 4 from staking's snapshot")

	// Block 10 is in epoch 3, so its delegation takes effect at the end of
	// epoch 4, and epoch 3's close projects it into epoch 5.
	delegate := signedStakingDelegateTx(t, delegator, operator, testSei(5))
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 10, delegate))
	runEVMOnlyTestBlocks(t, node.app, 11, 12)
	require.Equal(t, map[types.PublicKey]uint64{autobahnKey(stakingStartTestKey): 15}, committeeWeights(t, node.app, 5),
		"staking stages delegations after the upgrade")
}

func TestStakingStartUpgradeLeavesStakingThatBeganAtGenesisAsItIs(t *testing.T) {
	operator := common.HexToAddress("0xc3")
	node := openStakingStartTestNode(t, t.TempDir(), nil, utils.Some(stakingStartTestGenesis(operator)), operator)
	t.Cleanup(func() { node.close(t) })
	require.NoError(t, node.app.InitChain(evmOnlyTestInitChain()))
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 1))
	// A minor plan lets the binary that holds its handler run until it is due.
	next := passUpgrade(t, node.app, 2, upgrade.Plan{Name: stakingStartUpgrade, Height: 8, Info: `{"upgradeType":"minor"}`})
	runEVMOnlyTestBlocks(t, node.app, next, 7)
	before := node.app.EvmBalance(operator)

	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 8))
	require.Equal(t, uint64(8), appliedAt(t, node.app, stakingStartUpgrade))
	validator, err := stakingValidator(t, node.app, operator)
	require.NoError(t, err)
	require.Equal(t, testSei(10), validator.Tokens, "the upgrade leaves the genesis stake as it is")
	after := node.app.EvmBalance(operator)
	require.Equal(t, before, after, "and takes no second self-delegation")
}

func TestStakingStartUpgradeFailsTheBlockWhenAnOperatorCannotPayItsSelfDelegation(t *testing.T) {
	operator := common.HexToAddress("0xc2")
	home := t.TempDir()
	old := openStakingStartTestNode(t, home, nil, utils.None[staking.Genesis]())
	haltAtStakingStart(t, old)
	old.close(t)

	node := openStakingStartTestNode(t, home, nil, utils.Some(stakingStartTestGenesis(operator)))
	t.Cleanup(func() { node.close(t) })
	_, err := node.app.FinalizeBlock(t.Context(), evmOnlyTestBlock(node.app, 8))
	require.Error(t, err)
	require.Contains(t, err.Error(), `upgrade "g3" handler`)
	require.Contains(t, err.Error(), operator.Hex())
}
