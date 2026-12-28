package blockhash

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

const testChainID uint64 = 713714

func TestSyntheticBlockHashRoundTrips(t *testing.T) {
	for _, height := range []uint64{1, 2, 1 << 32, math.MaxUint64} {
		hash := SyntheticBlockHash(testChainID, height)
		require.Equal(t, height, binary.BigEndian.Uint64(hash[syntheticBlockHashPrefixLength:]),
			"the height fills the last 8 bytes")
		decoded, err := ParseBlockHeight(testChainID, hash)
		require.NoError(t, err, "height %d", height)
		require.Equal(t, height, decoded)
	}
}

func TestSyntheticBlockHashIsUniquePerChainAndHeight(t *testing.T) {
	seen := map[common.Hash]bool{}
	for _, chainID := range []uint64{1, testChainID} {
		for height := uint64(1); height <= 100; height++ {
			hash := SyntheticBlockHash(chainID, height)
			require.False(t, seen[hash], "chain %d height %d", chainID, height)
			seen[hash] = true
		}
	}
}

func TestSyntheticParentHashLinksEachBlockToTheOneBefore(t *testing.T) {
	require.Equal(t, common.Hash{}, SyntheticParentHash(testChainID, 1))
	require.Equal(t, SyntheticBlockHash(testChainID, 1), SyntheticParentHash(testChainID, 2))
	require.Equal(t, SyntheticBlockHash(testChainID, 41), SyntheticParentHash(testChainID, 42))
}

func TestParseBlockHeightRejectsAHashNoBlockHas(t *testing.T) {
	valid := SyntheticBlockHash(testChainID, 7)
	tampered := valid
	tampered[0] ^= 0xff
	wrongHeight := valid
	binary.BigEndian.PutUint64(wrongHeight[syntheticBlockHashPrefixLength:], 8)
	heightZero := SyntheticBlockHash(testChainID, 0)

	for name, hash := range map[string]common.Hash{
		"zero hash":       {},
		"tampered prefix": tampered,
		"wrong height":    wrongHeight,
		"height 0":        heightZero,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseBlockHeight(testChainID, hash)
			require.Error(t, err)
		})
	}
	_, err := ParseBlockHeight(testChainID+1, valid)
	require.Error(t, err, "a hash from another chain")
}
