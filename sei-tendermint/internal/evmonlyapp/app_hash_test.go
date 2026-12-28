package evmonlyapp

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// evmOnlyHashFixture builds a changeset touching every field hashEVMOnlyResult walks.
func evmOnlyHashFixture(pairs int) *evmonly.BlockResult {
	addr := func(b byte) common.Address {
		var a common.Address
		for i := range a {
			a[i] = b
		}
		return a
	}
	hash := func(b byte) common.Hash {
		var h common.Hash
		for i := range h {
			h[i] = b
		}
		return h
	}
	result := &evmonly.BlockResult{GasUsed: 21_000 * uint64(pairs)}
	for i := range pairs {
		b := byte(i%251 + 1)
		balance := uint64(i) * 1_000_000
		// Priors one above the values make both the balance and the nonce a change.
		result.ChangeSet.Accounts = append(result.ChangeSet.Accounts, evmonly.AccountChange{
			Address: addr(b),
			Account: evmonly.AccountState{Balance: new(big.Int).SetUint64(balance), Nonce: uint64(i)},
			Prior:   evmonly.AccountState{Balance: new(big.Int).SetUint64(balance + 1), Nonce: uint64(i) + 1},
		})
		result.ChangeSet.Storage = append(result.ChangeSet.Storage, evmonly.StorageChange{
			Address: addr(b), Key: hash(b), Value: hash(b ^ 0xff), Delete: i%3 == 0,
		})
	}
	result.ChangeSet.Accounts = append(result.ChangeSet.Accounts,
		evmonly.AccountChange{Address: addr(0xaa), Account: evmonly.AccountState{Code: []byte{0x60, 0x00, 0x60, 0x00, 0xf3}}},
		evmonly.AccountChange{Address: addr(0xbb), Prior: evmonly.AccountState{Code: []byte{0x60}}},
	)
	return result
}

// TestHashEVMOnlyResultGoldenVector pins the app-hash byte stream validators vote on.
func TestHashEVMOnlyResultGoldenVector(t *testing.T) {
	for _, tc := range []struct {
		pairs int
		want  string
	}{
		{pairs: 0, want: "0xe06583da80729663701e24668f669cab65799fc17888a9e191f013b9baaa0cd4"},
		{pairs: 1, want: "0x10593ba2553289a80202b01dc290f532e711be917668464deba5bdab1545e364"},
		{pairs: 64, want: "0xce504f8107f23f6d4b2db7c94c8664a0a0ccf363ec8264982d01f4698e032a95"},
	} {
		t.Run(fmt.Sprintf("pairs=%d", tc.pairs), func(t *testing.T) {
			got, err := hashEVMOnlyResult(
				common.HexToHash("0x0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"),
				4_321,
				common.HexToHash("0xf0e0d0c0b0a090807060504030201000ffeeddccbbaa99887766554433221100"),
				uint256.NewInt(100_000_000_000),
				evmOnlyHashFixture(tc.pairs),
			)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.Hex())
		})
	}
}

// The app hash commits to the base fee a block ran at, even when the block is empty.
func TestHashEVMOnlyResultCoversTheBaseFee(t *testing.T) {
	hashAt := func(baseFee uint64) common.Hash {
		got, err := hashEVMOnlyResult(common.Hash{}, 1, common.Hash{}, uint256.NewInt(baseFee), &evmonly.BlockResult{})
		require.NoError(t, err)
		return got
	}

	require.NotEqual(t, hashAt(100_000_000_000), hashAt(100_000_000_001))
}

