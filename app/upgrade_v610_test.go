//go:build upgrade_v610

package app_test

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/sei-protocol/sei-chain/app/retiredauthz"
	"github.com/sei-protocol/sei-chain/precompiles"
	jsonprecompile "github.com/sei-protocol/sei-chain/precompiles/json"
	"github.com/sei-protocol/sei-chain/precompiles/p256"
	"github.com/sei-protocol/sei-chain/precompiles/pointerview"
	putils "github.com/sei-protocol/sei-chain/precompiles/utils"
	"github.com/sei-protocol/sei-chain/sei-cosmos/baseapp"
	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	kmultisig "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/multisig"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/secp256k1"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types/multisig"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	signingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/types/tx/signing"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/signing"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/params"
	paramstypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/params/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/params/types/proposal"
	upgradetypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/upgrade/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmjson "github.com/sei-protocol/sei-chain/sei-tendermint/libs/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
	"github.com/sei-protocol/sei-chain/testutil/processblock"
	"github.com/sei-protocol/sei-chain/upgradetest"
	artifactsutils "github.com/sei-protocol/sei-chain/x/evm/artifacts/utils"
	evmkeeper "github.com/sei-protocol/sei-chain/x/evm/keeper"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

// v6.10 removes the authz module and stores the disabled message type URLs. The
// store loader deletes the authz store at the upgrade height, taking every
// outstanding grant with it, and the handler deletes the authz version-map
// entry. The params 2 to 3 migration stores the disabled message type URLs, the
// params-module parameter that lists the messages a Cosmos transaction may not
// carry, as an empty list. Governance refuses a change to a parameter that is
// not stored, so before v6.10 no proposal can disable a message type. No other
// module version and no other store changes. These tests cover the handler, the
// refusal of every authz message after the upgrade, the stored parameter, a
// proposal that disables MsgSend once v6.10 has run, and the upgrade on a live
// chain that holds a grant.
//
// The handler also sets the leader rule of the validator consensus parameters to
// LeaderRuleValidatorDraws and keeps every other consensus parameter. Consensus
// applies the parameters that a block returns from the next height, so the upgrade
// block itself still uses LeaderRuleSingleDraw. The cross-version test reads the
// rule at the upgrade height and at the height after it.
//
// The handler also activates Sei's Amsterdam subset, and Osaka with it, by
// recording the upgrade block's time as its EVM fork activation time. v6.8
// records none, so the v6.10 binary runs blocks before the upgrade under Prague rules.
// The in-process test requires CLZ and DUPN to be refused before the handler and
// to run after it; the cross-version test runs both opcodes on the same node
// before and after.
//
// The v6.10 binary also retires Sei's P256 precompile at 0x…1011, which Osaka's
// P256VERIFY at 0x…100 replaces. 0x…1011 keeps its ABI and reverts every call,
// and a call without value gets a reason that names 0x…100. The retirement is a
// binary constant too. The cross-version test verifies the same signature at
// both addresses before and after.
//
// The v6.10 binary also retires Sei's JSON precompile at 0x…1003. It keeps its ABI
// and reverts every call, and a call without value gets a reason that tells the
// caller to parse JSON in its own contract. The retirement is a binary constant
// as well. The cross-version test makes the same call to 0x…1003 before and after.
//
// The handler also deletes every pointer to or from a CW20, CW721 or CW1155 contract:
// the registry entries of the ERC20, ERC721 and ERC1155 pointers to CW contracts and of
// the CW wrappers of ERC tokens, and the code IDs the wrappers were instantiated from.
// The v6.10 binary refuses every lookup of such a pointer, so pointerview's
// getCW20Pointer, getCW721Pointer and getCW1155Pointer revert with the retirement
// reason, as does the pointer query for every type but NATIVE. The wasmd precompile
// refuses every delegatecall to execute, which only the pointers to CW contracts make,
// and the delegate_call_evm CosmWasm message, which only the wrappers send, is unknown.
// No CW event produces a synthetic log any longer. The refusals are binary constants.
// The in-process test requires the deletion to leave native pointers in place, and the
// cross-version test makes the same getCW20Pointer call and CW20 wrapper query before
// and after.
//
// The v6.10 binary also refuses to store a multisig public key on an account that
// has none, so a native multisig that has never signed cannot send its first
// transaction, while one whose key is already stored keeps signing. The Solo
// precompile likewise refuses a claim signed by a multisig whose key is not
// stored. The refusal is a binary constant. The cross-version test registers
// a multisig on v6.8 and has it sign again on v6.10, where a second multisig,
// funded on v6.8 but never used, is refused.
//
// The v6.10 binary also refuses a Solo claim that names any asset but a native
// one, so CW20 and CW721 tokens can no longer be claimed. It also stops requiring
// every asset in a MsgClaimSpecific to name a contract address. No handler accepts
// that message, so a Cosmos transaction carrying one with an asset that names no
// contract address now pays its fee and then fails, where v6.8 refuses it before
// the fee. Both changes are binary constants, tested in precompiles/solo and
// x/evm/types rather than here.

const (
	v610UpgradeName       = "v6.10"
	v610TxFee             = 200000
	v610AccountBalance    = 1_000_000_000
	v610KeyringPassword   = "12345678\n"
	v610GrantSpendLimit   = "1000000usei"
	v610PostUpgradeAmount = "6969usei"
	v610MultisigFunding   = "1000000usei"

	// v610RegisteredMultisig and v610UnregisteredMultisig name the multisig keys the
	// cross-version test funds on v6.8. Only the registered one signs there.
	v610RegisteredMultisig   = "v610-registered-multisig"
	v610UnregisteredMultisig = "v610-unregistered-multisig"

	v610SendAuthorizationTypeURL = "/cosmos.bank.v1beta1.SendAuthorization"
	// v610AuthzVersionBefore is the authz consensus version v6.8 records.
	v610AuthzVersionBefore uint64 = 1
	// v610ParamsVersionBefore and v610ParamsVersion are the params consensus
	// versions on either side of the upgrade.
	v610ParamsVersionBefore uint64 = 2
	v610ParamsVersion       uint64 = 3
)

// v610ClzCode returns CLZ(1), 255, as a 32-byte word. CLZ is an Osaka opcode.
var v610ClzCode = []byte{
	0x60, 0x01, // PUSH1 1
	0x1e,                                           // CLZ
	0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3, // MSTORE at 0, RETURN 32 bytes
}

// v610DupnCode returns 42 as a 32-byte word by duplicating the 17th stack item
// with DUPN, a Sei Amsterdam opcode (EIP-8024); immediate 0x80 encodes depth 17.
var v610DupnCode = append(append(
	[]byte{0x60, 0x2a}, // PUSH1 42
	v610PushZeros(16)...),
	0xe6, 0x80, // DUPN 17
	0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3, // MSTORE at 0, RETURN 32 bytes
)

var (
	v610ClzResult  = common.LeftPadBytes([]byte{0xff}, 32)
	v610DupnResult = common.LeftPadBytes([]byte{0x2a}, 32)
)

var (
	// v610SeiP256Address is Sei's P256 precompile, which v6.10 retires.
	v610SeiP256Address = common.HexToAddress(p256.P256VerifyAddress)
	// v610P256VerifyAddress is Osaka's P256VERIFY precompile (EIP-7951).
	v610P256VerifyAddress = common.BytesToAddress([]byte{0x01, 0x00})
	// v610P256Signature is CallP256Verify from go-ethereum's
	// core/vm/testdata/precompiles/p256Verify.json, in P256VERIFY's input layout.
	v610P256Signature = hexutil.MustDecode("0x4cee90eb86eaa050036147a12d49004b6b9c72bd725d39d4785011fe190f0b4da73bd4903f0ce3b639bbbf6e8e80d16931ff4bcf5993d58468e8fb19086e8cac36dbcd03009df8c59286b162af3bd7fcc0450c9aa81be5d10d312af6c66b1d604aebd3099c618202fcfe16ae7770b0c49ab5eadf74b754204a3bb6060e44eff37618b065f9832de4ca6ca971a7a1adc826d0f7c00181a5fb2ddf79ae00b4e10e")
	// v610P256Valid is the word a P256 verifier returns for a valid signature.
	v610P256Valid = common.LeftPadBytes([]byte{1}, 32)
)

