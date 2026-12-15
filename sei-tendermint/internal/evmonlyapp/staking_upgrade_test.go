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

// openStakingStartTestNode opens an upgradeTestNode over storage at home. Its
// chain starts past every Giga upgrade but stakingStartUpgrade, commits its
// epochs of stakingTestEpochLength to configured until staking snapshots a set,
// and funds funded as evmOnlyTestAlloc does. With genesis the node runs staking
// and holds stakingStartUpgrade's handler; without it, the node is a binary
// that predates stakingStartUpgrade.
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
	registry := newGovRegistry(params, 0, gov.GenesisElectorate{anvilAddress(t): big.NewInt(1)}, GovUpgrades{Applied: applied}, genesis, nil, handlers)
	storage := openEVMOnlyTestStorageAt(t, home)
	app, err := NewEVMOnlyApplication(
		evmOnlyTestChainID,
		storage,
		openEVMOnlyTestEpochsWithLength(t, storage, configured, 1, stakingTestEpochLength),
		gigaconfig.DefaultConfig.Execution,
		utils.Some(registry),
		evmOnlyTestAlloc(1, funded...),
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
// binary without its handler halts. txs land in the first block after the
// proposal passes. Block 8 is in epoch 2, which block 9 closes.
func haltAtStakingStart(t *testing.T, node upgradeTestNode, txs ...abevm.RawTx) {
	t.Helper()
	require.NoError(t, node.app.InitChain(evmOnlyTestInitChain()))
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 1))
	next := passUpgrade(t, node.app, 2, upgrade.Plan{Name: stakingStartUpgrade, Height: 8})
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, next, txs...))
	runEVMOnlyTestBlocks(t, node.app, next+1, 7)
	_, err := node.app.FinalizeBlock(t.Context(), evmOnlyTestBlock(node.app, 8))
	var needed *upgrade.NeededError
	require.True(t, errors.As(err, &needed), "the binary without the handler halts on the plan: %v", err)
}

func TestStakingStartUpgradeStartsStakingOnAChainThatBeganWithoutIt(t *testing.T) {
	configuredKey := autobahnKey(ed25519.TestSecretKey([]byte("configured")).Public())
	configured := map[types.PublicKey]uint64{configuredKey: 1}
	operator := common.HexToAddress("0xc1")
	home := t.TempDir()
	old := openStakingStartTestNode(t, home, abevm.CommitteeWeights{configuredKey: 1}, utils.None[staking.Genesis](), operator)
	haltAtStakingStart(t, old)
	old.close(t)

	node := openStakingStartTestNode(t, home, abevm.CommitteeWeights{configuredKey: 1}, utils.Some(stakingStartTestGenesis(operator)), operator)
	t.Cleanup(func() { node.close(t) })
	_, err := stakingValidator(t, node.app, operator)
	require.Error(t, err, "staking has no validator before the upgrade")

	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 8))
	require.Equal(t, uint64(8), appliedAt(t, node.app, stakingStartUpgrade))
	validator, err := stakingValidator(t, node.app, operator)
	require.NoError(t, err, "the upgrade writes staking's genesis")
	require.Equal(t, uint8(3), validator.Status, "and the block's EndBlock bonds its validator")
	require.Equal(t, testSei(10), validator.Tokens)
	balance := node.app.EvmBalance(operator)
	require.Equal(t, uint256.MustFromBig(new(big.Int).Sub(evmOnlyTestBalance, testSei(10))), &balance, "from the operator's balance")
	require.Equal(t, configured, committeeWeights(t, node.app, 3), "epoch 3 was derived before the upgrade")

	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 9))
	staked := map[types.PublicKey]uint64{autobahnKey(stakingStartTestKey): 10}
	require.Equal(t, staked, committeeWeights(t, node.app, 4), "epoch 2's close derives epoch 4 from staking's snapshot")

	// Block 10 is in epoch 3, so its delegation takes effect at the end of
	// epoch 4, and epoch 3's close projects it into epoch 5.
	delegate := signedStakingDelegateTx(t, newEVMOnlyTestKey(), operator, testSei(5))
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 10, delegate))
	runEVMOnlyTestBlocks(t, node.app, 11, 12)
	require.Equal(t, map[types.PublicKey]uint64{autobahnKey(stakingStartTestKey): 15}, committeeWeights(t, node.app, 5),
		"staking stages delegations after the upgrade")
}

