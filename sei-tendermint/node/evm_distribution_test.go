package node

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/distribution"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// rewardsTestDAO is the DAO of the rewards test chains.
var rewardsTestDAO = common.HexToAddress("0xda0")

// newRewardsTestChain is a stakingTestChain whose autobahn config also sets
// evm_distribution, paying rewardsTestDAO and releasing 1 SEI a second for the
// 100 seconds from block 1's time.
func newRewardsTestChain(t *testing.T) *stakingTestChain {
	t.Helper()
	start := time.Unix(1_700_000_001, 0)
	return newStakingTestChainWith(t, func(fc *config.AutobahnFileConfig) {
		fc.EVMDistribution = utils.Some(config.EVMDistribution{
			DAOAddress:           rewardsTestDAO,
			TokenReleaseSchedule: []config.EVMReleasePeriod{{StartTime: start, EndTime: start.Add(100 * time.Second), Amount: seiAmount(100)}},
		})
	})
}

// distributionTx returns from's signed call of distribution's method.
func (c *stakingTestChain) distributionTx(from testAccount, method string, args ...any) []byte {
	c.t.Helper()
	input, err := distribution.ABI.Pack(method, args...)
	require.NoError(c.t, err)
	to := distribution.Address
	tx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    c.nonces[from.address],
		GasPrice: big.NewInt(stakingTestGasPrice),
		Gas:      2_000_000,
		To:       &to,
		Data:     input,
	}), c.ethSigner, from.key)
	require.NoError(c.t, err)
	c.nonces[from.address]++
	raw, err := tx.MarshalBinary()
	require.NoError(c.t, err)
	return raw
}

// distributionAmount returns the amount distribution's view method returns for
// args.
func (c *stakingTestChain) distributionAmount(method string, args ...any) *big.Int {
	c.t.Helper()
	out, err := precompileQuery(c.t.Context(), c.app, distribution.Address, distribution.ABI, method, args...)
	require.NoError(c.t, err)
	return out[0].(*big.Int)
}

func TestEVMOnlyRewardsSettleFromTheAutobahnConfig(t *testing.T) {
	c := newRewardsTestChain(t)
	c.finalize()
	c.finalize(c.transferTx(c.delegator, common.HexToAddress("0xd2"), big.NewInt(1)))
	paid := new(big.Int).Mul(big.NewInt(21_000), big.NewInt(stakingTestGasPrice))
	tips := c.balance(precompiles.FeeCollector)
	require.Positive(t, tips.Sign(), "the fee collector keeps the tips")
	daoFees := c.balance(rewardsTestDAO)
	require.Equal(t, new(big.Int).Sub(paid, tips), daoFees, "and each block's base fees go to the DAO")

	// Block 3 closes epoch 0, 2 seconds after block 1, so 2 SEI are minted.
	c.finalize()
	minted := sei(2)
	pool := new(big.Int).Add(minted, tips)
	pool.Sub(pool, new(big.Int).Rsh(tips, 1))
	shareOf := func(power int64) *big.Int {
		share := new(big.Int).Mul(pool, big.NewInt(power))
		return share.Quo(share, big.NewInt(50))
	}
	shareA, shareB := shareOf(30), shareOf(20)
	require.Equal(t, shareA, c.distributionAmount(distribution.ValidatorOutstandingRewardsMethod, c.opA.address), "A's 30 of 50 power")
	require.Equal(t, shareB, c.distributionAmount(distribution.ValidatorOutstandingRewardsMethod, c.opB.address), "B's 20 of 50 power")
	dao := new(big.Int).Add(daoFees, minted)
	dao.Add(dao, tips)
	dao.Sub(dao, shareA)
	dao.Sub(dao, shareB)
	require.Equal(t, dao, c.balance(rewardsTestDAO), "the DAO takes half the tips and what no share took")
	require.Zero(t, c.balance(precompiles.FeeCollector).Sign())

	owed := c.distributionAmount(distribution.DelegationRewardsMethod, c.opA.address, c.opA.address)
	require.Positive(t, owed.Sign())
	recipient := common.HexToAddress("0xd3")
	c.finalize(
		c.distributionTx(c.opA, distribution.SetWithdrawAddressMethod, recipient),
		c.distributionTx(c.opA, distribution.WithdrawDelegationRewardsMethod, c.opA.address),
	)
	require.Equal(t, owed, c.balance(recipient), "A's self-delegation is paid to its withdraw address")
	require.Zero(t, c.distributionAmount(distribution.DelegationRewardsMethod, c.opA.address, c.opA.address).Sign())
}