// v610SeiP256Call returns the calldata of a verify call to Sei's P256 precompile
// with v610P256Signature, and the response v6.8 returns for it.
func v610SeiP256Call(t *testing.T) (input, verified []byte) {
	t.Helper()
	precompile, err := p256.NewPrecompile(&putils.EmptyKeepers{})
	require.NoError(t, err)
	input, err = precompile.ABI.Pack("verify", v610P256Signature)
	require.NoError(t, err)
	verified, err = precompile.ABI.Methods["verify"].Outputs.Pack(v610P256Valid)
	require.NoError(t, err)
	return input, verified
}

// v610JSONAddress is Sei's JSON precompile, which v6.10 retires.
var v610JSONAddress = common.HexToAddress(jsonprecompile.JSONAddress)

// v610JSONCall returns the calldata of an extractAsBytes call to the JSON
// precompile, and the response v6.8 returns for it.
func v610JSONCall(t *testing.T) (input, extracted []byte) {
	t.Helper()
	precompile, err := jsonprecompile.NewPrecompile(&putils.EmptyKeepers{})
	require.NoError(t, err)
	input, err = precompile.ABI.Pack("extractAsBytes", []byte(`{"key":"value"}`), "key")
	require.NoError(t, err)
	extracted, err = precompile.ABI.Methods["extractAsBytes"].Outputs.Pack([]byte("value"))
	require.NoError(t, err)
	return input, extracted
}

// v610PointerviewAddress is the pointer view precompile, whose CW lookups v6.10 retires.
var v610PointerviewAddress = common.HexToAddress(pointerview.PointerViewAddress)

// v610CWContract is a CW contract address that no pointer is registered for.
var v610CWContract = sdk.AccAddress(common.LeftPadBytes([]byte{0x69}, 32))

// v610ERCContract is an ERC contract address that no CW wrapper is registered for.
var v610ERCContract = common.HexToAddress("0x0000000000000000000000000000000000006969")

// v610CW20WrapperQuery is the CLI query for the CW20 wrapper of v610ERCContract.
var v610CW20WrapperQuery = []string{"q", "evm", "pointer", evmtypes.PointerType_ERC20.String(), v610ERCContract.Hex(), "--output", "json"}

// v610CWPointerLookupCall returns the calldata of a getCW20Pointer call for
// v610CWContract, and the response v6.8 returns for it.
func v610CWPointerLookupCall(t *testing.T) (input, unregistered []byte) {
	t.Helper()
	precompile, err := pointerview.NewPrecompile(&putils.EmptyKeepers{})
	require.NoError(t, err)
	input, err = precompile.ABI.Pack(pointerview.GetCW20Pointer, v610CWContract.String())
	require.NoError(t, err)
	unregistered, err = precompile.ABI.Methods[pointerview.GetCW20Pointer].Outputs.Pack(common.Address{}, uint16(0), false)
	require.NoError(t, err)
	return input, unregistered
}

// v610PushZeros returns n PUSH1 0 instructions.
func v610PushZeros(n int) []byte {
	code := make([]byte, 0, 2*n)
	for range n {
		code = append(code, 0x60, 0x00)
	}
	return code
}

// v610DisabledMsgTypeURLsKey is the params-store key of the disabled message type URLs.
var v610DisabledMsgTypeURLsKey = []byte(paramstypes.ModuleName + "/" + string(paramstypes.ParamStoreKeyDisabledMsgTypeURLs))

// v610ValidatorParamsKey is the params-store key of the validator consensus parameters.
var v610ValidatorParamsKey = []byte(baseapp.Paramspace + "/" + string(baseapp.ParamStoreKeyValidatorParams))

var v610PostUpgradeBankReceiver = sdk.AccAddress{
	0x69, 0x69, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x69,
}

func newV610Chain(t *testing.T) *processblock.App {
	t.Helper()
	t.Setenv("UPGRADE_VERSION_LIST", v610UpgradeName)
	app := processblock.NewTestApp(t)
	processblock.CommonPreset(app)
	app.RegisterUpgradeHandlers()
	return app
}

func applyV610(t *testing.T, app *processblock.App) {
	t.Helper()
	app.UpgradeKeeper.ApplyUpgrade(app.Ctx(), upgradetypes.Plan{
		Name:   v610UpgradeName,
		Height: app.Ctx().BlockHeight(),
	})
}

// applyV610ToCommitStore applies the v6.10 handler against the committed multistore.
func applyV610ToCommitStore(t *testing.T, a *processblock.App) {
	t.Helper()
	// Writes into the deliver context the harness hands back are dropped rather
	// than committed, so the upgrade has to reach the commit multistore directly.
	ctx, write := a.NewUncachedContext(false, a.Ctx().BlockHeader()).CacheContext()
	a.UpgradeKeeper.ApplyUpgrade(ctx, upgradetypes.Plan{
		Name:   v610UpgradeName,
		Height: ctx.BlockHeight(),
	})
	write()
}

// seedV68VersionMap records in the version map what every chain upgrading from
// v6.8 carries: authz and params at their v6.8 consensus versions. Like every
// write through the harness context, it must happen before the chain's first
// block.
func seedV68VersionMap(t *testing.T, a *processblock.App) {
	t.Helper()
	versionMap := a.UpgradeKeeper.GetModuleVersionMap(a.Ctx())
	versionMap[retiredauthz.ModuleName] = v610AuthzVersionBefore
	versionMap[paramstypes.ModuleName] = v610ParamsVersionBefore
	a.UpgradeKeeper.SetModuleVersionMap(a.Ctx(), versionMap)
}

// seedV68Params records the v6.8 version map and removes the disabled message
// type URLs and the leader rule from the params store, which v6.8 does not store.
// Like every write through the harness context, it must happen before the chain's
// first block.
func seedV68Params(t *testing.T, a *processblock.App) {
	t.Helper()
	seedV68VersionMap(t, a)
	a.Ctx().KVStore(a.GetKey(paramstypes.StoreKey)).Delete(v610DisabledMsgTypeURLsKey)
	cp := a.GetConsensusParams(a.Ctx())
	cp.Validator.LeaderRule = 0
	a.StoreConsensusParams(a.Ctx(), cp)
}

// seedV68EVMForks removes the EVM fork activation times genesis records, which v6.8
// does not record. Like every write through the harness context, it must happen
// before the chain's first block.
func seedV68EVMForks(t *testing.T, a *processblock.App) {
	t.Helper()
	for _, evmFork := range evmtypes.RecordedEVMForks {
		a.EvmKeeper.PrefixStore(a.Ctx(), evmtypes.EVMForkActivationTimePrefix).Delete([]byte(evmFork))
	}
}

