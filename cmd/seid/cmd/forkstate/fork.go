package forkstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/app"
	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/snapshots"
	snapshottypes "github.com/sei-protocol/sei-chain/sei-cosmos/snapshots/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	upgradetypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/upgrade/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
	evmconfig "github.com/sei-protocol/sei-chain/x/evm/config"
	minttypes "github.com/sei-protocol/sei-chain/x/mint/types"
)

// Account is an account credited with newly minted coins. Address is a bech32 or 0x address.
type Account struct {
	Address string
	Coins   sdk.Coins
}

// Options describes the chain to fork into.
type Options struct {
	ChainID string
	// ValidatorKeys are consensus keys as printed by `seid tendermint show-validator`.
	// The strongest active validator gets the first key, the next one the second, and so on.
	ValidatorKeys  []json.RawMessage
	Accounts       []Account
	Impersonations []Impersonation
	// GenesisTime defaults to the time of the block the state was taken at.
	GenesisTime time.Time
	// VotingPeriod replaces the governance voting period when positive. The
	// expedited period becomes half of it.
	VotingPeriod time.Duration
	// UpgradeName schedules this upgrade at the fork's first block when set.
	UpgradeName string
}

func (o Options) validate() error {
	if o.ChainID == "" {
		return errors.New("chain ID is required")
	}
	if _, live := evmconfig.ChainIDMapping[o.ChainID]; live {
		return fmt.Errorf("chain ID %q belongs to a live network", o.ChainID)
	}
	if len(o.ValidatorKeys) == 0 {
		return errors.New("at least one validator key is required")
	}
	return nil
}

// restoreSnapshot loads a state sync snapshot from the local snapshot store into
// an empty app. A zero height selects the newest snapshot.
func restoreSnapshot(manager *snapshots.Manager, height uint64) error {
	if manager == nil {
		return errors.New("snapshot manager is not configured")
	}
	snapshot, err := findSnapshot(manager, height)
	if err != nil {
		return err
	}
	if err := manager.Restore(*snapshot); err != nil {
		return fmt.Errorf("restore snapshot %d: %w", snapshot.Height, err)
	}
	for i := uint32(0); i < snapshot.Chunks; i++ {
		chunk, err := manager.LoadChunk(snapshot.Height, snapshot.Format, i)
		if err != nil {
			return fmt.Errorf("load chunk %d of snapshot %d: %w", i, snapshot.Height, err)
		}
		if chunk == nil {
			return fmt.Errorf("chunk %d of snapshot %d is missing", i, snapshot.Height)
		}
		if _, err := manager.RestoreChunk(chunk); err != nil {
			return fmt.Errorf("restore chunk %d of snapshot %d: %w", i, snapshot.Height, err)
		}
	}
	return nil
}

func findSnapshot(manager *snapshots.Manager, height uint64) (*snapshottypes.Snapshot, error) {
	list, err := manager.List()
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	var newest *snapshottypes.Snapshot
	for _, s := range list {
		if height != 0 && s.Height == height {
			return s, nil
		}
		if newest == nil || s.Height > newest.Height {
			newest = s
		}
	}
	if height != 0 {
		return nil, fmt.Errorf("no snapshot at height %d", height)
	}
	if newest == nil {
		return nil, errors.New("no snapshots found")
	}
	return newest, nil
}

