// SPDX-License-Identifier: MIT
pragma solidity 0.8.30;

/// @notice Storage schema of the evmonly params precompile (0x1013), held as that
/// address's contract storage. Each subspace is one struct at a fixed slot, and
/// each declared param is one field of it, commented with its flat key.
/// @dev Values by V2 type:
/// - Dec: uint256, fixed point with 18 decimal places (1e18 is 1).
/// - Duration: uint64 nanoseconds.
/// - Coins: uint256 wei, a whole number of usei; only the usei denom exists.
/// - Int: uint256.
/// - uint32: uint32.
/// - bool: bool.
/// - Address: address, for a param that has no V2 counterpart.
/// Other V2 types have no stored form until a param needs one.
///
/// Once a public network runs this, the layout only grows: a new param takes
/// slots from its struct's `__gap`, a new subspace is appended as a new state
/// variable, and a retired param keeps its slot.
contract ParamsStorage {
    /// @dev x/gov's depositparams, votingparams and tallyparams.
    struct Gov {
        uint64 maxDepositPeriod; // depositparams.max_deposit_period
        uint64 votingPeriod; // votingparams.voting_period
        uint64 expeditedVotingPeriod; // votingparams.expedited_voting_period
        uint256 minDeposit; // depositparams.min_deposit
        uint256 minExpeditedDeposit; // depositparams.min_expedited_deposit
        uint256 quorum; // tallyparams.quorum
        uint256 threshold; // tallyparams.threshold
        uint256 vetoThreshold; // tallyparams.veto_threshold
        uint256 expeditedQuorum; // tallyparams.expedited_quorum
        uint256 expeditedThreshold; // tallyparams.expedited_threshold
        uint256[8] __gap;
    }

    /// @dev x/staking's params, and CreateValidatorEnabled, which V2 lacks. The enforcement
    /// threshold is consensus power.
    struct Staking {
        uint64 unbondingTime; // UnbondingTime
        uint32 maxValidators; // MaxValidators
        uint32 maxEntries; // MaxEntries
        uint256 maxVotingPowerRatio; // MaxVotingPower
        uint256 maxVotingPowerEnforcementThreshold; // MaxVotingPowerEnforcementThreshold
        bool createValidatorEnabled; // CreateValidatorEnabled
        uint256[7] __gap;
    }

    /// @dev The params that set the base fee: x/evm's, and KeyBaseFeeLag, which V2 lacks. V2's
    /// KeyTargetGasUsedPerBlock has no field: the target is half the block gas limit, so only
    /// the gas limit moves it.
    struct EVM {
        uint256 maxDynamicBaseFeeUpwardAdjustment; // KeyMaxDynamicBaseFeeUpwardAdjustment
        uint256 maxDynamicBaseFeeDownwardAdjustment; // KeyMaxDynamicBaseFeeDownwardAdjustment
        uint256 minFeePerGas; // KeyMinFeePerGas
        uint32 baseFeeLag; // KeyBaseFeeLag
        uint256[6] __gap;
    }

    /// @dev x/distribution's withdrawaddrenabled, and the DAO address that
    /// receives the fees and rewards not paid to validators.
    struct Distribution {
        bool withdrawAddrEnabled; // withdrawaddrenabled
        address daoAddress; // daoaddress
        uint256[8] __gap;
    }

    /// @dev Autobahn consensus epoch parameters.
    struct Autobahn {
        uint64 epochLength; // epoch_length (road blocks per epoch)
        uint64 viewTimeout; // view_timeout (nanoseconds)
        uint64 roadInterval; // road_interval (nanoseconds)
        uint64 laneRangeCap; // lane_range_cap (lane blocks per lane per road block)
        uint64 laneBufferCap; // lane_buffer_cap (buffered lane blocks per lane)
        uint64 maxGas; // max_gas (gas per lane block)
        uint64 maxGasWanted; // max_gas_wanted (gas per lane block)
        uint64 maxTxs; // max_txs (transactions per lane block)
        uint256[8] __gap;
    }

    Gov internal gov; // subspace "gov"
    Staking internal staking; // subspace "staking"
    EVM internal evm; // subspace "evm"
    Distribution internal distribution; // subspace "distribution"
    Autobahn internal autobahn; // subspace "autobahn"
}