// seedV68CWPointers writes the registry entries the v6.8 keeper wrote for a CW20
// pointer and a CW20 wrapper, each registered at versions 1 and 2, a CW721 pointer and
// wrapper and a CW1155 pointer and wrapper, and the reverse entries it kept for an
// earlier CW20 pointer and wrapper, which registering the same contracts again at
// version 1 replaced. It stores the wrappers' code IDs and returns the keys. Like every
// write through the harness context, it must happen before the chain's first block.
func seedV68CWPointers(t *testing.T, a *processblock.App) [][]byte {
	t.Helper()
	cw20 := sdk.AccAddress(common.LeftPadBytes([]byte{0x69, 0x20}, 32)).String()
	cw721 := sdk.AccAddress(common.LeftPadBytes([]byte{0x69, 0x07, 0x21}, 32)).String()
	cw1155 := sdk.AccAddress(common.LeftPadBytes([]byte{0x69, 0x11, 0x55}, 32)).String()
	cw20Pointer := common.HexToAddress("0x0000000000000000000000000000000000692020")
	cw721Pointer := common.HexToAddress("0x0000000000000000000000000000000000690721")
	cw1155Pointer := common.HexToAddress("0x0000000000000000000000000000000000691155")
	erc20 := common.HexToAddress("0x000000000000000000000000000000000069e020")
	erc721 := common.HexToAddress("0x000000000000000000000000000000000069e721")
	erc1155 := common.HexToAddress("0x00000000000000000000000000000000069e1155")
	cw20Wrapper := sdk.AccAddress(common.LeftPadBytes([]byte{0x69, 0xc2, 0x00}, 32)).String()
	cw721Wrapper := sdk.AccAddress(common.LeftPadBytes([]byte{0x69, 0xc7, 0x21}, 32)).String()
	cw1155Wrapper := sdk.AccAddress(common.LeftPadBytes([]byte{0x69, 0xc1, 0x55}, 32)).String()
	store := a.Ctx().KVStore(a.GetKey(evmtypes.StoreKey))
	var keys [][]byte
	for _, pointer := range []struct {
		pointeeKey []byte
		pointee    []byte
		pointer    []byte
		version    uint16
	}{
		{evmtypes.PointerERC20CW20Key(cw20), []byte(cw20), cw20Pointer.Bytes(), 1},
		{evmtypes.PointerERC20CW20Key(cw20), []byte(cw20), cw20Pointer.Bytes(), 2},
		{evmtypes.PointerERC721CW721Key(cw721), []byte(cw721), cw721Pointer.Bytes(), 6},
		{evmtypes.PointerERC1155CW1155Key(cw1155), []byte(cw1155), cw1155Pointer.Bytes(), 2},
		{evmtypes.PointerCW20ERC20Key(erc20), erc20.Bytes(), []byte(cw20Wrapper), 1},
		{evmtypes.PointerCW20ERC20Key(erc20), erc20.Bytes(), []byte(cw20Wrapper), 2},
		{evmtypes.PointerCW721ERC721Key(erc721), erc721.Bytes(), []byte(cw721Wrapper), 6},
		{evmtypes.PointerCW1155ERC1155Key(erc1155), erc1155.Bytes(), []byte(cw1155Wrapper), 1},
	} {
		version := artifactsutils.GetVersionBz(pointer.version)
		forward := append(slices.Clone(pointer.pointeeKey), version...)
		reverse := append(evmtypes.PointerReverseRegistryKey(common.BytesToAddress(pointer.pointer)), version...)
		store.Set(forward, pointer.pointer)
		store.Set(reverse, pointer.pointee)
		keys = append(keys, forward, reverse)
	}
	replacedCW20Pointer := common.HexToAddress("0x0000000000000000000000000000000000692019")
	replacedCW20Wrapper := sdk.AccAddress(common.LeftPadBytes([]byte{0x69, 0xc2, 0x01}, 32)).String()
	for _, replaced := range []struct {
		pointer []byte
		pointee []byte
	}{
		{replacedCW20Pointer.Bytes(), []byte(cw20)},
		{[]byte(replacedCW20Wrapper), erc20.Bytes()},
	} {
		reverse := append(evmtypes.PointerReverseRegistryKey(common.BytesToAddress(replaced.pointer)), artifactsutils.GetVersionBz(1)...)
		store.Set(reverse, replaced.pointee)
		keys = append(keys, reverse)
	}
	for _, wrapper := range []struct {
		pointeePrefix []byte
		version       uint16
		codeID        uint64
	}{
		{evmtypes.PointerCW20ERC20Prefix, 2, 5052},
		{evmtypes.PointerCW721ERC721Prefix, 6, 5053},
		{evmtypes.PointerCW1155ERC1155Prefix, 1, 5346},
	} {
		key := append(append(slices.Clone(evmtypes.PointerCWCodePrefix), wrapper.pointeePrefix...), artifactsutils.GetVersionBz(wrapper.version)...)
		store.Set(key, binary.BigEndian.AppendUint64(nil, wrapper.codeID))
		keys = append(keys, key)
	}
	return keys
}

func v610StoreEntries(t *testing.T, store sdk.KVStore) map[string][]byte {
	t.Helper()
	iterator := store.Iterator(nil, nil)
	defer func() { require.NoError(t, iterator.Close()) }()
	entries := map[string][]byte{}
	for ; iterator.Valid(); iterator.Next() {
		entries[string(iterator.Key())] = append([]byte(nil), iterator.Value()...)
	}
	return entries
}

// v610EVMStoreEntries returns the entries of the EVM store other than the EVM fork
// activation times, which the v6.10 handler records.
func v610EVMStoreEntries(t *testing.T, store sdk.KVStore) map[string][]byte {
	t.Helper()
	entries := v610StoreEntries(t, store)
	for key := range entries {
		if strings.HasPrefix(key, string(evmtypes.EVMForkActivationTimePrefix)) {
			delete(entries, key)
		}
	}
	return entries
}

func TestV610UnupgradedBinaryHaltsAtPlanHeight(t *testing.T) {
	t.Setenv("UPGRADE_VERSION_LIST", "v6.8")
	a := processblock.NewTestApp(t)
	processblock.CommonPreset(a)
	a.RegisterUpgradeHandlers()
	require.False(t, a.UpgradeKeeper.HasHandler(v610UpgradeName))
	require.NoError(t, a.UpgradeKeeper.ScheduleUpgrade(a.Ctx(), upgradetypes.Plan{
		Name: v610UpgradeName, Height: 3,
	}))
	a.RunBlock(nil)
	a.RunBlock(nil)
	require.Panics(t, func() { a.RunBlock(nil) })
}

// TestV610RunsOsakaAndSeiAmsterdamOpcodes requires the v6.10 binary to refuse CLZ
// and DUPN on a v6.8 chain before the upgrade, as v6.8 does, and to run them
// from the upgrade block on.
func TestV610RunsOsakaAndSeiAmsterdamOpcodes(t *testing.T) {
	a := newV610Chain(t)
	seedV68EVMForks(t, a)
	clz := common.HexToAddress("0x00000000000000000000000000000000006969c1")
	dupn := common.HexToAddress("0x00000000000000000000000000000000006969d1")
	a.EvmKeeper.SetCode(a.Ctx(), clz, v610ClzCode)
	a.EvmKeeper.SetCode(a.Ctx(), dupn, v610DupnCode)
	a.RunBlock([]signing.Tx{})
	caller := a.NewAccount()
	opcodes := map[string]struct {
		addr   common.Address
		result []byte
	}{
		"CLZ":  {clz, v610ClzResult},
		"DUPN": {dupn, v610DupnResult},
	}
	// An undefined opcode consumes the whole gas limit, which the keeper
	// reports by panicking out of gas.
	call := func(addr common.Address) (ret []byte, err error) {
		ctx := a.Ctx().WithGasMeter(sdk.NewGasMeter(10_000_000, 1, 1))
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%v", r)
			}
		}()
		return a.EvmKeeper.StaticCallEVM(ctx, caller, &addr, nil)
	}

	for name, want := range opcodes {
		_, err := call(want.addr)
		require.Error(t, err, "the v6.10 binary runs %s before the upgrade", name)
	}

	upgradeTime := a.Ctx().BlockTime().Unix()
	applyV610ToCommitStore(t, a)
	a.RunBlock([]signing.Tx{})
	for _, evmFork := range evmtypes.RecordedEVMForks {
		require.Equal(t, upgradeTime, a.EvmKeeper.GetEVMForkActivationTime(a.Ctx(), evmFork), evmFork)
	}
	for name, want := range opcodes {
		t.Run(name, func(t *testing.T) {
			ret, err := call(want.addr)
			require.NoError(t, err, "v6.10 does not run %s", name)
			require.Equal(t, want.result, ret)
		})
	}
}

