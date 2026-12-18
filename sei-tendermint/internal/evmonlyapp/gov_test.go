package evmonlyapp

import (
	"math/big"
	"testing"
	"time"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/distribution"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// anvilKey0 is anvil account 0 of the test mnemonic.
const anvilKey0 = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"

func newGovEVMOnlyTestApp(t *testing.T, params gov.Params, startingProposalID uint64) abapp.Application {
	t.Helper()
	registry := NewGovRegistry(params, startingProposalID, gov.GenesisElectorate{common.HexToAddress("0xa1"): big.NewInt(1)}, GovUpgrades{Applied: testAppliedUpgrades}, utils.None[staking.Genesis](), utils.None[distribution.Genesis](), nil)
	return newEVMOnlyTestAppWithRegistry(t, registry)
}

func newEVMOnlyTestAppWithRegistry(t *testing.T, registry precompiles.Registry) abapp.Application {
	t.Helper()
	storageConfig, err := seidbconfig.AutobahnStorageConfig(t.TempDir())
	require.NoError(t, err)
	storage := openEVMOnlyTestStorage(t, storageConfig)
	app, err := NewEVMOnlyApplication(
		evmOnlyTestChainID,
		storage,
		openEVMOnlyTestEpochs(t, storage, nil, 1),
		gigaconfig.DefaultConfig.Execution,
		utils.Some(registry),
		evmOnlyTestAlloc(1),
		utils.None[string](),
	)
	require.NoError(t, err)
	t.Cleanup(func() { closeEVMOnlyTestApp(t, app, storage) })
	err = app.InitChain(evmOnlyTestInitChain())
	require.NoError(t, err)
	return app
}

// govCall runs a read-only gov call against the app's committed state.
func govCall(t *testing.T, app abapp.Application, method string, args ...interface{}) ([]interface{}, error) {
	t.Helper()
	return precompileCall(t, app, gov.Address, gov.ABI, method, args...)
}

func precompileCall(t *testing.T, app abapp.Application, to common.Address, contract abi.ABI, method string, args ...interface{}) ([]interface{}, error) {
	t.Helper()
	input, err := contract.Pack(method, args...)
	require.NoError(t, err)
	msg := callMessage(common.Address{}, &to)
	msg.Data = input
	msg.GasLimit = 1_000_000
	result, err := app.(*evmOnlyApplication).EvmCall(t.Context(), msg, abevm.CallOverrides{})
	require.NoError(t, err)
	if result.Err != nil {
		return nil, result.Err
	}
	return contract.Methods[method].Outputs.Unpack(result.ReturnData)
}

func signedGovTx(t *testing.T, nonce uint64, value *big.Int, method string, args ...interface{}) []byte {
	t.Helper()
	key, err := crypto.HexToECDSA(anvilKey0)
	require.NoError(t, err)
	input, err := gov.ABI.Pack(method, args...)
	require.NoError(t, err)
	to := gov.Address
	tx := ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    nonce,
		GasPrice: big.NewInt(evmOnlyMinGasPrice),
		Gas:      5_000_000,
		To:       &to,
		Value:    value,
		Data:     input,
	})
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)), key)
	require.NoError(t, err)
	raw, err := signed.MarshalBinary()
	require.NoError(t, err)
	return raw
}

func TestEVMOnlyApplicationStartsGovAtTheFirstBlock(t *testing.T) {
	params := gov.DefaultParams()
	params.VotingPeriod = uint64(40 * time.Second)
	params.ExpeditedVotingPeriod = uint64(20 * time.Second)
	app := newGovEVMOnlyTestApp(t, params, 500)

	_, err := govCall(t, app, gov.ParamsMethod)
	require.Error(t, err, "gov refuses calls before the first block writes its params")
	_, err = precompileCall(t, app, chainparams.Address, chainparams.ABI, chainparams.ParamMethod, "gov", "votingparams.voting_period")
	require.Error(t, err, "params refuses calls before the first block writes them")

	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1))
	_, err = precompileCall(t, app, chainparams.Address, chainparams.ABI, chainparams.ParamMethod, "gov", "votingparams.voting_period")
	require.NoError(t, err)
	out, err := govCall(t, app, gov.ParamsMethod)
	require.NoError(t, err)
	var got gov.GovParams
	abi.ConvertType(out[0], &got)
	require.Equal(t, uint64(40*time.Second), got.VotingPeriod)

	submit := signedGovTx(t, 0, nil, gov.SubmitTextProposalMethod, "t", "d", false)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2, submit))
	out, err = govCall(t, app, gov.ProposalMethod, uint64(500))
	require.NoError(t, err)
	var prop gov.ProposalData
	abi.ConvertType(out[0], &prop)
	require.Equal(t, uint64(500), prop.Id, "the first proposal takes the starting id")
}

func TestGovEndBlockBackfillsAutobahnGenesisOnExistingChain(t *testing.T) {
	// Simulate an existing chain where gov params were already written without autobahn params.
	reg := NewGovRegistry(gov.DefaultParams(), 1, gov.GenesisElectorate{}, GovUpgrades{}, utils.None[staking.Genesis](), utils.None[distribution.Genesis](), atypes.DefaultEpochParams())
	contract, ok := reg.Get(gov.Address)
	require.True(t, ok)
	eb := contract.(precompiles.EndBlocker)

	state := newRegistryTestState(nil)
	require.NoError(t, gov.SetParams(state, gov.DefaultParams()))
	require.False(t, chainparams.HasAutobahn(state))

	failures, err := eb.EndBlock(precompiles.BlockContext{Number: 10, UnixNano: 100}, state)
	require.NoError(t, err)
	require.Empty(t, failures)
	require.True(t, chainparams.HasAutobahn(state))
	require.Equal(t, chainparams.AutobahnFromEpochParams(atypes.DefaultEpochParams()), chainparams.ReadAutobahn(state))
}
