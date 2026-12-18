package evmonlyapp

import (
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/core/vm"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/distribution"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// A custom precompile at an upstream precompile's address is shadowed by the upstream one.
func TestGovRegistryDoesNotClashWithUpstreamPrecompiles(t *testing.T) {
	rules := evmonly.DefaultChainConfig().Rules(new(big.Int).SetUint64(math.MaxInt64), true, math.MaxUint64)
	custom := NewGovRegistry(gov.DefaultParams(), 1, gov.GenesisElectorate{}, GovUpgrades{}, utils.Some(staking.Genesis{}), utils.Some(distribution.Genesis{}), nil).Addresses()
	require.Contains(t, custom, staking.Address)
	require.Contains(t, custom, distribution.Address)
	for _, upstream := range vm.ActivePrecompiles(rules) {
		require.False(t, slices.Contains(custom, upstream), "custom precompile at upstream precompile address %s", upstream.Hex())
	}
}