// TestV610RetiresTheP256Precompile calls Sei's P256 precompile and Osaka's
// P256VERIFY with the same valid signature on the v6.10 binary after the upgrade.
func TestV610RetiresTheP256Precompile(t *testing.T) {
	a := newV610Chain(t)
	// The harness builds the app without Sei's custom precompiles.
	a.EvmKeeper.SetCustomPrecompiles(precompiles.GetCustomPrecompiles(a.GetPrecompileKeepers()))
	a.RunBlock([]signing.Tx{})
	applyV610ToCommitStore(t, a)
	a.RunBlock([]signing.Tx{})

	caller := a.NewAccount()
	ctx := a.Ctx().WithGasMeter(sdk.NewGasMeter(10_000_000, 1, 1))
	input, _ := v610SeiP256Call(t)
	_, err := a.EvmKeeper.StaticCallEVM(ctx, caller, &v610SeiP256Address, input)
	require.ErrorIs(t, err, vm.ErrExecutionReverted, "v6.10 still runs the P256 precompile at 0x…1011")
	ret, err := a.EvmKeeper.StaticCallEVM(ctx, caller, &v610P256VerifyAddress, v610P256Signature)
	require.NoError(t, err)
	require.Equal(t, v610P256Valid, ret, "v6.10 does not verify the signature at 0x…100")
}

// TestV610RetiresTheJSONPrecompile calls Sei's JSON precompile with a document it
// parsed on the v6.10 binary after the upgrade.
func TestV610RetiresTheJSONPrecompile(t *testing.T) {
	a := newV610Chain(t)
	// The harness builds the app without Sei's custom precompiles.
	a.EvmKeeper.SetCustomPrecompiles(precompiles.GetCustomPrecompiles(a.GetPrecompileKeepers()))
	a.RunBlock([]signing.Tx{})
	applyV610ToCommitStore(t, a)
	a.RunBlock([]signing.Tx{})

	caller := a.NewAccount()
	ctx := a.Ctx().WithGasMeter(sdk.NewGasMeter(10_000_000, 1, 1))
	input, _ := v610JSONCall(t)
	_, err := a.EvmKeeper.StaticCallEVM(ctx, caller, &v610JSONAddress, input)
	require.ErrorIs(t, err, vm.ErrExecutionReverted, "v6.10 still runs the JSON precompile at 0x…1003")
}

// TestV610DeletesTheCWPointers applies v6.10 to an EVM store that holds pointers to and
// from a CW20, a CW721 and a CW1155 contract next to a native pointer, and requires the
// CW pointers' registry entries, the reverse entries replaced CW20 pointers left behind
// and the wrappers' code IDs to be gone, and every other entry, apart from the EVM fork
// activation times, to be unchanged.
func TestV610DeletesTheCWPointers(t *testing.T) {
	a := newV610Chain(t)
	cwPointerKeys := seedV68CWPointers(t, a)
	nativePointer := common.HexToAddress("0x0000000000000000000000000000000000006902")
	require.NoError(t, a.EvmKeeper.SetERC20NativePointer(a.Ctx(), "uv610", nativePointer))
	store := a.Ctx().KVStore(a.GetKey(evmtypes.StoreKey))
	want := v610EVMStoreEntries(t, store)
	for _, key := range cwPointerKeys {
		require.Contains(t, want, string(key))
		delete(want, string(key))
	}

	applyV610(t, a)

	require.Equal(t, want, v610EVMStoreEntries(t, store),
		"v6.10 changed the EVM store beyond deleting the CW pointers and recording the EVM fork activation times")
	pointer, _, exists := a.EvmKeeper.GetERC20NativePointer(a.Ctx(), "uv610")
	require.True(t, exists, "v6.10 deleted the native pointer")
	require.Equal(t, nativePointer, pointer)
}

// TestV610RetiresTheCWPointerLookups looks up the CW20 pointer of a CW contract through
// pointerview and through the pointer query, and the CW20 wrapper of an ERC contract
// through the pointer query, on the v6.10 binary after the upgrade.
func TestV610RetiresTheCWPointerLookups(t *testing.T) {
	a := newV610Chain(t)
	// The harness builds the app without Sei's custom precompiles.
	a.EvmKeeper.SetCustomPrecompiles(precompiles.GetCustomPrecompiles(a.GetPrecompileKeepers()))
	a.RunBlock([]signing.Tx{})
	applyV610ToCommitStore(t, a)
	a.RunBlock([]signing.Tx{})

	caller := a.NewAccount()
	ctx := a.Ctx().WithGasMeter(sdk.NewGasMeter(10_000_000, 1, 1))
	input, _ := v610CWPointerLookupCall(t)
	_, err := a.EvmKeeper.StaticCallEVM(ctx, caller, &v610PointerviewAddress, input)
	require.ErrorIs(t, err, vm.ErrExecutionReverted, "v6.10 still serves CW pointer lookups at 0x…100A")
	for _, lookup := range []*evmtypes.QueryPointerRequest{
		{PointerType: evmtypes.PointerType_CW20, Pointee: v610CWContract.String()},
		{PointerType: evmtypes.PointerType_ERC20, Pointee: v610ERCContract.Hex()},
	} {
		_, err = evmkeeper.NewQuerier(&a.EvmKeeper).Pointer(sdk.WrapSDKContext(ctx), lookup)
		require.ErrorIs(t, err, evmtypes.ErrCWPointerRetired, "v6.10 still serves the %s pointer query", lookup.PointerType)
	}
}

// TestV610ChangesOnlyTheAuthzAndParamsModuleVersions applies v6.10 to the version
// map of a v6.8 chain and requires the authz entry to be gone, params to move to
// consensus version 3, and every other module to keep its version.
func TestV610ChangesOnlyTheAuthzAndParamsModuleVersions(t *testing.T) {
	a := newV610Chain(t)
	seedV68VersionMap(t, a)
	a.RunBlock([]signing.Tx{})
	versionsBefore := a.UpgradeKeeper.GetModuleVersionMap(a.Ctx())
	require.Equal(t, v610AuthzVersionBefore, versionsBefore[retiredauthz.ModuleName])
	require.Equal(t, v610ParamsVersionBefore, versionsBefore[paramstypes.ModuleName])

	applyV610ToCommitStore(t, a)
	a.RunBlock([]signing.Tx{})

	versionsAfter := a.UpgradeKeeper.GetModuleVersionMap(a.Ctx())
	require.NotContains(t, versionsAfter, retiredauthz.ModuleName)
	require.Equal(t, v610ParamsVersion, versionsAfter[paramstypes.ModuleName])
	delete(versionsBefore, retiredauthz.ModuleName)
	delete(versionsBefore, paramstypes.ModuleName)
	delete(versionsAfter, paramstypes.ModuleName)
	require.Equal(t, versionsBefore, versionsAfter,
		"v6.10 changed a module version other than removing authz and moving params")
	name, _ := a.UpgradeKeeper.GetLastCompletedUpgrade(a.Ctx())
	require.Equal(t, v610UpgradeName, name)
}