func hashEVMOnlyResultReference(
	prev common.Hash,
	height uint64,
	blockHash common.Hash,
	baseFee *uint256.Int,
	result *evmonly.BlockResult,
) (common.Hash, error) {
	h := sha256.New()
	writeU64 := func(v uint64) {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], v)
		_, _ = h.Write(b[:])
	}
	_, _ = h.Write(prev[:])
	writeU64(height)
	_, _ = h.Write(blockHash[:])
	bf := baseFee.Bytes32()
	_, _ = h.Write(bf[:])
	writeU64(result.GasUsed)
	changesets, err := evmonly.EncodeMemoryStoreChangeSet(result.ChangeSet)
	if err != nil {
		return common.Hash{}, err
	}
	for _, cs := range changesets {
		writeU64(uint64(len(cs.Name)))
		_, _ = h.Write([]byte(cs.Name))
		for _, pair := range cs.Changeset.Pairs {
			writeU64(uint64(len(pair.Key)))
			_, _ = h.Write(pair.Key)
			if pair.Delete {
				_, _ = h.Write([]byte{1})
			} else {
				_, _ = h.Write([]byte{0})
			}
			writeU64(uint64(len(pair.Value)))
			_, _ = h.Write(pair.Value)
		}
	}
	return common.BytesToHash(h.Sum(nil)), nil
}

func TestHashEVMOnlyResultMatchesEncodedChangeSet(t *testing.T) {
	prev := common.HexToHash("0x0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20")
	blockHash := common.HexToHash("0xf0e0d0c0b0a090807060504030201000ffeeddccbbaa99887766554433221100")
	baseFee := uint256.NewInt(100_000_000_000)

	largeCode := make([]byte, evmOnlyHashBufferSize+128)
	for i := range largeCode {
		largeCode[i] = byte(i%251 + 1)
	}
	withLargeCode := evmOnlyHashFixture(128)
	withLargeCode.ChangeSet.Accounts = append(withLargeCode.ChangeSet.Accounts, evmonly.AccountChange{
		Address: common.HexToAddress("0x000000000000000000000000000000000000cafe"),
		Account: evmonly.AccountState{Code: largeCode},
	})

	for _, tc := range []struct {
		name   string
		result *evmonly.BlockResult
	}{
		{name: "empty", result: &evmonly.BlockResult{}},
		{name: "mixed_256", result: evmOnlyHashFixture(256)},
		{name: "large_code_exceeding_buffer", result: withLargeCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := hashEVMOnlyResult(prev, 4_321, blockHash, baseFee, tc.result)
			require.NoError(t, err)
			want, err := hashEVMOnlyResultReference(prev, 4_321, blockHash, baseFee, tc.result)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}

	t.Run("invalid_balance", func(t *testing.T) {
		bad := &evmonly.BlockResult{
			ChangeSet: evmonly.StateChangeSet{
				Accounts: []evmonly.AccountChange{{
					Address: common.HexToAddress("0x01"),
					Account: evmonly.AccountState{Balance: big.NewInt(-1)},
				}},
			},
		}
		_, err := hashEVMOnlyResult(prev, 4_321, blockHash, baseFee, bad)
		require.Error(t, err)
	})
}

func BenchmarkHashEVMOnlyResult(b *testing.B) {
	prev := common.HexToHash("0x0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20")
	blockHash := common.HexToHash("0xf0e0d0c0b0a090807060504030201000ffeeddccbbaa99887766554433221100")
	baseFee := uint256.NewInt(100_000_000_000)
	for _, pairs := range []int{20_000, 40_000} {
		b.Run(fmt.Sprintf("pairs=%d", pairs), func(b *testing.B) {
			result := evmOnlyHashFixture(pairs)

			b.Run("encoded", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					got, err := hashEVMOnlyResultReference(prev, 4_321, blockHash, baseFee, result)
					if err != nil {
						b.Fatal(err)
					}
					if got == (common.Hash{}) {
						b.Fatal("empty hash")
					}
				}
			})

			b.Run("streamed", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					got, err := hashEVMOnlyResult(prev, 4_321, blockHash, baseFee, result)
					if err != nil {
						b.Fatal(err)
					}
					if got == (common.Hash{}) {
						b.Fatal("empty hash")
					}
				}
			})
		})
	}
}
