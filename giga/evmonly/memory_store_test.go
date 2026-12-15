package evmonly

import (
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/proto"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

func TestEncodeMemoryStoreChangeSetUsesOwnedDirectPairs(t *testing.T) {
	address := testAddress(0xd1)
	slot := common.HexToHash("0x1234")
	storageValue := common.HexToHash("0x5678")
	code := []byte{0x60, 0x01}
	balance := big.NewInt(42)
	changesets, err := EncodeMemoryStoreChangeSet(StateChangeSet{
		Accounts: []AccountChange{{Address: address, Account: AccountState{Balance: balance, Nonce: 9, Code: code}}},
		Storage: []StorageChange{{
			Address: address,
			Key:     slot,
			Value:   storageValue,
		}},
	})
	require.NoError(t, err)
	require.Len(t, changesets, 1)
	require.Equal(t, MemoryStoreChangeSetName, changesets[0].Name)
	pairs := changesets[0].Changeset.Pairs
	require.Len(t, pairs, 4)

	require.Equal(t, memoryStoreBalanceKey, pairs[0].Key[0])
	require.Equal(t, address[:], pairs[0].Key[1:])
	require.Equal(t, big.NewInt(42), new(big.Int).SetBytes(pairs[0].Value))
	require.Equal(t, memoryStoreNonceKey, pairs[1].Key[0])
	require.Equal(t, uint64(9), binary.BigEndian.Uint64(pairs[1].Value))
	require.Equal(t, memoryStoreCodeKey, pairs[2].Key[0])
	require.Equal(t, []byte{0x60, 0x01}, pairs[2].Value)
	require.Equal(t, memoryStoreStorageKeyKind, pairs[3].Key[0])
	require.Equal(t, slot[:], pairs[3].Key[memoryStoreAccountKeyLen:])
	require.Equal(t, storageValue[:], pairs[3].Value)

	code[0] = 0xff
	balance.SetInt64(99)
	require.Equal(t, []byte{0x60, 0x01}, pairs[2].Value)
	require.Equal(t, big.NewInt(42), new(big.Int).SetBytes(pairs[0].Value))

	store := NewMemoryStore(NewMemoryState())
	require.NoError(t, store.commitChangeSets(1, changesets))
	snapshot := store.OpenView()
	defer snapshot.Close()
	for _, pair := range pairs {
		value, ok := snapshot.Get(MemoryStoreChangeSetName, pair.Key)
		require.True(t, ok)
		require.Equal(t, pair.Value, value)
	}
}

func TestStreamMemoryStoreChangeSetMatchesEncode(t *testing.T) {
	largeCode := make([]byte, 40<<10)
	for i := range largeCode {
		largeCode[i] = byte(i%251 + 1)
	}

	cases := []struct {
		name    string
		changes StateChangeSet
	}{
		{
			name: "empty",
		},
		{
			name: "mixed_accounts_and_storage",
			changes: StateChangeSet{
				Accounts: []AccountChange{
					{
						Address: testAddress(0x01),
						Account: AccountState{Balance: big.NewInt(42), Nonce: 9, Code: []byte{0x60, 0x01}},
						Prior:   AccountState{Balance: big.NewInt(10), Nonce: 8},
					},
					{
						// Balance transitions to nil (zero), nonce unchanged, code deleted.
						Address: testAddress(0x02),
						Account: AccountState{Nonce: 3},
						Prior:   AccountState{Balance: big.NewInt(5), Nonce: 3, Code: []byte{0x60}},
					},
					{
						// Large contract bytecode.
						Address: testAddress(0x03),
						Account: AccountState{Code: largeCode},
					},
					{
						// Unchanged account emits nothing.
						Address: testAddress(0x04),
						Account: AccountState{Balance: big.NewInt(7), Nonce: 1},
						Prior:   AccountState{Balance: big.NewInt(7), Nonce: 1},
					},
				},
				Storage: []StorageChange{
					{Address: testAddress(0x01), Key: common.HexToHash("0x11"), Value: common.HexToHash("0x22")},
					{Address: testAddress(0x02), Key: common.HexToHash("0x33"), Value: common.HexToHash("0x44"), Delete: true},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := EncodeMemoryStoreChangeSet(tc.changes)
			require.NoError(t, err)
			require.Len(t, encoded, 1)

			streamed := make([]*proto.KVPair, 0)
			err = StreamMemoryStoreChangeSet(tc.changes, func(key []byte, del bool, val []byte) {
				pair := &proto.KVPair{
					Key:    append([]byte(nil), key...),
					Delete: del,
				}
				if val != nil {
					pair.Value = append([]byte(nil), val...)
				}
				streamed = append(streamed, pair)
			})
			require.NoError(t, err)
			require.Equal(t, encoded[0].Changeset.Pairs, streamed)
		})
	}

	t.Run("invalid_balance_rejected_before_visiting", func(t *testing.T) {
		visited := false
		invalid := StateChangeSet{
			Accounts: []AccountChange{
				{Address: testAddress(0x01), Account: AccountState{Balance: big.NewInt(1)}},
				{Address: testAddress(0x02), Account: AccountState{Balance: big.NewInt(-1)}},
			},
		}
		err := StreamMemoryStoreChangeSet(invalid, func([]byte, bool, []byte) { visited = true })
		require.Error(t, err)
		require.False(t, visited)
	})
}

func TestMemoryStoreSnapshotsRemainVersionedAcrossCommits(t *testing.T) {
	address := testAddress(0xe1)
	baseSlot := common.HexToHash("0x01")
	newSlot := common.HexToHash("0x02")
	base := NewMemoryState()
	base.SetBalance(address, big.NewInt(10))
	base.SetNonce(address, 1)
	base.SetCode(address, []byte{0x60, 0x00})
	base.SetState(address, baseSlot, common.HexToHash("0xaa"))
	store := NewMemoryStore(base)

	initial := store.OpenView()
	require.NoError(t, store.CommitStateChanges(7, &StateChangeSet{
		Accounts: []AccountChange{{
			Address: address,
			Account: AccountState{Balance: big.NewInt(20), Nonce: 2, Code: []byte{0x60, 0x01}},
			Prior:   AccountState{Balance: big.NewInt(10), Nonce: 1, Code: []byte{0x60, 0x00}},
		}},
		Storage: []StorageChange{{
			Address: address,
			Key:     newSlot,
			Value:   common.HexToHash("0xbb"),
		}},
	}))

	current := store.OpenView()
	historical, ok := store.OpenViewAt(7)
	require.True(t, ok)
	_, ok = store.OpenViewAt(6)
	require.False(t, ok)

	require.Equal(t, int64(0), initial.GetBlockHeight())
	require.Equal(t, big.NewInt(10), gigaHashToBig(initial.GetBalance(address)))
	require.Equal(t, uint64(1), initial.GetNonce(address))
	require.Equal(t, common.HexToHash("0xaa"), initial.GetStorage(address, baseSlot))

	for _, snapshot := range []gigatypes.StateView{current, historical} {
		require.Equal(t, int64(7), snapshot.GetBlockHeight())
		require.Equal(t, big.NewInt(20), gigaHashToBig(snapshot.GetBalance(address)))
		require.Equal(t, uint64(2), snapshot.GetNonce(address))
		require.Equal(t, []byte{0x60, 0x01}, snapshot.GetCode(address))
		require.Equal(t, common.HexToHash("0xaa"), snapshot.GetStorage(address, baseSlot))
		require.Equal(t, common.HexToHash("0xbb"), snapshot.GetStorage(address, newSlot))
	}

	require.NoError(t, store.CommitStateChanges(8, &StateChangeSet{
		Accounts: []AccountChange{{
			Address: address,
			Account: AccountState{Balance: big.NewInt(20), Nonce: 2},
			Prior:   AccountState{Balance: big.NewInt(20), Nonce: 2, Code: []byte{0x60, 0x01}},
		}},
		Storage: []StorageChange{{
			Address: address,
			Key:     newSlot,
			Delete:  true,
		}},
	}))
	afterDelete := store.OpenView()
	require.Empty(t, afterDelete.GetCode(address))
	require.Equal(t, gigatypes.Hash{}, afterDelete.GetStorage(address, newSlot))
	require.Equal(t, []byte{0x60, 0x01}, historical.GetCode(address))
	require.Equal(t, common.HexToHash("0xbb"), historical.GetStorage(address, newSlot))

	initial.Close()
	current.Close()
	historical.Close()
	afterDelete.Close()
}

func TestMemoryStoreRejectsInvalidCommits(t *testing.T) {
	store := NewMemoryStore(NewMemoryState())
	require.NoError(t, store.CommitStateChanges(1, &StateChangeSet{}))
	require.ErrorContains(t, store.CommitStateChanges(1, &StateChangeSet{}), "not after current height")
	require.ErrorContains(t, store.CommitStateChanges(-1, &StateChangeSet{}), "non-negative")
	require.ErrorContains(t, store.CommitStateChanges(2, &StateChangeSet{
		Misc: []gigatypes.MiscChange{{Module: "bank", Key: []byte("key"), Value: []byte("value")}},
	}), "cannot hold the 1 non-EVM writes")
	require.ErrorContains(t,
		store.commitChangeSets(2, []*proto.NamedChangeSet{{Name: "other"}}), "unsupported name")
	require.ErrorContains(t, store.commitChangeSets(2, []*proto.NamedChangeSet{{
		Name:      MemoryStoreChangeSetName,
		Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{nil}},
	}}), "pair 0 is nil")
	require.ErrorContains(t, store.commitChangeSets(2, []*proto.NamedChangeSet{{
		Name: MemoryStoreChangeSetName,
		Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{{
			Key: []byte{memoryStoreBalanceKey},
		}}},
	}}), "balance key length")

	overflow := new(big.Int).Lsh(big.NewInt(1), 256)
	_, err := store.EncodeChangeSet(StateChangeSet{
		Accounts: []AccountChange{{Account: AccountState{Balance: overflow}}},
	})
	require.ErrorContains(t, err, "unsigned 256-bit")
}

