package evmonlyapp

import (
	"math/big"
	"testing"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/distribution"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// stakingGenesisTestOperator is the operator of the staking genesis test
// chains' only validator.
var stakingGenesisTestOperator = common.HexToAddress("0xb1")

// stakingGenesisTestGenesis is a staking genesis whose only validator
// self-delegates 10 SEI from stakingGenesisTestOperator.
var stakingGenesisTestGenesis = staking.Genesis{
	Params:     staking.DefaultParams(),
	Validators: []staking.GenesisValidator{testGenesisValidator(stakingGenesisTestOperator, ed25519.TestSecretKey([]byte("staking-genesis")).Public(), 10)},
}

// openStakingGenesisTestApp opens the application at home with gov's registry,
// which runs staking with genesis when it is set, and with
// stakingGenesisTestOperator holding 10 SEI at genesis.
func openStakingGenesisTestApp(t *testing.T, home string, genesis utils.Option[staking.Genesis]) (abapp.Application, *bootstrap.GigaStorageManager) {
	t.Helper()
	registry := NewGovRegistry(gov.DefaultParams(), 0, gov.GenesisElectorate{common.HexToAddress("0xa1"): big.NewInt(1)}, GovUpgrades{Applied: testAppliedUpgrades}, genesis, utils.None[distribution.Genesis](), nil)
	alloc := GenesisAlloc{InitialHeight: 1, Accounts: balanceAlloc(map[common.Address]*uint256.Int{
		stakingGenesisTestOperator: uint256.MustFromBig(testSei(10)),
	})}
	storage := openEVMOnlyTestStorageAt(t, home)
	app, err := NewEVMOnlyApplication(
		evmOnlyTestChainID, storage,
		openEVMOnlyTestEpochs(t, storage, nil, 1),
		gigaconfig.DefaultConfig.Execution,
		utils.Some(registry),
		alloc,
		utils.None[string](),
	)
	require.NoError(t, err)
	return app, storage
}

// stakingGenesisTestValidator returns staking's validator for
// stakingGenesisTestOperator, or an error when staking has none.
func stakingGenesisTestValidator(t *testing.T, app abapp.Application) (staking.Validator, error) {
	t.Helper()
	out, err := precompileCall(t, app, staking.Address, staking.ABI, staking.ValidatorMethod, stakingGenesisTestOperator)
	if err != nil {
		return staking.Validator{}, err
	}
	return *abi.ConvertType(out[0], new(staking.Validator)).(*staking.Validator), nil
}

func TestStakingWritesItsGenesisAtTheChainsFirstBlockOnly(t *testing.T) {
	app, storage := openStakingGenesisTestApp(t, t.TempDir(), utils.Some(stakingGenesisTestGenesis))
	defer closeEVMOnlyTestApp(t, app, storage)
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))

	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1))
	validator, err := stakingGenesisTestValidator(t, app)
	require.NoError(t, err, "the first block writes staking's genesis")
	require.Equal(t, uint8(3), validator.Status, "and bonds its validator")
	require.Equal(t, testSei(10), validator.Tokens)

	// Writing genesis again would fail the block, since staking has bonded a set.
	runEVMOnlyTestBlocks(t, app, 2, 3)
	validator, err = stakingGenesisTestValidator(t, app)
	require.NoError(t, err)
	require.Equal(t, testSei(10), validator.Tokens, "later blocks leave the genesis stake as it is")
	balance := app.EvmBalance(stakingGenesisTestOperator)
	require.True(t, balance.IsZero(), "the self-delegation is taken once")
}

func TestStakingWritesNoGenesisOnAChainPastItsFirstBlock(t *testing.T) {
	home := t.TempDir()
	app, storage := openStakingGenesisTestApp(t, home, utils.None[staking.Genesis]())
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1))
	closeEVMOnlyTestApp(t, app, storage)

	app, storage = openStakingGenesisTestApp(t, home, utils.Some(stakingGenesisTestGenesis))
	defer closeEVMOnlyTestApp(t, app, storage)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2))
	_, err := stakingGenesisTestValidator(t, app)
	require.Error(t, err, "staking has no validator")
	balance := app.EvmBalance(stakingGenesisTestOperator)
	require.Equal(t, uint256.MustFromBig(testSei(10)), &balance, "and took no self-delegation")
}
