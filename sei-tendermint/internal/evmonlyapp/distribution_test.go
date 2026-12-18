package evmonlyapp

import (
	"crypto/ecdsa"
	"math/big"
	"testing"
	"time"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/distribution"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// rewardsTestOperatorKey signs for the operator of the rewards test chains'
// only genesis validator.
var rewardsTestOperatorKey = utils.OrPanic1(crypto.ToECDSA(crypto.Keccak256([]byte("rewards-operator"))))

// rewardsTestOperator is the operator rewardsTestOperatorKey signs for.
var rewardsTestOperator = crypto.PubkeyToAddress(rewardsTestOperatorKey.PublicKey)

// rewardsTestDAO is the rewards test chains' DAO.
var rewardsTestDAO = common.HexToAddress("0xda0")

// rewardsTestTipPrice is a gas price three times the genesis base fee, so a
// transfer at it pays a tip.
var rewardsTestTipPrice = big.NewInt(3 * evmOnlyGenesisMinFeePerGas)

// rewardsTestConfigured is the rewards test chains' configured committee,
// the same on every node.
var rewardsTestConfigured = abapp.CommitteeWeights{autobahnKey(ed25519.TestSecretKey([]byte("configured")).Public()): 1}

// rewardsTestStakingGenesis is a staking genesis whose only validator
// self-delegates 10 SEI from rewardsTestOperator, at no commission.
func rewardsTestStakingGenesis() staking.Genesis {
	return staking.Genesis{
		Params:     staking.DefaultParams(),
		Validators: []staking.GenesisValidator{testGenesisValidator(rewardsTestOperator, ed25519.TestSecretKey([]byte("rewards")).Public(), 10)},
	}
}

// rewardsTestDistributionGenesis pays rewardsTestDAO and releases 1 SEI a
// second for the 100 seconds from block 1's time.
func rewardsTestDistributionGenesis() distribution.Genesis {
	start := uint64(evmOnlyTestBlockTime(1).UnixNano()) //nolint:gosec // G115: the test time is after 1970.
	return distribution.Genesis{
		Params:          chainparams.Distribution{WithdrawAddrEnabled: true, DAOAddress: rewardsTestDAO},
		ReleaseSchedule: []distribution.ReleasePeriod{{StartTime: start, EndTime: start + uint64(100*time.Second), Amount: testSei(100)}},
	}
}

// openRewardsTestNode opens the application over the storage at home, running
// gov, staking from rewardsTestStakingGenesis and, when distributionGenesis is
// set, distribution from it. Its epochs are stakingTestEpochLength long, and
// rewardsTestOperator is funded as evmOnlyTestAlloc funds its keys. The caller
// initializes a fresh chain; a reopened one is already initialized.
func openRewardsTestNode(t *testing.T, home string, distributionGenesis utils.Option[distribution.Genesis]) upgradeTestNode {
	t.Helper()
	registry := NewGovRegistry(gov.DefaultParams(), 0, gov.GenesisElectorate{anvilAddress(t): big.NewInt(1)}, GovUpgrades{Applied: testAppliedUpgrades}, utils.Some(rewardsTestStakingGenesis()), distributionGenesis, nil)
	storage := openEVMOnlyTestStorageAt(t, home)
	app, err := NewEVMOnlyApplication(
		evmOnlyTestChainID,
		storage,
		openEVMOnlyTestEpochsWithLength(t, storage, rewardsTestConfigured, 1, stakingTestEpochLength),
		gigaconfig.DefaultConfig.Execution,
		utils.Some(registry),
		evmOnlyTestAlloc(1, rewardsTestOperator),
		utils.None[string](),
	)
	require.NoError(t, err)
	return upgradeTestNode{app: app, storage: storage}
}

// signedDistributionTx returns a raw transaction from key, at nonce, calling
// distribution's method with args.
func signedDistributionTx(t *testing.T, key *ecdsa.PrivateKey, nonce uint64, method string, args ...interface{}) []byte {
	t.Helper()
	data, err := distribution.ABI.Pack(method, args...)
	require.NoError(t, err)
	to := distribution.Address
	tx := ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    nonce,
		GasPrice: big.NewInt(evmOnlyMinGasPrice),
		Gas:      500_000,
		To:       &to,
		Data:     data,
	})
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)), key)
	require.NoError(t, err)
	raw, err := signed.MarshalBinary()
	require.NoError(t, err)
	return raw
}