// Fork commits one version on top of the app's state that gives its strongest
// validators the keys in opts.ValidatorKeys, and returns the genesis document the forked
// chain starts from.
func Fork(a *app.App, opts Options) (*tmtypes.GenesisDoc, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}
	stateHeight := a.LastBlockHeight()
	if stateHeight <= 0 {
		return nil, errors.New("the app has no state to fork")
	}
	// The fork takes one version for its own writes, so its first block is the next one.
	forkHeight, firstBlock := stateHeight+1, stateHeight+2

	cms := a.CommitMultiStore()
	ms := cms.CacheMultiStore()
	ctx := sdk.NewContext(ms, tmproto.Header{ChainID: opts.ChainID, Height: forkHeight}, false)
	ctx = ctx.WithConsensusParams(a.GetConsensusParams(ctx))

	genesisTime, err := resolveGenesisTime(ctx, a, stateHeight, opts.GenesisTime)
	if err != nil {
		return nil, err
	}
	ctx = ctx.WithBlockTime(genesisTime)

	if err := fundAccounts(ctx, a, opts.Accounts); err != nil {
		return nil, err
	}
	for _, imp := range opts.Impersonations {
		if err := impersonate(ctx, a, imp); err != nil {
			return nil, fmt.Errorf("impersonate %s: %w", imp.Address, err)
		}
	}
	if err := takeOverValidators(ctx, a, opts.ValidatorKeys); err != nil {
		return nil, err
	}
	if opts.VotingPeriod > 0 {
		shortenVoting(ctx, a, opts.VotingPeriod)
	}
	if opts.UpgradeName != "" {
		if err := scheduleUpgrade(ctx, a, opts.UpgradeName, firstBlock); err != nil {
			return nil, err
		}
	}
	validators, err := genesisValidators(ctx, a)
	if err != nil {
		return nil, err
	}
	params := tmtypes.ConsensusParamsFromProto(*a.GetConsensusParams(ctx))

	ms.Write()
	if _, err := cms.GetWorkingHash(); err != nil {
		return nil, fmt.Errorf("compute app hash: %w", err)
	}
	commit := cms.Commit(true)
	if commit.Version != forkHeight {
		return nil, fmt.Errorf("committed version %d, want %d", commit.Version, forkHeight)
	}

	doc := &tmtypes.GenesisDoc{
		GenesisTime:     genesisTime,
		ChainID:         opts.ChainID,
		InitialHeight:   firstBlock,
		ConsensusParams: &params,
		Validators:      validators,
		AppHash:         commit.Hash,
		AppState:        json.RawMessage("{}"),
	}
	if err := doc.ValidateAndComplete(); err != nil {
		return nil, fmt.Errorf("invalid genesis document: %w", err)
	}
	return doc, nil
}

// resolveGenesisTime returns the requested time, or the time of the block the state
// was taken at. Every node of a fork must use the same value to reach the same app hash.
func resolveGenesisTime(ctx sdk.Context, a *app.App, stateHeight int64, requested time.Time) (time.Time, error) {
	info, found := a.StakingKeeper.GetHistoricalInfo(ctx, stateHeight)
	if requested.IsZero() {
		if !found {
			return time.Time{}, fmt.Errorf("the state holds no header for height %d; set the genesis time", stateHeight)
		}
		return info.Header.Time.UTC(), nil
	}
	if found && requested.Before(info.Header.Time) {
		return time.Time{}, fmt.Errorf("genesis time %s is before the forked block's time %s", requested, info.Header.Time)
	}
	return requested.UTC(), nil
}

func fundAccounts(ctx sdk.Context, a *app.App, accounts []Account) error {
	for _, acc := range accounts {
		addr, err := seiAddress(ctx, a, acc.Address)
		if err != nil {
			return fmt.Errorf("fund %s: %w", acc.Address, err)
		}
		if err := a.BankKeeper.MintCoins(ctx, minttypes.ModuleName, acc.Coins); err != nil {
			return fmt.Errorf("fund %s: %w", acc.Address, err)
		}
		if err := a.BankKeeper.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, addr, acc.Coins); err != nil {
			return fmt.Errorf("fund %s: %w", acc.Address, err)
		}
	}
	return nil
}

// seiAddress returns the account that a bech32 or 0x address stands for in the state.
func seiAddress(ctx sdk.Context, a *app.App, address string) (sdk.AccAddress, error) {
	if common.IsHexAddress(address) {
		return a.EvmKeeper.GetSeiAddressOrDefault(ctx, common.HexToAddress(address)), nil
	}
	return sdk.AccAddressFromBech32(address)
}