// TestV610RejectsAuthzTxsWithoutCharging delivers and checks a signed
// transaction of every authz message after v6.10. Each decodes as its retired
// type, which fails validation, so it is refused before any fee is taken.
func TestV610RejectsAuthzTxsWithoutCharging(t *testing.T) {
	a := newV610Chain(t)
	signer := a.NewSignableAccount("v610/authz-signer")
	a.FundAccount(signer, v610AccountBalance)
	counterparty := a.NewAccount()
	a.RunBlock([]signing.Tx{})
	applyV610ToCommitStore(t, a)
	a.RunBlock([]signing.Tx{})

	sendTypeURL := sdk.MsgTypeURL(&banktypes.MsgSend{})
	authorization, err := codectypes.NewAnyWithValue(&retiredauthz.GenericAuthorization{Msg: sendTypeURL})
	require.NoError(t, err)
	send, err := codectypes.NewAnyWithValue(&banktypes.MsgSend{
		FromAddress: counterparty.String(),
		ToAddress:   signer.String(),
		Amount:      sdk.NewCoins(sdk.NewInt64Coin("usei", 1)),
	})
	require.NoError(t, err)
	retired := []struct {
		name string
		msg  sdk.Msg
	}{
		{"grant", &retiredauthz.MsgGrant{
			Granter: signer.String(),
			Grantee: counterparty.String(),
			Grant:   retiredauthz.Grant{Authorization: authorization, Expiration: a.Ctx().BlockTime().Add(time.Hour)},
		}},
		{"exec", &retiredauthz.MsgExec{Grantee: signer.String(), Msgs: []*codectypes.Any{send}}},
		{"revoke", &retiredauthz.MsgRevoke{Granter: signer.String(), Grantee: counterparty.String(), MsgTypeUrl: sendTypeURL}},
	}
	for _, retired := range retired {
		t.Run(retired.name, func(t *testing.T) {
			tx := a.Sign(signer, v610TxFee, retired.msg)
			balanceBefore := a.BankKeeper.GetBalance(a.Ctx(), signer, "usei")

			results := a.RunBlockDetailed([]signing.Tx{tx})
			require.Len(t, results, 1)
			require.Equal(t, retiredauthz.ErrDeprecated.ABCICode(), results[0].Code, results[0].Log)
			require.Equal(t, retiredauthz.ErrDeprecated.Codespace(), results[0].Codespace)
			require.Equal(t, balanceBefore, a.BankKeeper.GetBalance(a.Ctx(), signer, "usei"),
				"the refused authz message was charged a fee")

			txBytes, err := processblock.TxConfig.TxEncoder()(tx)
			require.NoError(t, err)
			check := a.CheckTx(t.Context(), &abci.RequestCheckTxV2{Tx: txBytes})
			require.Equal(t, retiredauthz.ErrDeprecated.ABCICode(), check.Code, check.Log)
			require.Equal(t, retiredauthz.ErrDeprecated.Codespace(), check.Codespace)
		})
	}
}

// TestV610StoresTheDisabledMsgTypeURLs requires v6.10 to store the disabled
// message type URLs as an empty list in a params store that lacks them, as v6.8
// left it, and to change nothing else in the params store but the leader rule.
func TestV610StoresTheDisabledMsgTypeURLs(t *testing.T) {
	a := newV610Chain(t)
	seedV68Params(t, a)
	store := a.Ctx().KVStore(a.GetKey(paramstypes.StoreKey))
	want := v610StoreEntries(t, store)
	want[string(v610DisabledMsgTypeURLsKey)] = []byte("[]")
	want[string(v610ValidatorParamsKey)] = []byte(`{"pub_key_types":["ed25519"],"leader_rule":1}`)

	applyV610(t, a)

	require.Equal(t, want, v610StoreEntries(t, store),
		"v6.10 changed the params store beyond storing the disabled message type URLs and the leader rule")
	require.Empty(t, a.ParamsKeeper.GetDisabledMsgTypeURLs(a.Ctx()))
}

// TestV610SetsTheLeaderRule requires v6.10 to set the leader rule and to keep
// every other consensus parameter.
func TestV610SetsTheLeaderRule(t *testing.T) {
	a := newV610Chain(t)
	seedV68Params(t, a)
	want := a.GetConsensusParams(a.Ctx())
	require.Equal(t, uint32(tmtypes.LeaderRuleSingleDraw), want.Validator.LeaderRule)

	applyV610(t, a)

	want.Validator.LeaderRule = uint32(tmtypes.LeaderRuleValidatorDraws)
	require.Equal(t, want, a.GetConsensusParams(a.Ctx()))
}

// TestV610LetsGovernanceDisableMessageTypes submits a parameter change proposal
// that disables MsgSend before and after v6.10, executes the one governance
// accepts, and delivers a bank send.
func TestV610LetsGovernanceDisableMessageTypes(t *testing.T) {
	a := newV610Chain(t)
	seedV68Params(t, a)
	sender := a.NewSignableAccount("v610/sender")
	a.FundAccount(sender, v610AccountBalance)
	msgSend := sdk.MsgTypeURL(&banktypes.MsgSend{})
	disableMsgSend := proposal.NewParameterChangeProposal("Disable MsgSend", "Bank sends move to EVM transfers",
		[]proposal.ParamChange{proposal.NewParamChange(
			paramstypes.ModuleName, string(paramstypes.ParamStoreKeyDisabledMsgTypeURLs), fmt.Sprintf("[%q]", msgSend),
		)}, false)
	_, err := a.GovKeeper.SubmitProposal(a.Ctx(), disableMsgSend)
	require.ErrorContains(t, err, "not found in subspace params")

	applyV610(t, a)
	_, err = a.GovKeeper.SubmitProposal(a.Ctx(), disableMsgSend)
	require.NoError(t, err)
	require.NoError(t, params.NewParamChangeProposalHandler(a.ParamsKeeper)(a.Ctx(), disableMsgSend))
	require.Equal(t, []string{msgSend}, a.ParamsKeeper.GetDisabledMsgTypeURLs(a.Ctx()))

	results := a.RunBlockDetailed([]signing.Tx{
		a.Sign(sender, v610TxFee, banktypes.NewMsgSend(sender, a.NewAccount(), sdk.NewCoins(sdk.NewInt64Coin("usei", 1)))),
	})
	require.Len(t, results, 1)
	require.Equal(t, sdkerrors.ErrMsgTypeDisabled.ABCICode(), results[0].Code, results[0].Log)
	require.Equal(t, sdkerrors.RootCodespace, results[0].Codespace)
}

// TestV610RefusesNewMultisigKeys delivers, after v6.10, the first transaction of a
// funded multisig, which is refused without a fee and leaves the account without
// a key, alongside a send from a multisig whose key was stored before the
// upgrade, which succeeds. CheckTx refuses the first transaction as well.
func TestV610RefusesNewMultisigKeys(t *testing.T) {
	a := newV610Chain(t)
	registered, unregistered := newV610Multisig(), newV610Multisig()
	a.FundAccount(registered.address(), v610AccountBalance)
	a.FundAccount(unregistered.address(), v610AccountBalance)
	// The registered multisig's first transaction on v6.8 stored its key.
	account := a.AccountKeeper.GetAccount(a.Ctx(), registered.address())
	require.NoError(t, account.SetPubKey(registered.pubKey))
	a.AccountKeeper.SetAccount(a.Ctx(), account)
	receiver := a.NewAccount()
	a.RunBlock([]signing.Tx{})
	applyV610ToCommitStore(t, a)
	a.RunBlock([]signing.Tx{})

	oneUsei := sdk.NewCoins(sdk.NewInt64Coin("usei", 1))
	refused := unregistered.sign(t, a, banktypes.NewMsgSend(unregistered.address(), receiver, oneUsei))
	balanceBefore := a.BankKeeper.GetBalance(a.Ctx(), unregistered.address(), "usei")
	results := a.RunBlockDetailed([]signing.Tx{
		refused,
		registered.sign(t, a, banktypes.NewMsgSend(registered.address(), receiver, oneUsei)),
	})
	require.Len(t, results, 2)
	require.Equal(t, sdkerrors.ErrNewMultisigDisabled.ABCICode(), results[0].Code, results[0].Log)
	require.Equal(t, sdkerrors.RootCodespace, results[0].Codespace)
	require.Equal(t, balanceBefore, a.BankKeeper.GetBalance(a.Ctx(), unregistered.address(), "usei"),
		"the refused multisig was charged a fee")
	require.Nil(t, a.AccountKeeper.GetAccount(a.Ctx(), unregistered.address()).GetPubKey())
	require.Zero(t, results[1].Code, results[1].Log)
	require.Equal(t, sdk.OneInt(), a.BankKeeper.GetBalance(a.Ctx(), receiver, "usei").Amount,
		"the registered multisig's send did not reach the receiver")

	txBytes, err := processblock.TxConfig.TxEncoder()(refused)
	require.NoError(t, err)
	check := a.CheckTx(t.Context(), &abci.RequestCheckTxV2{Tx: txBytes})
	require.Equal(t, sdkerrors.ErrNewMultisigDisabled.ABCICode(), check.Code, check.Log)
	require.Equal(t, sdkerrors.RootCodespace, check.Codespace)
}