func TestMemoryStoreTracksZeroValueAndStorageOnlyAccounts(t *testing.T) {
	zeroValueAddress := testAddress(0xd2)
	storageOnlyAddress := testAddress(0xd3)
	store := NewMemoryStore(NewMemoryState())
	before := store.OpenView()

	require.NoError(t, store.CommitStateChanges(5, &StateChangeSet{
		// Only a changed balance is written, so the zero balance replaces a prior one.
		Accounts: []AccountChange{{
			Address: zeroValueAddress,
			Account: AccountState{Balance: new(big.Int)},
			Prior:   AccountState{Balance: big.NewInt(1)},
		}},
		Storage: []StorageChange{{
			Address: storageOnlyAddress,
			Key:     common.HexToHash("0x01"),
			Value:   common.HexToHash("0x02"),
		}},
	}))
	after := store.OpenView()
	defer before.Close()
	defer after.Close()

	require.False(t, before.AccountExists(zeroValueAddress))
	require.False(t, before.AccountExists(storageOnlyAddress))
	require.True(t, after.AccountExists(zeroValueAddress))
	require.True(t, after.AccountExists(storageOnlyAddress))
}

func TestExecutorCommitsConsecutiveBlocksThroughMemoryStore(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(0xe2)
	base := NewMemoryState()
	base.SetBalance(sender, big.NewInt(testFundedBalanceWei))
	store := NewMemoryStore(base)
	executor := NewExecutor(Config{}, withTestStores(store, NewMemoryReceiptStore()))

	for nonce := uint64(0); nonce < 2; nonce++ {
		ctx := blockContext(chainID)
		ctx.Number = nonce + 1
		rawTx := signLegacyTx(t, key, chainID, nonce, &recipient, big.NewInt(1), nil)
		result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
			Context: ctx,
			Txs:     []abevm.RawTx{rawTx},
		})
		require.NoError(t, err)
		result.Release()
	}

	snapshot := store.OpenView()
	defer snapshot.Close()
	require.Equal(t, int64(2), snapshot.GetBlockHeight())
	require.Equal(t, uint64(2), snapshot.GetNonce(sender))
	require.Equal(t, big.NewInt(2), gigaHashToBig(snapshot.GetBalance(recipient)))
}

func gigaHashToBig(value gigatypes.Hash) *big.Int {
	return new(big.Int).SetBytes(value[:])
}
