package app_test

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/sei-protocol/sei-chain/app"
	gigaevmtypes "github.com/sei-protocol/sei-chain/giga/deps/xevm/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	slashingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/slashing/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/sei-protocol/sei-chain/x/evm/types/ethtx"
	minttypes "github.com/sei-protocol/sei-chain/x/mint/types"
	"github.com/stretchr/testify/require"
)

var (
	forkReplayGenesisTime = time.Unix(1_700_000_000, 0).UTC()
	// forkReplayUpgradeTime is after every block the replay runs.
	forkReplayUpgradeTime = forkReplayGenesisTime.Add(time.Hour)
	forkReplayContract    = common.HexToAddress("0x00000000000000000000000000000000006881c1")
	// forkReplaySenderKey is the first default Anvil account.
	forkReplaySenderKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
)

// forkReplayClzCode stores CLZ(1) in slot 0. CLZ is an Osaka opcode.
var forkReplayClzCode = []byte{
	0x60, 0x01, // PUSH1 1
	0x1e,       // CLZ
	0x60, 0x00, // PUSH1 0
	0x55, // SSTORE
	0x00, // STOP
}

// forkReplayBlock is one block of the replay and the AppHash it committed.
type forkReplayBlock struct {
	appHash []byte
	codes   []uint32
}

// runForkReplay builds the same chain from genesis under the given app.toml
// values and returns each block's AppHash and transaction result codes. The
// second block calls a contract that runs CLZ.
func runForkReplay(t *testing.T, extra map[string]interface{}) []forkReplayBlock {
	t.Helper()
	// The setup helper creates its home directory under TMPDIR.
	t.Setenv("TMPDIR", t.TempDir())
	a := app.SetupWithAppOptsAndDefaultHome(true, app.TestAppOpts{Extra: extra}, false, false)
	genesis, err := json.Marshal(app.NewDefaultGenesisState(a.AppCodec()))
	require.NoError(t, err)
	_, err = a.InitChain(&abci.RequestInitChain{
		Time:            forkReplayGenesisTime,
		ChainId:         "con-688",
		ConsensusParams: app.DefaultConsensusParams,
		InitialHeight:   1,
		AppStateBytes:   genesis,
	})
	require.NoError(t, err)
	ctx := a.GetContextForDeliverTx([]byte{})

	// The default epoch genesis is stamped with the wall clock rather than the chain's genesis time.
	epoch := a.EpochKeeper.GetEpoch(ctx)
	epoch.GenesisTime, epoch.CurrentEpochStartTime = forkReplayGenesisTime, forkReplayGenesisTime
	a.EpochKeeper.SetEpoch(ctx, epoch)

	proposer := addForkReplayValidator(t, a, ctx)

	key, err := crypto.HexToECDSA(forkReplaySenderKey)
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	funds := sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(1_000_000_000)))
	require.NoError(t, a.BankKeeper.MintCoins(ctx, minttypes.ModuleName, funds))
	require.NoError(t, a.BankKeeper.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, sdk.AccAddress(sender[:]), funds))
	a.EvmKeeper.SetCode(ctx, forkReplayContract, forkReplayClzCode)

	callTx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    0,
		GasPrice: big.NewInt(100_000_000_000),
		Gas:      100_000,
		To:       &forkReplayContract,
	}), ethtypes.NewPragueSigner(a.EvmKeeper.ChainID(ctx)), key)
	require.NoError(t, err)
	txData, err := ethtx.NewTxDataFromTx(callTx)
	require.NoError(t, err)
	msg, err := evmtypes.NewMsgEVMTransaction(txData)
	require.NoError(t, err)
	txConfig := app.MakeEncodingConfig().TxConfig
	builder := txConfig.NewTxBuilder()
	require.NoError(t, builder.SetMsgs(msg))
	callTxBytes, err := txConfig.TxEncoder()(builder.GetTx())
	require.NoError(t, err)

	var blocks []forkReplayBlock
	for i, txs := range [][][]byte{nil, {callTxBytes}} {
		height := int64(i + 1)
		res, err := a.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
			Txs: txs,
			DecidedLastCommit: abci.CommitInfo{
				Votes: []abci.VoteInfo{{Validator: abci.Validator{Address: proposer, Power: 1}, SignedLastBlock: true}},
			},
			Hash: []byte("con-688"),
			Header: &tmproto.Header{
				ChainID:         "con-688",
				Height:          height,
				ProposerAddress: proposer,
				Time:            forkReplayGenesisTime.Add(time.Duration(height) * time.Second),
			},
		})
		require.NoError(t, err)
		_, err = a.Commit(context.Background())
		require.NoError(t, err)
		block := forkReplayBlock{appHash: res.AppHash}
		for _, r := range res.TxResults {
			block.codes = append(block.codes, r.Code)
		}
		blocks = append(blocks, block)
	}
	return blocks
}

