package keeper

import (
	"bytes"
	"encoding/binary"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sei-protocol/sei-chain/sei-cosmos/store/prefix"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"

	"github.com/sei-protocol/sei-chain/x/evm/artifacts/native"
	"github.com/sei-protocol/sei-chain/x/evm/types"
)

// ERC20 -> Native Token
func (k *Keeper) SetERC20NativePointer(ctx sdk.Context, token string, addr common.Address) error {
	return k.SetERC20NativePointerWithVersion(ctx, token, addr, native.CurrentVersion)
}

// ERC20 -> Native Token
func (k *Keeper) SetERC20NativePointerWithVersion(ctx sdk.Context, token string, addr common.Address, version uint16) error {
	err := k.setPointerInfo(ctx, types.PointerERC20NativeKey(token), addr[:], version)
	if err != nil {
		return err
	}
	return k.setPointerInfo(ctx, types.PointerReverseRegistryKey(addr), []byte(token), version)
}

// ERC20 -> Native Token
func (k *Keeper) GetERC20NativePointer(ctx sdk.Context, token string) (addr common.Address, version uint16, exists bool) {
	addrBz, version, exists := k.GetPointerInfo(ctx, types.PointerERC20NativeKey(token))
	if exists {
		addr = common.BytesToAddress(addrBz)
	}
	return
}

// GetPointerInfo returns the value and version of the last entry under pref, in key order.
// That entry can belong to a pointee whose name extends the one pref ends with, such as
// <denom>/vest for <denom>.
func (k *Keeper) GetPointerInfo(ctx sdk.Context, pref []byte) (addr []byte, version uint16, exists bool) {
	store := prefix.NewStore(ctx.KVStore(k.GetStoreKey()), pref)
	// Every context must resolve and charge this lookup the way block execution always has.
	iter := store.ReverseIterator(nil, nil)
	defer func() { _ = iter.Close() }()
	if iter.Valid() {
		return iter.Value(), binary.BigEndian.Uint16(iter.Key()), true
	}
	return nil, 0, false
}

func (k *Keeper) setPointerInfo(ctx sdk.Context, pref []byte, addr []byte, version uint16) error {
	store := prefix.NewStore(ctx.KVStore(k.GetStoreKey()), pref)
	versionBz := make([]byte, 2)
	binary.BigEndian.PutUint16(versionBz, version)
	store.Set(versionBz, addr)
	return nil
}

// cwPointerPrefixes are the registry prefixes of the pointers to and from CW20, CW721 and
// CW1155 contracts: the ERC20, ERC721 and ERC1155 pointers to CW contracts, and the CW20,
// CW721 and CW1155 wrappers of ERC contracts.
var cwPointerPrefixes = [][]byte{
	types.PointerERC20CW20Prefix, types.PointerERC721CW721Prefix, types.PointerERC1155CW1155Prefix,
	types.PointerCW20ERC20Prefix, types.PointerCW721ERC721Prefix, types.PointerCW1155ERC1155Prefix,
}

// DeleteCWPointers deletes every pointer to or from a CW20, CW721 or CW1155 contract, at every
// version, and the code IDs the CW wrappers were instantiated from.
func (k *Keeper) DeleteCWPointers(ctx sdk.Context) {
	for _, pointeePrefix := range cwPointerPrefixes {
		k.deletePointers(ctx, pointeePrefix)
	}
	k.PurgePrefix(ctx, types.PointerCWCodePrefix)
}

// deletePointers deletes every registry entry under pointeePrefix, and each reverse registry
// entry that maps one of those pointers back to its pointee at the same version.
func (k *Keeper) deletePointers(ctx sdk.Context, pointeePrefix []byte) {
	reverseRegistry := k.PrefixStore(ctx, types.PointerReverseRegistryPrefix)
	registry := prefix.NewStore(k.PrefixStore(ctx, types.PointerRegistryPrefix), pointeePrefix)
	keys, pointers := storeEntries(registry)
	for i, key := range keys {
		registry.Delete(key)
		pointee, version := key[:len(key)-2], key[len(key)-2:]
		// The reverse registry keys a pointer by its last 20 bytes, which for a CW wrapper are
		// the tail of its bech32 address.
		reverseKey := append(common.BytesToAddress(pointers[i]).Bytes(), version...)
		// Another pointer registered under the same reverse key and version keeps its entry.
		if bytes.Equal(reverseRegistry.Get(reverseKey), pointee) {
			reverseRegistry.Delete(reverseKey)
		}
	}
}

// storeEntries returns a copy of every key and value in store, in key order.
func storeEntries(store sdk.KVStore) (keys, values [][]byte) {
	iter := store.Iterator(nil, nil)
	defer func() { _ = iter.Close() }()
	for ; iter.Valid(); iter.Next() {
		keys = append(keys, bytes.Clone(iter.Key()))
		values = append(values, bytes.Clone(iter.Value()))
	}
	return keys, values
}

func (k *Keeper) GetNativePointee(ctx sdk.Context, erc20Address string) (token string, version uint16, exists bool) {
	// Ensure the key matches how it was set in SetERC20NativePointer
	key := types.PointerReverseRegistryKey(common.HexToAddress(erc20Address))
	addrBz, version, exists := k.GetPointerInfo(ctx, key)
	if exists {
		token = string(addrBz)
	}
	return
}