// v610Multisig is a native 2-of-3 multisig and the keys of its members.
type v610Multisig struct {
	members []cryptotypes.PrivKey
	pubKey  *kmultisig.LegacyAminoPubKey
}

func newV610Multisig() v610Multisig {
	members := []cryptotypes.PrivKey{secp256k1.GenPrivKey(), secp256k1.GenPrivKey(), secp256k1.GenPrivKey()}
	pubKeys := make([]cryptotypes.PubKey, len(members))
	for i, member := range members {
		pubKeys[i] = member.PubKey()
	}
	return v610Multisig{members: members, pubKey: kmultisig.NewLegacyAminoPubKey(2, pubKeys)}
}

func (m v610Multisig) address() sdk.AccAddress {
	return sdk.AccAddress(m.pubKey.Address())
}

// sign returns a transaction carrying msgs that two members of m sign at the
// account's current sequence.
func (m v610Multisig) sign(t *testing.T, a *processblock.App, msgs ...sdk.Msg) signing.Tx {
	t.Helper()
	account := a.AccountKeeper.GetAccount(a.Ctx(), m.address())
	builder := processblock.TxConfig.NewTxBuilder()
	require.NoError(t, builder.SetMsgs(msgs...))
	builder.SetGasLimit(1_000_000)
	builder.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin("usei", v610TxFee)))
	// Amino JSON sign bytes leave out the signer infos, which change as each
	// member's signature is added.
	mode := signingtypes.SignMode_SIGN_MODE_LEGACY_AMINO_JSON
	signBytes, err := processblock.TxConfig.SignModeHandler().GetSignBytes(mode, signing.SignerData{
		ChainID:       a.ChainID,
		AccountNumber: account.GetAccountNumber(),
		Sequence:      account.GetSequence(),
	}, builder.GetTx())
	require.NoError(t, err)
	signatures := multisig.NewMultisig(len(m.members))
	for _, member := range m.members[:2] {
		signature, err := member.Sign(signBytes)
		require.NoError(t, err)
		require.NoError(t, multisig.AddSignatureFromPubKey(signatures,
			&signingtypes.SingleSignatureData{SignMode: mode, Signature: signature}, member.PubKey(), m.pubKey.GetPubKeys()))
	}
	require.NoError(t, builder.SetSignatures(signingtypes.SignatureV2{
		PubKey:   m.pubKey,
		Data:     signatures,
		Sequence: account.GetSequence(),
	}))
	return builder.GetTx()
}

// TestV610CrossVersion runs v6.8 validators into the v6.10 upgrade with a send
// authorization granted on chain and two funded multisigs, one of which has
// signed, and verifies the same chain after they restart on v6.10.
func TestV610CrossVersion(t *testing.T) {
	upgradetest.RunCrossVersion(t, seedV68State, verifyV610State)
}

// seedV68State records the v6.8 version map, which carries authz and params at
// consensus version 2, requires v6.8 not to store the disabled message type
// URLs or a leader rule, requires v6.8 to refuse CLZ and DUPN, to verify a P256
// signature at 0x…1011, to serve nothing at 0x…100, to parse a JSON document at
// 0x…1003, to report a CW contract without a CW20 pointer at 0x…100A and an ERC
// contract without a CW20 wrapper to the pointer query, has the admin account grant
// node_admin a send authorization that v6.8 serves, funds the registered and
// unregistered multisigs, and has the registered one send its first transaction,
// which stores its key.
func seedV68State(t *testing.T, chain *upgradetest.CrossVersion) {
	require.Equal(t, v610UpgradeName, chain.UpgradeName(t))

	versions := v610ModuleVersions(t, chain)
	require.Equal(t, v610AuthzVersionBefore, versions[retiredauthz.ModuleName],
		"v6.8 module version map does not carry authz")
	require.Equal(t, v610ParamsVersionBefore, versions[paramstypes.ModuleName])
	require.Empty(t, chain.QueryStore(t, paramstypes.StoreKey, v610DisabledMsgTypeURLsKey),
		"v6.8 already stores the disabled message type URLs")
	require.NotContains(t, string(chain.QueryStore(t, paramstypes.StoreKey, v610ValidatorParamsKey)), "leader_rule",
		"v6.8 already stores a leader rule")
	chain.Record(t, "module_versions", versions)

	for name, code := range map[string][]byte{"CLZ": v610ClzCode, "DUPN": v610DupnCode} {
		_, callErr := v610EthCall(t, chain, nil, code)
		require.Contains(t, callErr, "invalid opcode", "v6.8 runs %s", name)
	}

	seiP256Input, seiP256Verified := v610SeiP256Call(t)
	result, callErr := v610EthCall(t, chain, &v610SeiP256Address, seiP256Input)
	require.Empty(t, callErr, "v6.8 refuses the P256 precompile call")
	require.Equal(t, seiP256Verified, result, "v6.8 does not verify the signature at 0x…1011")
	result, callErr = v610EthCall(t, chain, &v610P256VerifyAddress, v610P256Signature)
	require.Empty(t, callErr, "v6.8 refuses the P256VERIFY call")
	require.Empty(t, result, "v6.8 already serves P256VERIFY at 0x…100")

	jsonInput, jsonExtracted := v610JSONCall(t)
	result, callErr = v610EthCall(t, chain, &v610JSONAddress, jsonInput)
	require.Empty(t, callErr, "v6.8 refuses the JSON precompile call")
	require.Equal(t, jsonExtracted, result, "v6.8 does not parse the document at 0x…1003")

	cwLookupInput, cwLookupUnregistered := v610CWPointerLookupCall(t)
	result, callErr = v610EthCall(t, chain, &v610PointerviewAddress, cwLookupInput)
	require.Empty(t, callErr, "v6.8 refuses the CW20 pointer lookup")
	require.Equal(t, cwLookupUnregistered, result, "v6.8 does not report the CW contract as having no CW20 pointer")

	wrapperLookup := chain.MustSeid(t, "", v610CW20WrapperQuery...)
	var wrapper struct {
		Exists bool `json:"exists"`
	}
	require.NoError(t, json.Unmarshal([]byte(wrapperLookup), &wrapper), wrapperLookup)
	require.False(t, wrapper.Exists, "v6.8 reports a CW20 wrapper for an ERC contract without one")

	granter := chain.KeyAddress(t, "sei-node-0", "admin")
	grantee := chain.KeyAddress(t, "sei-node-0", "node_admin")
	chain.Record(t, "authz_granter", granter)
	chain.Record(t, "authz_grantee", grantee)
	chain.RequireDeliverTxSuccess(t, "v6.8 authz grant", chain.Seid(v610KeyringPassword,
		"tx", "authz", "grant", grantee, "send",
		"--spend-limit", v610GrantSpendLimit,
		"--from", "admin",
		"--chain-id", "sei",
		"--fees", "200000usei",
		"--gas", "2000000",
		"--broadcast-mode", "sync",
		"--yes",
		"--output", "json",
	))
	grants := chain.MustSeid(t, "", "q", "authz", "grants", granter, grantee, "--output", "json")
	chain.WriteDiagnostic(t, "v68-authz-grants.json", []byte(grants))
	require.Contains(t, grants, v610SendAuthorizationTypeURL, "v6.8 does not serve the send authorization")

	for _, name := range []string{v610RegisteredMultisig, v610UnregisteredMultisig} {
		address := v610AddMultisigKey(t, chain, name)
		chain.RequireDeliverTxSuccess(t, "v6.8 fund "+name, chain.Seid(v610KeyringPassword,
			"tx", "bank", "send", "admin", address, v610MultisigFunding,
			"--from", "admin",
			"--chain-id", "sei",
			"--fees", "200000usei",
			"--gas", "2000000",
			"--broadcast-mode", "sync",
			"--yes",
			"--output", "json",
		))
	}
	chain.RequireDeliverTxSuccess(t, "v6.8 registered multisig send", v610MultisigSend(t, chain, v610RegisteredMultisig))
}