// addForkReplayValidator adds a bonded-ready validator with a fixed consensus
// key and returns its consensus address.
func addForkReplayValidator(t *testing.T, a *app.App, ctx sdk.Context) []byte {
	t.Helper()
	key := ed25519.GenPrivKeyFromSecret([]byte("con-688")).PubKey()
	address := key.Address()
	a.AccountKeeper.SetAccount(ctx, a.AccountKeeper.NewAccountWithAddress(ctx, sdk.AccAddress(address)))
	validator, err := stakingtypes.NewValidator(sdk.ValAddress(address), key, stakingtypes.NewDescription("con-688", "", "", "", ""))
	require.NoError(t, err)
	a.StakingKeeper.SetValidator(ctx, validator)
	require.NoError(t, a.StakingKeeper.SetValidatorByConsAddr(ctx, validator))
	a.StakingKeeper.SetNewValidatorByPowerIndex(ctx, validator)
	a.StakingKeeper.AfterValidatorCreated(ctx, validator.GetOperator())
	a.SlashingKeeper.SetValidatorSigningInfo(ctx, sdk.ConsAddress(address),
		slashingtypes.NewValidatorSigningInfo(sdk.ConsAddress(address), 0, 0, time.Unix(0, 0), false, 0))
	return address
}

// TestPreOsakaBlocksReplayUnderConfiguredForkTime replays blocks from before the
// v6.9 upgrade, as a node restoring a pre-v6.9 snapshot does. With
// sei_amsterdam_time, and so Osaka, set to the upgrade time the replay commits
// the AppHashes the chain committed under pre-Osaka rules; with the binary
// default it does not.
func TestPreOsakaBlocksReplayUnderConfiguredForkTime(t *testing.T) {
	t.Cleanup(func() {
		defaults := evmtypes.DefaultForkTimes()
		defaults.Apply()
		gigaevmtypes.OsakaTime = defaults.OsakaTime
		gigaevmtypes.SeiAmsterdamTime = defaults.SeiAmsterdamTime
	})

	preOsaka := runForkReplay(t, map[string]interface{}{evmtypes.FlagSeiAmsterdamTime: int64(-1)})
	require.NotZero(t, preOsaka[1].codes[0], "CLZ must be an invalid opcode before Osaka")

	t.Run("sei_amsterdam_time at the upgrade reproduces the chain", func(t *testing.T) {
		replay := runForkReplay(t, map[string]interface{}{evmtypes.FlagSeiAmsterdamTime: forkReplayUpgradeTime.Unix()})
		require.Equal(t, preOsaka, replay)
	})

	t.Run("binary default diverges", func(t *testing.T) {
		replay := runForkReplay(t, nil)
		require.Equal(t, preOsaka[0], replay[0], "blocks without EVM transactions must not diverge")
		require.Zero(t, replay[1].codes[0], "CLZ must run under Osaka")
		require.NotEqual(t, preOsaka[1].appHash, replay[1].appHash)
	})
}
