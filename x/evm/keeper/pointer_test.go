package keeper_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/app"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	artifactsutils "github.com/sei-protocol/sei-chain/x/evm/artifacts/utils"
	evmkeeper "github.com/sei-protocol/sei-chain/x/evm/keeper"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// TestDeleteCWPointers registers pointers to a CW20, a CW721 and a CW1155 contract and CW
// wrappers of an ERC20, an ERC721 and an ERC1155 contract, the CW20 ones at two versions, and
// stores the wrappers' code IDs. At version 1 the CW20 pointer and wrapper replace earlier ones,
// whose reverse entries remain. Next to them sit a native pointer and a native pointer that
// shares a CW pointer's address and version. Deleting the CW pointers must remove their forward
// and reverse entries, the replaced pointers' reverse entries and the code IDs, and change
// nothing else in the EVM store.
func TestDeleteCWPointers(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	ctx, _ := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).CacheContext()
	cw20, cw20Pointer := testkeeper.MockAddressPair()
	cw721, cw721Pointer := testkeeper.MockAddressPair()
	cw1155, cw1155Pointer := testkeeper.MockAddressPair()
	cw20Wrapper, erc20 := testkeeper.MockAddressPair()
	cw721Wrapper, erc721 := testkeeper.MockAddressPair()
	cw1155Wrapper, erc1155 := testkeeper.MockAddressPair()
	shared, sharedPointer := testkeeper.MockAddressPair()
	_, replacedCW20Pointer := testkeeper.MockAddressPair()
	replacedCW20Wrapper, _ := testkeeper.MockAddressPair()
	_, replacedPointerReverse := setPointer(ctx, k, evmtypes.PointerERC20CW20Key(cw20.String()), []byte(cw20.String()), replacedCW20Pointer.Bytes(), 1)
	_, replacedWrapperReverse := setPointer(ctx, k, evmtypes.PointerCW20ERC20Key(erc20), erc20.Bytes(), []byte(replacedCW20Wrapper.String()), 1)
	deleted := [][]byte{replacedPointerReverse, replacedWrapperReverse}
	for _, pointer := range []struct {
		pointeeKey []byte
		pointee    []byte
		pointer    []byte
		version    uint16
	}{
		{evmtypes.PointerERC20CW20Key(cw20.String()), []byte(cw20.String()), cw20Pointer.Bytes(), 1},
		{evmtypes.PointerERC20CW20Key(cw20.String()), []byte(cw20.String()), cw20Pointer.Bytes(), 2},
		{evmtypes.PointerERC721CW721Key(cw721.String()), []byte(cw721.String()), cw721Pointer.Bytes(), 6},
		{evmtypes.PointerERC1155CW1155Key(cw1155.String()), []byte(cw1155.String()), cw1155Pointer.Bytes(), 2},
		{evmtypes.PointerCW20ERC20Key(erc20), erc20.Bytes(), []byte(cw20Wrapper.String()), 1},
		{evmtypes.PointerCW20ERC20Key(erc20), erc20.Bytes(), []byte(cw20Wrapper.String()), 2},
		{evmtypes.PointerCW721ERC721Key(erc721), erc721.Bytes(), []byte(cw721Wrapper.String()), 6},
		{evmtypes.PointerCW1155ERC1155Key(erc1155), erc1155.Bytes(), []byte(cw1155Wrapper.String()), 1},
	} {
		forward, reverse := setPointer(ctx, k, pointer.pointeeKey, pointer.pointee, pointer.pointer, pointer.version)
		deleted = append(deleted, forward, reverse)
	}
	for _, wrapperPrefix := range [][]byte{evmtypes.PointerCW20ERC20Prefix, evmtypes.PointerCW721ERC721Prefix, evmtypes.PointerCW1155ERC1155Prefix} {
		deleted = append(deleted, setWrapperCodeID(ctx, k, wrapperPrefix, 1, 4740))
	}
	sharedForward, _ := setPointer(ctx, k, evmtypes.PointerERC20CW20Key(shared.String()), []byte(shared.String()), sharedPointer.Bytes(), 1)
	deleted = append(deleted, sharedForward)
	require.NoError(t, k.SetERC20NativePointerWithVersion(ctx, "ushared", sharedPointer, 1))
	nativePointer := common.HexToAddress("0x00000000000000000000000000000000000000d1")
	require.NoError(t, k.SetERC20NativePointer(ctx, "ufoo", nativePointer))

	want := evmStoreEntries(t, ctx, k)
	for _, key := range deleted {
		require.Contains(t, want, string(key))
		delete(want, string(key))
	}

	k.DeleteCWPointers(ctx)

	require.Equal(t, want, evmStoreEntries(t, ctx, k))
	denom, _, exists := k.GetNativePointee(ctx, sharedPointer.Hex())
	require.True(t, exists)
	require.Equal(t, "ushared", denom)
	pointer, _, exists := k.GetERC20NativePointer(ctx, "ufoo")
	require.True(t, exists)
	require.Equal(t, nativePointer, pointer)
}

