// SPDX-License-Identifier: MIT
pragma solidity 0.8.30;

import "giga-precompiles/gov/Gov.sol";

/// @notice Storage schema of the evmonly gov precompile (0x1006), held as that
/// address's contract storage.
/// @dev Gov's params are `ParamsStorage.gov`, in the params precompile's
/// storage. Deposited funds sit in the balance of a derived escrow address
/// (`DepositEscrow` in `gov/layout.go`); `deposits` holds each depositor's
/// amount. The content structs a proposal stores are declared in `Gov.sol`.
contract GovStorage {
    struct WeightedVote {
        int32 option;
        uint64 weight; // 1e18-scaled; a simple vote is a one-entry array at weight 1e18
    }

    struct Proposal {
        int32 status;
        bool isExpedited;
        uint8 contentType; // 0: TextContent, 1: SoftwareUpgradeContent, 2: CancelSoftwareUpgradeContent, 3: ParamChangeContent
        uint64 submitTime; // Unix nanoseconds, as are the other times
        uint64 depositEndTime;
        uint64 votingStartTime;
        uint64 votingEndTime;
        uint256 totalDeposit;
        uint256 tallyYes;
        uint256 tallyAbstain;
        uint256 tallyNo;
        uint256 tallyNoWithVeto;
        bytes content; // abi.encode of the contentType struct
        uint256[4] __gap;
    }

    /// @dev Distinct addresses. positions holds each value's 1-based index in
    /// values, 0 when absent; a removal moves the last value into the gap.
    struct AddressSet {
        address[] values;
        mapping(address => uint256) positions;
    }

    /// @dev A min-heap of `endTime << 64 | proposalId` keys, so its root is the
    /// proposal that ends first, lowest id first. positions holds each key's
    /// 1-based index in keys, as AddressSet's does.
    struct ProposalQueue {
        uint256[] keys;
        mapping(uint256 => uint256) positions;
    }

    /// @dev A bonded validator as a tally weighs it.
    struct TallyValidator {
        uint256 bondedTokens;
        uint256 delegatorShares; // nonzero for every validator an electorate holds
    }

    /// @dev The stake that tallies weigh votes by, as it stood from the block
    /// gov captured it in through `until`. Every proposal whose voting ended in
    /// that span weighs it.
    struct Electorate {
        uint64 until; // Unix nanoseconds of the last block it holds through; 0 until the stake may change
        address[] operators; // bonded validators, in the electorate's order; at most 100
        mapping(address => TallyValidator) validators; // operator =>
        AddressSet delegators; // delegators with a frozen delegation
        mapping(address => AddressSet) frozenValidators; // delegator => validators whose delegation staking changed after `until`
        mapping(address => mapping(address => uint256)) frozenShares; // delegator => validator => shares through `until`
    }

    /// @dev A tally in progress: 1e18-scaled voting power counted so far from
    /// voters' own delegations. Validators' own votes are added when it finishes.
    struct Tally {
        uint256 yes;
        uint256 abstain;
        uint256 no;
        uint256 noWithVeto;
        uint256 power;
        bool counting;
        uint64 electorate; // id of the Electorate it weighs, once counting
    }

    uint64 internal lastProposalId; // highest id assigned; 0 before the first proposal
    uint64 internal startingProposalId; // first id to assign; 0 means 1

    mapping(uint64 => Proposal) internal proposals;
    mapping(uint64 => mapping(address => WeightedVote[])) internal votes; // proposalId => voter => options
    mapping(uint64 => mapping(address => uint256)) internal deposits; // proposalId => depositor => cumulative

    mapping(uint64 => AddressSet) internal depositors; // proposalId => distinct depositors, at most maxDepositors

    ProposalQueue internal votingQueue; // proposals pending a voting-period end
    ProposalQueue internal depositQueue; // proposals pending a deposit-period end

    mapping(uint64 => AddressSet) internal votersByProposal; // proposalId => distinct voters

    mapping(uint64 => Tally) internal tallies; // proposalId => tally in progress
    mapping(uint64 => mapping(address => uint256)) internal tallyDeductions; // proposalId => validator => shares whose delegators voted

    uint64 internal capturedElectorates; // electorates captured, and the newest's id
    uint64 internal releasedElectorates; // electorates released, oldest first; ids above it are held
    mapping(uint64 => Electorate) internal electorates; // id => electorate
}
