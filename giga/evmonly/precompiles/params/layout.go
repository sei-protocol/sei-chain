package params

import (
	"github.com/ethereum/go-ethereum/common"
)

// Address is the params precompile's address.
var Address = common.HexToAddress("0x0000000000000000000000000000000000001013")

// Top-level slots of docs/giga-storage/ParamsStorage.sol.
const (
	slotGov          = 0
	slotStaking      = 16
	slotEVM          = 27
	slotDistribution = 37
	slotAutobahn     = 46
)

// member is a struct member's position relative to the struct's base slot.
type member struct {
	slot   uint64
	offset int
}

// ParamsStorage.Gov members.
var (
	govMaxDepositPeriod      = member{0, 0}
	govVotingPeriod          = member{0, 8}
	govExpeditedVotingPeriod = member{0, 16}
	govMinDeposit            = member{1, 0}
	govMinExpeditedDeposit   = member{2, 0}
	govQuorum                = member{3, 0}
	govThreshold             = member{4, 0}
	govVetoThreshold         = member{5, 0}
	govExpeditedQuorum       = member{6, 0}
	govExpeditedThreshold    = member{7, 0}
)

// ParamsStorage.Staking members.
var (
	stakingUnbondingTime                      = member{0, 0}
	stakingMaxValidators                      = member{0, 8}
	stakingMaxEntries                         = member{0, 12}
	stakingMaxVotingPowerRatio                = member{1, 0}
	stakingMaxVotingPowerEnforcementThreshold = member{2, 0}
	stakingCreateValidatorEnabled             = member{3, 0}
)

// ParamsStorage.EVM members.
var (
	evmMaxDynamicBaseFeeUpwardAdjustment   = member{0, 0}
	evmMaxDynamicBaseFeeDownwardAdjustment = member{1, 0}
	evmMinFeePerGas                        = member{2, 0}
	evmBaseFeeLag                          = member{3, 0}
)

// ParamsStorage.Distribution members.
var (
	distributionWithdrawAddrEnabled = member{0, 0}
	distributionDAOAddress          = member{0, 1}
)

// ParamsStorage.Autobahn members.
var (
	autobahnEpochLength   = member{0, 0}
	autobahnViewTimeout   = member{0, 8}
	autobahnRoadInterval  = member{0, 16}
	autobahnLaneRangeCap  = member{0, 24}
	autobahnLaneBufferCap = member{1, 0}
	autobahnMaxGas        = member{1, 8}
	autobahnMaxGasWanted  = member{1, 16}
	autobahnMaxTxs        = member{1, 24}
)