// setPointer writes the registry entry of pointer for the pointee under pointeeKey at version,
// and the reverse registry entry that maps pointer back to pointee, as registering the pointer
// did, and returns their keys.
func setPointer(ctx types.Context, k *evmkeeper.Keeper, pointeeKey, pointee, pointer []byte, version uint16) (forward, reverse []byte) {
	versionBz := artifactsutils.GetVersionBz(version)
	forward = append(bytes.Clone(pointeeKey), versionBz...)
	reverse = append(evmtypes.PointerReverseRegistryKey(common.BytesToAddress(pointer)), versionBz...)
	store := ctx.KVStore(k.GetStoreKey())
	store.Set(forward, pointer)
	store.Set(reverse, pointee)
	return forward, reverse
}

// setWrapperCodeID stores codeID as the code the CW wrappers under wrapperPrefix were
// instantiated from at version, and returns its key.
func setWrapperCodeID(ctx types.Context, k *evmkeeper.Keeper, wrapperPrefix []byte, version uint16, codeID uint64) []byte {
	key := append(append(bytes.Clone(evmtypes.PointerCWCodePrefix), wrapperPrefix...), artifactsutils.GetVersionBz(version)...)
	ctx.KVStore(k.GetStoreKey()).Set(key, binary.BigEndian.AppendUint64(nil, codeID))
	return key
}

func evmStoreEntries(t *testing.T, ctx types.Context, k *evmkeeper.Keeper) map[string]string {
	t.Helper()
	iter := ctx.KVStore(k.GetStoreKey()).Iterator(nil, nil)
	defer func() { require.NoError(t, iter.Close()) }()
	entries := map[string]string{}
	for ; iter.Valid(); iter.Next() {
		entries[string(iter.Key())] = string(iter.Value())
	}
	return entries
}

func TestPointerLookupsIgnoreUpgradeName(t *testing.T) {
	blockCtx, _ := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).CacheContext()
	k := &testkeeper.EVMTestApp.EvmKeeper
	pamp := common.HexToAddress("0x00000000000000000000000000000000000000c1")
	pampVest := common.HexToAddress("0x00000000000000000000000000000000000000c2")
	ufoo := common.HexToAddress("0x00000000000000000000000000000000000000c3")
	require.NoError(t, k.SetERC20NativePointer(blockCtx, "factory/creator/pamp", pamp))
	require.NoError(t, k.SetERC20NativePointer(blockCtx, "factory/creator/pamp/vest", pampVest))
	require.NoError(t, k.SetERC20NativePointerWithVersion(blockCtx, "ufoo", ufoo, 1000))
	rpcCtx := blockCtx.WithClosestUpgradeName(app.LatestUpgrade)

	pointer := func(denom string) func(types.Context) []any {
		return func(ctx types.Context) []any {
			addr, version, exists := k.GetERC20NativePointer(ctx, denom)
			return []any{addr, version, exists}
		}
	}
	pointee := func(addr common.Address) func(types.Context) []any {
		return func(ctx types.Context) []any {
			denom, version, exists := k.GetNativePointee(ctx, addr.Hex())
			return []any{denom, version, exists}
		}
	}
	for _, tc := range []struct {
		name   string
		lookup func(types.Context) []any
	}{
		{"pointer of a denom", pointer("factory/creator/pamp/vest")},
		{"pointer of a denom without one", pointer("ubar")},
		{"pointer of a denom another denom extends", pointer("factory/creator/pamp")},
		{"pointer stored above the current version", pointer("ufoo")},
		{"pointee of a pointer", pointee(pampVest)},
		{"pointee of an address that is not a pointer", pointee(common.HexToAddress("0x00000000000000000000000000000000000000c4"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blockResult, blockGas := lookupWithGas(blockCtx, tc.lookup)
			rpcResult, rpcGas := lookupWithGas(rpcCtx, tc.lookup)
			require.Equal(t, blockResult, rpcResult)
			require.Equal(t, blockGas, rpcGas)
		})
	}
}

func lookupWithGas(ctx types.Context, lookup func(types.Context) []any) ([]any, uint64) {
	ctx = ctx.WithGasMeter(types.NewInfiniteGasMeter(1, 1))
	result := lookup(ctx)
	return result, ctx.GasMeter().GasConsumed()
}