// distributionAmount returns the amount distribution's view method returns
// for args.
func distributionAmount(t *testing.T, app abapp.Application, method string, args ...interface{}) *big.Int {
	t.Helper()
	out, err := precompileCall(t, app, distribution.Address, distribution.ABI, method, args...)
	require.NoError(t, err)
	return out[0].(*big.Int)
}

// evmBalance returns addr's balance in app's latest state.
func evmBalance(app abapp.Application, addr common.Address) *big.Int {
	balance := app.EvmBalance(addr)
	return balance.ToBig()
}

func TestRewardsSettleEachEpochFromTheChainsFirstBlock(t *testing.T) {
	node := openRewardsTestNode(t, t.TempDir(), utils.Some(rewardsTestDistributionGenesis()))
	t.Cleanup(func() { node.close(t) })
	require.NoError(t, node.app.InitChain(evmOnlyTestInitChain()))

	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 1))
	owed := distributionAmount(t, node.app, distribution.DelegationRewardsMethod, rewardsTestOperator, rewardsTestOperator)
	require.Zero(t, owed.Sign(), "the first block writes distribution's genesis before staking's, so the self-delegation has records")

	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 2, signedEVMOnlyTestTxAtPrice(t, rewardsTestTipPrice)))
	paid := new(big.Int).Mul(big.NewInt(21_000), rewardsTestTipPrice)
	tips := evmBalance(node.app, precompiles.FeeCollector)
	require.Positive(t, tips.Sign(), "the fee collector keeps the tips")
	daoFees := evmBalance(node.app, rewardsTestDAO)
	require.Equal(t, new(big.Int).Sub(paid, tips), daoFees, "and each block's base fees go to the DAO")

	// Block 3 closes epoch 0, 2 seconds after block 1.
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 3))
	daoTips := new(big.Int).Rsh(tips, 1)
	pool := new(big.Int).Add(testSei(2), tips)
	pool.Sub(pool, daoTips)
	outstanding := distributionAmount(t, node.app, distribution.ValidatorOutstandingRewardsMethod, rewardsTestOperator)
	require.Equal(t, pool, outstanding, "the only validator takes the mint and the half of the tips the DAO does not")
	require.Equal(t, new(big.Int).Add(daoFees, daoTips), evmBalance(node.app, rewardsTestDAO))
	require.Zero(t, evmBalance(node.app, precompiles.FeeCollector).Sign(), "settling empties the fee collector")
	require.Equal(t, pool, evmBalance(node.app, distribution.DistributionEscrow), "the escrow backs the rewards")

	// Block 6 closes epoch 1, 3 seconds after block 3.
	runEVMOnlyTestBlocks(t, node.app, 4, 6)
	outstanding = distributionAmount(t, node.app, distribution.ValidatorOutstandingRewardsMethod, rewardsTestOperator)
	require.Equal(t, new(big.Int).Add(pool, testSei(3)), outstanding, "the next epoch settles its own mint")

	recipient := common.HexToAddress("0xd1")
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 7, signedDistributionTx(t, rewardsTestOperatorKey, 0, distribution.SetWithdrawAddressMethod, recipient)))
	owed = distributionAmount(t, node.app, distribution.DelegationRewardsMethod, rewardsTestOperator, rewardsTestOperator)
	require.Positive(t, owed.Sign())
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 8, signedDistributionTx(t, rewardsTestOperatorKey, 1, distribution.WithdrawDelegationRewardsMethod, rewardsTestOperator)))
	require.Equal(t, owed, evmBalance(node.app, recipient), "a withdrawal pays the withdraw address")
	require.Zero(t, distributionAmount(t, node.app, distribution.DelegationRewardsMethod, rewardsTestOperator, rewardsTestOperator).Sign())
}