// verifyV610State requires the upgrade to have applied at the planned height on
// every validator, the authz version-map entry, store, and query command to be
// gone, params to be at consensus version 3 with nothing else in the version map
// changed, the disabled message type URLs to be stored as an empty list, the leader
// rule to change at the height after the upgrade, CLZ and DUPN to run, 0x…1011 to
// revert the P256 signature with the retirement reason while 0x…100 verifies it,
// 0x…1003 to revert the JSON call and 0x…100A the CW20 pointer lookup with their
// retirement reasons, the pointer query to refuse the CW20 wrapper lookup with the
// same reason as 0x…100A, a bank send to succeed, the registered multisig to send
// again, and CheckTx to refuse the unregistered multisig's first transaction.
func verifyV610State(t *testing.T, chain *upgradetest.CrossVersion) {
	require.Equal(t, v610UpgradeName, chain.UpgradeName(t))

	appliedHeight := v610AppliedHeight(t, chain)
	require.Equal(t, chain.TargetHeight(t), appliedHeight)
	chain.Record(t, "applied_height", appliedHeight)
	// A header carries the application hash of the state its parent produced, so
	// the upgrade block's own result appears one height above the applied height.
	chain.RequireBlockAgreement(t, appliedHeight, appliedHeight+1, appliedHeight+2, appliedHeight+3)

	var before map[string]uint64
	chain.Replay(t, "module_versions", &before)
	want := make(map[string]uint64, len(before))
	for name, version := range before {
		want[name] = version
	}
	delete(want, retiredauthz.ModuleName)
	want[paramstypes.ModuleName] = v610ParamsVersion
	after := v610ModuleVersions(t, chain)
	chain.Record(t, "module_versions_after", after)
	require.Equal(t, want, after,
		"v6.10 changed the version map beyond removing authz and moving params to %d", v610ParamsVersion)
	require.Empty(t, chain.QueryStore(t, upgradetypes.StoreKey, v610ModuleVersionKey(retiredauthz.ModuleName)),
		"v6.10 upgrade store still carries the authz version-map entry")
	require.Equal(t, []byte("[]"), chain.QueryStore(t, paramstypes.StoreKey, v610DisabledMsgTypeURLsKey),
		"v6.10 did not store the disabled message type URLs as an empty list")
	require.Equal(t, tmtypes.LeaderRuleSingleDraw, v610LeaderRule(t, chain, appliedHeight),
		"v6.10 changed the leader rule of the upgrade height")
	require.Equal(t, tmtypes.LeaderRuleValidatorDraws, v610LeaderRule(t, chain, appliedHeight+1),
		"v6.10 did not change the leader rule from the height after the upgrade")

	var granter, grantee string
	chain.Replay(t, "authz_granter", &granter)
	chain.Replay(t, "authz_grantee", &grantee)
	grantsQuery := chain.Seid("", "q", "authz", "grants", granter, grantee, "--output", "json")
	chain.WriteDiagnostic(t, "v610-authz-grants.stdout", []byte(grantsQuery.Stdout))
	chain.WriteDiagnostic(t, "v610-authz-grants.stderr", []byte(grantsQuery.Stderr))
	require.Error(t, grantsQuery.Err, "v6.10 still serves the authz query command")
	require.Contains(t, grantsQuery.Combined(), `unknown command "authz"`)
	authzStore := chain.Binary("", "curl", "-s",
		"http://127.0.0.1:26657/abci_query?path=%2Fstore%2F"+retiredauthz.ModuleName+"%2Fkey")
	require.Contains(t, authzStore.Combined(), "no such store: "+retiredauthz.ModuleName)

	for name, want := range map[string]struct{ code, result []byte }{
		"CLZ":  {v610ClzCode, v610ClzResult},
		"DUPN": {v610DupnCode, v610DupnResult},
	} {
		result, callErr := v610EthCall(t, chain, nil, want.code)
		require.Empty(t, callErr, "v6.10 does not run %s", name)
		require.Equal(t, want.result, result, "%s result", name)
	}

	seiP256Input, _ := v610SeiP256Call(t)
	_, callErr := v610EthCall(t, chain, &v610SeiP256Address, seiP256Input)
	require.Contains(t, callErr, p256.ErrP256PrecompileRetired.Error(), "v6.10 still runs the P256 precompile at 0x…1011")
	p256Result, callErr := v610EthCall(t, chain, &v610P256VerifyAddress, v610P256Signature)
	require.Empty(t, callErr, "v6.10 refuses the P256VERIFY call")
	require.Equal(t, v610P256Valid, p256Result, "v6.10 does not verify the signature at 0x…100")

	jsonInput, _ := v610JSONCall(t)
	_, callErr = v610EthCall(t, chain, &v610JSONAddress, jsonInput)
	require.Contains(t, callErr, jsonprecompile.ErrJSONPrecompileRetired.Error(), "v6.10 still runs the JSON precompile at 0x…1003")

	cwLookupInput, _ := v610CWPointerLookupCall(t)
	_, callErr = v610EthCall(t, chain, &v610PointerviewAddress, cwLookupInput)
	require.Contains(t, callErr, evmtypes.ErrCWPointerRetired.Error(), "v6.10 still serves CW pointer lookups at 0x…100A")

	wrapperLookup := chain.Seid("", v610CW20WrapperQuery...)
	chain.WriteDiagnostic(t, "v610-cw20-wrapper-query.stdout", []byte(wrapperLookup.Stdout))
	chain.WriteDiagnostic(t, "v610-cw20-wrapper-query.stderr", []byte(wrapperLookup.Stderr))
	require.Error(t, wrapperLookup.Err, "v6.10 still serves the CW20 wrapper query")
	require.Contains(t, wrapperLookup.Combined(), evmtypes.ErrCWPointerRetired.Error())

	receiverBefore := v610UseiBalance(t, chain, v610PostUpgradeBankReceiver.String())
	chain.RequireDeliverTxSuccess(t, "v6.10 bank send", chain.Seid(v610KeyringPassword,
		"tx", "bank", "send", "admin", v610PostUpgradeBankReceiver.String(), v610PostUpgradeAmount,
		"--from", "admin",
		"--chain-id", "sei",
		"--fees", "200000usei",
		"--gas", "2000000",
		"--broadcast-mode", "sync",
		"--yes",
		"--output", "json",
	))
	sent, err := sdk.ParseCoinNormalized(v610PostUpgradeAmount)
	require.NoError(t, err)
	require.Equal(t, receiverBefore.Add(sent.Amount).String(),
		v610UseiBalance(t, chain, v610PostUpgradeBankReceiver.String()).String(),
		"the bank send after v6.10 did not credit the receiver")

	chain.RequireDeliverTxSuccess(t, "v6.10 registered multisig send", v610MultisigSend(t, chain, v610RegisteredMultisig))
	refused := v610MultisigSend(t, chain, v610UnregisteredMultisig)
	chain.WriteDiagnostic(t, "v610-unregistered-multisig-send.stdout", []byte(refused.Stdout))
	chain.WriteDiagnostic(t, "v610-unregistered-multisig-send.stderr", []byte(refused.Stderr))
	require.NoError(t, refused.Err, refused.Combined())
	var checkTx struct {
		Code      uint32 `json:"code"`
		Codespace string `json:"codespace"`
		RawLog    string `json:"raw_log"`
	}
	require.NoError(t, json.Unmarshal([]byte(refused.Stdout), &checkTx), refused.Stdout)
	require.Equal(t, sdkerrors.ErrNewMultisigDisabled.ABCICode(), checkTx.Code, checkTx.RawLog)
	require.Equal(t, sdkerrors.RootCodespace, checkTx.Codespace)
}