// takeOverValidators limits the active set to its len(keys) strongest validators and
// gives each a new consensus key. Stake, delegations and commissions stay as they are,
// and the validators that leave the active set start unbonding without being jailed.
func takeOverValidators(ctx sdk.Context, a *app.App, keys []json.RawMessage) error {
	params := a.StakingKeeper.GetParams(ctx)
	params.MaxValidators = uint32(len(keys)) //nolint:gosec // the number of keys is read from a small file
	a.StakingKeeper.SetParams(ctx, params)
	// Tendermint starts from the genesis validators, so the first block must not report
	// removals of validators it never knew. Settling the set here consumes those updates.
	if _, err := a.StakingKeeper.ApplyAndReturnValidatorSetUpdates(ctx); err != nil {
		return fmt.Errorf("apply validator set: %w", err)
	}
	validators := a.StakingKeeper.GetBondedValidatorsByPower(ctx)
	if len(validators) != len(keys) {
		return fmt.Errorf("%d validator keys for %d validators that can be active", len(keys), len(validators))
	}
	for i, v := range validators {
		if err := setConsensusKey(ctx, a, v, keys[i]); err != nil {
			return fmt.Errorf("validator key %d: %w", i, err)
		}
	}
	return nil
}

// setConsensusKey makes a bonded validator sign with key from now on, with a clean
// signing record.
func setConsensusKey(ctx sdk.Context, a *app.App, v stakingtypes.Validator, key json.RawMessage) error {
	var pubKey cryptotypes.PubKey
	if err := a.AppCodec().UnmarshalInterfaceJSON(key, &pubKey); err != nil {
		return err
	}
	consAddr := sdk.GetConsAddress(pubKey)
	if owner, taken := a.StakingKeeper.GetValidatorByConsAddr(ctx, consAddr); taken {
		return fmt.Errorf("already used by validator %s", owner.OperatorAddress)
	}
	packed, err := codectypes.NewAnyWithValue(pubKey)
	if err != nil {
		return err
	}
	v.ConsensusPubkey = packed
	a.StakingKeeper.SetValidator(ctx, v)
	if err := a.StakingKeeper.SetValidatorByConsAddr(ctx, v); err != nil {
		return err
	}
	if err := a.SlashingKeeper.AddPubkey(ctx, pubKey); err != nil {
		return err
	}
	a.SlashingKeeper.AfterValidatorBonded(ctx, consAddr, v.GetOperator())
	return nil
}

func shortenVoting(ctx sdk.Context, a *app.App, period time.Duration) {
	params := a.GovKeeper.GetVotingParams(ctx)
	params.VotingPeriod = period
	params.ExpeditedVotingPeriod = period / 2
	a.GovKeeper.SetVotingParams(ctx, params)
}

// scheduleUpgrade plans the upgrade for the fork's first block and writes the
// upgrade-info.json a binary needs to apply that upgrade's store changes at startup.
func scheduleUpgrade(ctx sdk.Context, a *app.App, name string, height int64) error {
	if err := a.UpgradeKeeper.ScheduleUpgrade(ctx, upgradetypes.Plan{Name: name, Height: height}); err != nil {
		return fmt.Errorf("schedule upgrade %q: %w", name, err)
	}
	if err := a.UpgradeKeeper.DumpUpgradeInfoToDisk(height, name); err != nil {
		return fmt.Errorf("write upgrade info: %w", err)
	}
	return nil
}

func genesisValidators(ctx sdk.Context, a *app.App) ([]tmtypes.GenesisValidator, error) {
	bonded := a.StakingKeeper.GetLastValidators(ctx)
	validators := make([]tmtypes.GenesisValidator, 0, len(bonded))
	for _, v := range bonded {
		sdkKey, err := v.ConsPubKey()
		if err != nil {
			return nil, fmt.Errorf("consensus key of %s: %w", v.OperatorAddress, err)
		}
		key, err := cryptocodec.ToTmPubKeyInterface(sdkKey)
		if err != nil {
			return nil, fmt.Errorf("consensus key of %s: %w", v.OperatorAddress, err)
		}
		validators = append(validators, tmtypes.GenesisValidator{
			Address: key.Address(),
			PubKey:  key,
			Power:   a.StakingKeeper.GetLastValidatorPower(ctx, v.GetOperator()),
			Name:    v.GetMoniker(),
		})
	}
	return validators, nil
}