// TestRewardsReachTheSameAppHashAcrossRestarts runs two nodes over the same
// blocks, one restarting mid-epoch and right after a settlement: a delegation
// joins, epochs settle tips and the mint, and the delegator withdraws.
func TestRewardsReachTheSameAppHashAcrossRestarts(t *testing.T) {
	delegatorKey := newEVMOnlyTestKey()
	delegator := crypto.PubkeyToAddress(delegatorKey.PublicKey)
	// Block 2 is in epoch 0, so the delegation takes effect at epoch 1's close
	// at block 6, and epoch 2's settlement at block 9 pays it.
	txs := map[int64][]abevm.RawTx{
		2:  {signedEVMOnlyTestTxAtPrice(t, rewardsTestTipPrice), signedStakingDelegateTx(t, delegatorKey, rewardsTestOperator, testSei(30))},
		5:  {signedEVMOnlyTestTxAtPrice(t, rewardsTestTipPrice)},
		8:  {signedEVMOnlyTestTxAtPrice(t, rewardsTestTipPrice)},
		11: {signedDistributionTx(t, delegatorKey, 1, distribution.WithdrawDelegationRewardsMethod, rewardsTestOperator)},
	}
	genesis := utils.Some(rewardsTestDistributionGenesis())
	steady := openRewardsTestNode(t, t.TempDir(), genesis)
	t.Cleanup(func() { steady.close(t) })
	home := t.TempDir()
	restarted := openRewardsTestNode(t, home, genesis)
	// Each reopen registers its storage's cleanups, so the close is registered
	// again after it, to run first.
	open := true
	closeRestarted := func() {
		if open {
			open = false
			restarted.close(t)
		}
	}
	t.Cleanup(closeRestarted)
	require.NoError(t, steady.app.InitChain(evmOnlyTestInitChain()))
	require.NoError(t, restarted.app.InitChain(evmOnlyTestInitChain()))

	for height := int64(1); height <= 12; height++ {
		req := evmOnlyTestBlock(steady.app, height, txs[height]...)
		want := finalizeEVMOnlyTestBlock(t, steady.app, req)
		require.Equal(t, want, finalizeEVMOnlyTestBlock(t, restarted.app, req), "block %d", height)
		switch height {
		case 4, 9:
			closeRestarted()
			restarted, open = openRewardsTestNode(t, home, genesis), true
			t.Cleanup(closeRestarted)
		case 10:
			owed := distributionAmount(t, restarted.app, distribution.DelegationRewardsMethod, delegator, rewardsTestOperator)
			require.Positive(t, owed.Sign(), "epoch 2's settlement pays the delegation")
			require.Equal(t, distributionAmount(t, steady.app, distribution.DelegationRewardsMethod, delegator, rewardsTestOperator), owed)
		case 11:
			owed := distributionAmount(t, restarted.app, distribution.DelegationRewardsMethod, delegator, rewardsTestOperator)
			require.Zero(t, owed.Sign(), "the delegator withdrew it")
		}
	}
	owed := distributionAmount(t, restarted.app, distribution.DelegationRewardsMethod, delegator, rewardsTestOperator)
	require.Positive(t, owed.Sign(), "block 12 closes epoch 3, whose settlement pays the delegation again")
}

func TestDistributionNeverStartsOnAChainThatBeganWithoutIt(t *testing.T) {
	home := t.TempDir()
	node := openRewardsTestNode(t, home, utils.None[distribution.Genesis]())
	require.NoError(t, node.app.InitChain(evmOnlyTestInitChain()))
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 1))
	node.close(t)

	node = openRewardsTestNode(t, home, utils.Some(rewardsTestDistributionGenesis()))
	t.Cleanup(func() { node.close(t) })
	delegate := signedStakingDelegateTx(t, newEVMOnlyTestKey(), rewardsTestOperator, testSei(5))
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 2, delegate, signedEVMOnlyTestTxAtPrice(t, rewardsTestTipPrice)))
	// Block 6 closes epoch 1 and applies the delegation, calling the hooks.
	runEVMOnlyTestBlocks(t, node.app, 3, 9)

	validator, err := stakingValidator(t, node.app, rewardsTestOperator)
	require.NoError(t, err)
	require.Equal(t, testSei(15), validator.Tokens, "staking runs as without distribution")
	_, err = precompileCall(t, node.app, distribution.Address, distribution.ABI, distribution.ValidatorOutstandingRewardsMethod, rewardsTestOperator)
	require.Error(t, err, "distribution refuses calls")
	require.Zero(t, evmBalance(node.app, rewardsTestDAO).Sign(), "and leaves the fees where they are")
	require.Positive(t, evmBalance(node.app, precompiles.FeeCollector).Sign())
}
