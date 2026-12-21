package precompiles

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestFeeCollectorIsV2Coinbase(t *testing.T) {
	require.Equal(t, common.HexToAddress("0x27F7B8B8B5A4e71E8E9aA671f4e4031E3773303F"), FeeCollector)
}

func TestEscrowIsPinned(t *testing.T) {
	distribution := common.HexToAddress("0x0000000000000000000000000000000000001007")
	require.Equal(t, common.HexToAddress("0xc6098975f3d5aE7CA4361dFfe7dc327093774e94"), Escrow(distribution, "distribution"))
	require.NotEqual(t, Escrow(distribution, "distribution"), Escrow(distribution, "other"), "the name tells escrows apart")
}