func TestStakingStartUpgradeLeavesStakingThatBeganAtGenesisAsItIs(t *testing.T) {
	// Gov weighs votes by staking's bonded set once it has one, so the anvil
	// account that votes for the upgrade is the operator.
	operator := anvilAddress(t)
	node := openStakingStartTestNode(t, t.TempDir(), nil, utils.Some(stakingStartTestGenesis(operator)))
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

// signedSendTx returns a raw transaction from key, at nonce 0, sending value to to.
func signedSendTx(t *testing.T, key *ecdsa.PrivateKey, to common.Address, value *big.Int) []byte {
	t.Helper()
	tx := ethtypes.NewTx(&ethtypes.LegacyTx{GasPrice: big.NewInt(evmOnlyMinGasPrice), Gas: 21_000, To: &to, Value: value})
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)), key)
	require.NoError(t, err)
	raw, err := signed.MarshalBinary()
	require.NoError(t, err)
	return raw
}

func TestStakingStartUpgradeLeavesOutAValidatorWhoseOperatorCannotPayItsSelfDelegation(t *testing.T) {
	configuredKey := autobahnKey(ed25519.TestSecretKey([]byte("configured")).Public())
	paying := common.HexToAddress("0xc2")
	spenderKey := utils.OrPanic1(crypto.ToECDSA(crypto.Keccak256([]byte("staking-start-spender"))))
	spender := crypto.PubkeyToAddress(spenderKey.PublicKey)
	genesis := stakingStartTestGenesis(paying)
	genesis.Validators = append(genesis.Validators, testGenesisValidator(spender, ed25519.TestSecretKey([]byte("spender")).Public(), 10))
	home := t.TempDir()
	old := openStakingStartTestNode(t, home, abevm.CommitteeWeights{configuredKey: 1}, utils.None[staking.Genesis](), paying, spender)
	// Leaves the spender 1 SEI, short of its 10 SEI self-delegation.
	haltAtStakingStart(t, old, signedSendTx(t, spenderKey, common.HexToAddress("0xd0"), new(big.Int).Sub(evmOnlyTestBalance, testSei(1))))
	old.close(t)

	node := openStakingStartTestNode(t, home, abevm.CommitteeWeights{configuredKey: 1}, utils.Some(genesis), paying, spender)
	t.Cleanup(func() { node.close(t) })
	before := node.app.EvmBalance(spender)
	require.True(t, before.ToBig().Cmp(testSei(10)) < 0, "the operator spent its balance before the upgrade")
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 8))
	require.Equal(t, uint64(8), appliedAt(t, node.app, stakingStartUpgrade))
	validator, err := stakingValidator(t, node.app, paying)
	require.NoError(t, err, "the upgrade starts staking with the operator that can pay")
	require.Equal(t, testSei(10), validator.Tokens)
	_, err = stakingValidator(t, node.app, spender)
	require.Error(t, err, "and leaves out the one that cannot")
	after := node.app.EvmBalance(spender)
	require.Equal(t, before, after, "taking nothing from it")

	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 9))
	require.Equal(t, map[types.PublicKey]uint64{autobahnKey(stakingStartTestKey): 10}, committeeWeights(t, node.app, 4))
}

func TestStakingStartUpgradeKeepsTheConfiguredCommitteeWhenNoOperatorCanPay(t *testing.T) {
	configuredKey := autobahnKey(ed25519.TestSecretKey([]byte("configured")).Public())
	configured := map[types.PublicKey]uint64{configuredKey: 1}
	operator := common.HexToAddress("0xc3")
	home := t.TempDir()
	old := openStakingStartTestNode(t, home, abevm.CommitteeWeights{configuredKey: 1}, utils.None[staking.Genesis]())
	haltAtStakingStart(t, old)
	old.close(t)

	node := openStakingStartTestNode(t, home, abevm.CommitteeWeights{configuredKey: 1}, utils.Some(stakingStartTestGenesis(operator)))
	t.Cleanup(func() { node.close(t) })
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 8))
	require.Equal(t, uint64(8), appliedAt(t, node.app, stakingStartUpgrade))
	_, err := stakingValidator(t, node.app, operator)
	require.Error(t, err, "the upgrade bonds no validator")

	runEVMOnlyTestBlocks(t, node.app, 9, 12)
	require.Equal(t, configured, committeeWeights(t, node.app, 5), "and the configured committee carries on")
}