// v610ModuleVersions returns the on-chain module version map by module name.
func v610ModuleVersions(t *testing.T, chain *upgradetest.CrossVersion) map[string]uint64 {
	t.Helper()
	output := chain.MustSeid(t, "", "q", "upgrade", "module_versions", "--output", "json")
	var response struct {
		ModuleVersions []struct {
			Name    string          `json:"name"`
			Version json.RawMessage `json:"version"`
		} `json:"module_versions"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &response), output)
	versions := make(map[string]uint64, len(response.ModuleVersions))
	for _, entry := range response.ModuleVersions {
		version, err := strconv.ParseUint(strings.Trim(string(entry.Version), `"`), 10, 64)
		require.NoError(t, err, "module %s has version %s", entry.Name, entry.Version)
		versions[entry.Name] = version
	}
	return versions
}

func v610ModuleVersionKey(module string) []byte {
	return append([]byte{upgradetypes.VersionMapByte}, []byte(module)...)
}

func v610AppliedHeight(t *testing.T, chain *upgradetest.CrossVersion) int64 {
	t.Helper()
	output := chain.MustSeid(t, "", "q", "upgrade", "applied", v610UpgradeName, "--output", "json")
	var applied struct {
		Header struct {
			Height json.RawMessage `json:"height"`
		} `json:"header"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &applied), output)
	height, err := strconv.ParseInt(strings.Trim(string(applied.Header.Height), `"`), 10, 64)
	require.NoError(t, err, "applied height %s", applied.Header.Height)
	return height
}

// v610LeaderRule returns the leader rule consensus used at height.
func v610LeaderRule(t *testing.T, chain *upgradetest.CrossVersion, height int64) tmtypes.LeaderRule {
	t.Helper()
	response := chain.Binary("", "curl", "-sf", fmt.Sprintf("http://127.0.0.1:26657/consensus_params?height=%d", height))
	require.NoError(t, response.Err, response.Combined())
	var result coretypes.ResultConsensusParams
	// The RPC server encodes with this package, which writes an int64 as a string.
	require.NoError(t, tmjson.Unmarshal([]byte(response.Stdout), &result), response.Stdout)
	require.Equal(t, height, result.BlockHeight, response.Stdout)
	return result.ConsensusParams.Validator.LeaderRule
}

func v610UseiBalance(t *testing.T, chain *upgradetest.CrossVersion, address string) sdk.Int {
	t.Helper()
	output := chain.MustSeid(t, "", "q", "bank", "balances", address, "--denom", "usei", "--output", "json")
	var coin struct {
		Amount json.RawMessage `json:"amount"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(output)), &coin), output)
	amount, ok := sdk.NewIntFromString(strings.Trim(string(coin.Amount), `"`))
	require.True(t, ok, "invalid usei balance %s", coin.Amount)
	return amount
}

// v610AddMultisigKey adds three member keys and a 2-of-3 multisig key over them,
// all named after name, to the validator's test keyring, and returns the
// multisig's address.
func v610AddMultisigKey(t *testing.T, chain *upgradetest.CrossVersion, name string) string {
	t.Helper()
	members := make([]string, 3)
	for i := range members {
		members[i] = fmt.Sprintf("%s-%d", name, i)
		chain.MustSeid(t, "", "keys", "add", members[i], "--keyring-backend", "test", "--output", "json")
	}
	chain.MustSeid(t, "", "keys", "add", name,
		"--multisig", strings.Join(members, ","),
		"--multisig-threshold", "2",
		"--keyring-backend", "test",
		"--output", "json",
	)
	return chain.KeyAddress(t, chain.Node(), name, "--keyring-backend", "test")
}

// v610MultisigSend has two members of the named multisig key sign a 1usei send
// from the multisig to itself, and broadcasts it synchronously.
func v610MultisigSend(t *testing.T, chain *upgradetest.CrossVersion, name string) upgradetest.CommandResult {
	t.Helper()
	address := chain.KeyAddress(t, chain.Node(), name, "--keyring-backend", "test")
	unsignedPath := "/tmp/" + name + "-unsigned.json"
	unsigned := chain.MustSeid(t, "", "tx", "bank", "send", address, address, "1usei",
		"--generate-only",
		"--chain-id", "sei",
		"--fees", "200000usei",
		"--gas", "2000000",
		"--keyring-backend", "test",
	)
	write := chain.Binary(unsigned, "sh", "-c", "cat > "+unsignedPath)
	require.NoError(t, write.Err, write.Combined())
	multisign := []string{"tx", "multisign", unsignedPath, name}
	for _, member := range []string{name + "-0", name + "-1"} {
		signaturePath := "/tmp/" + member + ".json"
		chain.MustSeid(t, "", "tx", "sign", unsignedPath,
			"--multisig", address,
			"--from", member,
			"--chain-id", "sei",
			"--keyring-backend", "test",
			"--output-document", signaturePath,
		)
		multisign = append(multisign, signaturePath)
	}
	// multisign leaves an --output-document file empty and prints the signed
	// transaction to stdout on both binaries.
	signed := chain.MustSeid(t, "", append(multisign, "--chain-id", "sei", "--keyring-backend", "test")...)
	return chain.Seid(signed, "tx", "broadcast", "-", "--broadcast-mode", "sync", "--output", "json")
}

// v610EthCall simulates a call of to with data over the validator's EVM RPC, or a
// contract creation with data as its initcode when to is nil. It returns the
// returned bytes, or the RPC error message when the call fails.
func v610EthCall(t *testing.T, chain *upgradetest.CrossVersion, to *common.Address, data []byte) ([]byte, string) {
	t.Helper()
	call := map[string]string{"data": hexutil.Encode(data), "gas": "0x100000"}
	if to != nil {
		call["to"] = to.Hex()
	}
	request, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "eth_call",
		"params":  []any{call, "latest"},
	})
	require.NoError(t, err)
	result := chain.Binary("", "curl", "-s", "-X", "POST",
		"-H", "content-type: application/json",
		"--data", string(request),
		"http://127.0.0.1:8545")
	require.NoError(t, result.Err, result.Combined())
	var response struct {
		Result hexutil.Bytes `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(result.Stdout), &response), result.Stdout)
	if response.Error != nil {
		return nil, response.Error.Message
	}
	return response.Result, ""
}
