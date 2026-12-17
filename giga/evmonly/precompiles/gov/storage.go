package gov

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// proposal is GovStorage.Proposal without its content, which is read and
// written separately because only submission and the proposal queries need it.
type proposal struct {
	status          int32
	isExpedited     bool
	submitTime      abevm.EvmTimestamp
	depositEndTime  abevm.EvmTimestamp
	votingStartTime abevm.EvmTimestamp
	votingEndTime   abevm.EvmTimestamp
	totalDeposit    *big.Int
	tallyYes        *big.Int
	tallyAbstain    *big.Int
	tallyNo         *big.Int
	tallyNoWithVeto *big.Int
}

// weightedVote is GovStorage.WeightedVote.
type weightedVote struct {
	option int32
	weight uint64
}

// store is GovStorage at the gov precompile's address.
type store struct {
	solstorage.Store
}

func newStore(state precompiles.State) store {
	return store{solstorage.Store{State: state, Address: Address}}
}

func at(base common.Hash, m member) common.Hash {
	return solstorage.Offset(base, m.slot)
}

// lastProposalID returns the highest proposal id assigned, or 0 if none has been.
func (s store) lastProposalID() uint64 {
	return s.Uint64(at(solstorage.Slot(slotProposalIDs), lastProposalID), lastProposalID.offset)
}

// proposalIDCount returns how many proposal ids gov has assigned.
func (s store) proposalIDCount() uint64 {
	first, last := s.startingProposalID(), s.lastProposalID()
	if last < first {
		return 0
	}
	return last - first + 1
}

// startingProposalID returns the lowest proposal id gov assigns.
func (s store) startingProposalID() uint64 {
	return max(s.Uint64(at(solstorage.Slot(slotProposalIDs), startingProposalID), startingProposalID.offset), 1)
}

func (s store) setStartingProposalID(id uint64) {
	s.SetUint64(at(solstorage.Slot(slotProposalIDs), startingProposalID), startingProposalID.offset, id)
}

// nextProposalID assigns and returns the next proposal id, failing once every
// id has been assigned.
func (s store) nextProposalID() (uint64, error) {
	last := s.lastProposalID()
	if last == math.MaxUint64 {
		return 0, errProposalIDsExhausted
	}
	id := max(last+1, s.startingProposalID())
	s.SetUint64(at(solstorage.Slot(slotProposalIDs), lastProposalID), lastProposalID.offset, id)
	return id, nil
}

// params returns gov's params from the params precompile.
func (s store) params() Params {
	return paramsFrom(chainparams.ReadGov(s.State))
}

func proposalBase(id uint64) common.Hash {
	return solstorage.MapUint64(solstorage.Slot(slotProposals), id)
}

// proposal returns the proposal with id, reporting whether it exists. A
// proposal dropped at the end of its deposit period no longer exists.
func (s store) proposal(id uint64) (proposal, bool) {
	if id < s.startingProposalID() || id > s.lastProposalID() {
		return proposal{}, false
	}
	base := proposalBase(id)
	status := s.Int32(at(base, proposalStatus), proposalStatus.offset)
	if status == 0 {
		return proposal{}, false
	}
	return proposal{
		status:          status,
		isExpedited:     s.Bool(at(base, proposalIsExpedited), proposalIsExpedited.offset),
		submitTime:      abevm.EvmTimestamp(s.Uint64(at(base, proposalSubmitTime), proposalSubmitTime.offset)),           //nolint:gosec // Preserve the stored nanosecond word.
		depositEndTime:  abevm.EvmTimestamp(s.Uint64(at(base, proposalDepositEndTime), proposalDepositEndTime.offset)),   //nolint:gosec // Preserve the stored nanosecond word.
		votingStartTime: abevm.EvmTimestamp(s.Uint64(at(base, proposalVotingStartTime), proposalVotingStartTime.offset)), //nolint:gosec // Preserve the stored nanosecond word.
		votingEndTime:   abevm.EvmTimestamp(s.Uint64(at(base, proposalVotingEndTime), proposalVotingEndTime.offset)),     //nolint:gosec // Preserve the stored nanosecond word.
		totalDeposit:    s.Uint256(at(base, proposalTotalDeposit)),
		tallyYes:        s.Uint256(at(base, proposalTallyYes)),
		tallyAbstain:    s.Uint256(at(base, proposalTallyAbstain)),
		tallyNo:         s.Uint256(at(base, proposalTallyNo)),
		tallyNoWithVeto: s.Uint256(at(base, proposalTallyNoWithVeto)),
	}, true
}

func (s store) setProposal(id uint64, p proposal) {
	base := proposalBase(id)
	s.SetInt32(at(base, proposalStatus), proposalStatus.offset, p.status)
	s.SetBool(at(base, proposalIsExpedited), proposalIsExpedited.offset, p.isExpedited)
	s.SetUint64(at(base, proposalSubmitTime), proposalSubmitTime.offset, p.submitTime.UnixNano())
	s.SetUint64(at(base, proposalDepositEndTime), proposalDepositEndTime.offset, p.depositEndTime.UnixNano())
	s.SetUint64(at(base, proposalVotingStartTime), proposalVotingStartTime.offset, p.votingStartTime.UnixNano())
	s.SetUint64(at(base, proposalVotingEndTime), proposalVotingEndTime.offset, p.votingEndTime.UnixNano())
	s.SetUint256(at(base, proposalTotalDeposit), p.totalDeposit)
	s.SetUint256(at(base, proposalTallyYes), p.tallyYes)
	s.SetUint256(at(base, proposalTallyAbstain), p.tallyAbstain)
	s.SetUint256(at(base, proposalTallyNo), p.tallyNo)
	s.SetUint256(at(base, proposalTallyNoWithVeto), p.tallyNoWithVeto)
}

// deleteProposal zeroes proposal id and its content.
func (s store) deleteProposal(id uint64) error {
	s.setProposal(id, proposal{})
	return s.setProposalContent(id, 0, nil)
}

// proposalContent returns proposal id's content type and its ABI encoding.
func (s store) proposalContent(id uint64) (uint8, []byte, error) {
	base := proposalBase(id)
	content, err := s.String(at(base, proposalContent))
	return s.Uint8(at(base, proposalContentType), proposalContentType.offset), []byte(content), err
}

// proposalContentChunks returns how many storage words beyond its head
// proposal id's content occupies.
func (s store) proposalContentChunks(id uint64) (uint64, error) {
	return s.StringChunks(at(proposalBase(id), proposalContent))
}

func (s store) setProposalContent(id uint64, contentType uint8, content []byte) error {
	base := proposalBase(id)
	s.SetUint8(at(base, proposalContentType), proposalContentType.offset, contentType)
	return s.SetString(at(base, proposalContent), string(content))
}

func voteBase(id uint64, voter common.Address) common.Hash {
	return solstorage.MapAddress(solstorage.MapUint64(solstorage.Slot(slotVotes), id), voter)
}

// vote returns voter's options on proposal id, empty when it has not voted,
// failing on a stored vote castVote could not have written.
func (s store) vote(id uint64, voter common.Address) ([]weightedVote, error) {
	base := voteBase(id, voter)
	n := s.Uint64(base, 0)
	if n > maxVoteOptions {
		return nil, fmt.Errorf("%w: %d options", errInvalidStoredVote, n)
	}
	data := solstorage.ArrayData(base)
	out := make([]weightedVote, n)
	for i := range out {
		slot := solstorage.Offset(data, uint64(i)) //nolint:gosec // i is below n
		out[i] = weightedVote{
			option: s.Int32(slot, weightedVoteOption.offset),
			weight: s.Uint64(slot, weightedVoteWeight.offset),
		}
		if !validOption(out[i].option) {
			return nil, fmt.Errorf("%w: option %d", errInvalidStoredVote, out[i].option)
		}
	}
	return out, nil
}

// setVote replaces voter's options on proposal id, zeroing elements the new
// array no longer covers.
func (s store) setVote(id uint64, voter common.Address, options []weightedVote) {
	base := voteBase(id, voter)
	old := min(s.Uint64(base, 0), maxVoteOptions)
	data := solstorage.ArrayData(base)
	for i, o := range options {
		slot := solstorage.Offset(data, uint64(i)) //nolint:gosec // i is non-negative
		s.SetWord(slot, common.Hash{})
		s.SetInt32(slot, weightedVoteOption.offset, o.option)
		s.SetUint64(slot, weightedVoteWeight.offset, o.weight)
	}
	for i := uint64(len(options)); i < old; i++ {
		s.SetWord(solstorage.Offset(data, i), common.Hash{})
	}
	s.SetWord(base, solstorage.Slot(uint64(len(options))))
}

func depositSlot(id uint64, depositor common.Address) common.Hash {
	return solstorage.MapAddress(solstorage.MapUint64(solstorage.Slot(slotDeposits), id), depositor)
}

func (s store) deposit(id uint64, depositor common.Address) *big.Int {
	return s.Uint256(depositSlot(id, depositor))
}

func (s store) setDeposit(id uint64, depositor common.Address, amount *big.Int) {
	s.SetUint256(depositSlot(id, depositor), amount)
}

func (s store) depositors(id uint64) solstorage.Set {
	return solstorage.Set{Store: s.Store, Base: solstorage.MapUint64(solstorage.Slot(slotDepositors), id)}
}

// depositorCount returns how many depositors proposal id has, failing on a
// count addDeposit could not have written.
func (s store) depositorCount(id uint64) (uint64, error) {
	n := s.depositors(id).Len()
	if n > maxDepositors {
		return 0, fmt.Errorf("%w: %d depositors", errInvalidStoredDeposits, n)
	}
	return n, nil
}

func (s store) votersByProposal(id uint64) solstorage.Set {
	return solstorage.Set{Store: s.Store, Base: solstorage.MapUint64(solstorage.Slot(slotVotersByProposal), id)}
}

// proposalQueue holds proposals by when they end, lowest id first among
// proposals ending together.
type proposalQueue struct {
	heap solstorage.Heap
}

func (s store) votingQueue() proposalQueue {
	return proposalQueue{solstorage.NewHeap(s.Store, solstorage.Slot(slotVotingQueue))}
}

func (s store) depositQueue() proposalQueue {
	return proposalQueue{solstorage.NewHeap(s.Store, solstorage.Slot(slotDepositQueue))}
}

// queueKey orders a proposal queue by end time, then id.
func queueKey(end abevm.EvmTimestamp, id uint64) common.Hash {
	var key common.Hash
	binary.BigEndian.PutUint64(key[16:24], end.UnixNano())
	binary.BigEndian.PutUint64(key[24:], id)
	return key
}

func (q proposalQueue) Len() uint64 {
	return q.heap.Len()
}

// id returns the proposal id at index i of the queue, which must be below Len.
func (q proposalQueue) id(i uint64) uint64 {
	return solstorage.MemberUint64(q.heap.At(i))
}

func (q proposalQueue) contains(id uint64, end abevm.EvmTimestamp) bool {
	return q.heap.Contains(queueKey(end, id))
}

func (q proposalQueue) add(id uint64, end abevm.EvmTimestamp) {
	q.heap.Push(queueKey(end, id))
}

func (q proposalQueue) remove(id uint64, end abevm.EvmTimestamp) {
	q.heap.Remove(queueKey(end, id))
}

// popHead removes the queue's first entry by its position alone.
func (q proposalQueue) popHead() {
	q.heap.PopMin()
}

// due returns the id and end time of the queued proposal that ends first,
// lowest id first, if it ends at or before now.
func (q proposalQueue) due(now abevm.EvmTimestamp) (id uint64, end abevm.EvmTimestamp, ok bool) {
	if q.Len() == 0 {
		return 0, 0, false
	}
	key := q.heap.At(0)
	nanos := binary.BigEndian.Uint64(key[16:24])
	if nanos > now.UnixNano() {
		return 0, 0, false
	}
	return solstorage.MemberUint64(key), abevm.EvmTimestamp(nanos), true //nolint:gosec // A due timestamp fits in the block time range.
}

// tallyState is a tally in progress, in 1e18-scaled voting power, and the
// held electorate it weighs once counting.
type tallyState struct {
	results    map[int32]*big.Int
	power      *big.Int
	counting   bool
	electorate uint64
}

func tallyBase(id uint64) common.Hash {
	return solstorage.MapUint64(solstorage.Slot(slotTallies), id)
}

func (s store) tally(id uint64) tallyState {
	base := tallyBase(id)
	return tallyState{
		results: map[int32]*big.Int{
			OptionYes:        s.Uint256(at(base, tallyYes)),
			OptionAbstain:    s.Uint256(at(base, tallyAbstain)),
			OptionNo:         s.Uint256(at(base, tallyNo)),
			OptionNoWithVeto: s.Uint256(at(base, tallyNoWithVeto)),
		},
		power:      s.Uint256(at(base, tallyPower)),
		counting:   s.tallyCounting(id),
		electorate: s.Uint64(at(base, tallyElectorate), tallyElectorate.offset),
	}
}

func (s store) setTally(id uint64, t tallyState) {
	base := tallyBase(id)
	s.SetUint256(at(base, tallyYes), t.results[OptionYes])
	s.SetUint256(at(base, tallyAbstain), t.results[OptionAbstain])
	s.SetUint256(at(base, tallyNo), t.results[OptionNo])
	s.SetUint256(at(base, tallyNoWithVeto), t.results[OptionNoWithVeto])
	s.SetUint256(at(base, tallyPower), t.power)
	s.SetBool(at(base, tallyCounting), tallyCounting.offset, t.counting)
	s.SetUint64(at(base, tallyElectorate), tallyElectorate.offset, t.electorate)
}

// tallyCounting reports whether proposal id's votes are being counted.
func (s store) tallyCounting(id uint64) bool {
	return s.Bool(at(tallyBase(id), tallyCounting), tallyCounting.offset)
}

func tallyDeductionSlot(id uint64, validator common.Address) common.Hash {
	return solstorage.MapAddress(solstorage.MapUint64(solstorage.Slot(slotTallyDeductions), id), validator)
}

// tallyDeduction returns validator's delegator shares whose delegators voted
// on proposal id themselves, as counted so far.
func (s store) tallyDeduction(id uint64, validator common.Address) *big.Int {
	return s.Uint256(tallyDeductionSlot(id, validator))
}

func (s store) setTallyDeduction(id uint64, validator common.Address, shares *big.Int) {
	s.SetUint256(tallyDeductionSlot(id, validator), shares)
}

// heldElectorates returns the ids of the electorates gov holds, first through
// last, oldest first; it holds none when first is past last.
func (s store) heldElectorates() (first, last uint64) {
	slot := solstorage.Slot(slotElectorateIDs)
	released := s.Uint64(at(slot, releasedElectorates), releasedElectorates.offset)
	return released + 1, s.Uint64(at(slot, capturedElectorates), capturedElectorates.offset)
}

func electorateBase(k uint64) common.Hash {
	return solstorage.MapUint64(solstorage.Slot(slotElectorates), k)
}

func electorateValidatorBase(k uint64, operator common.Address) common.Hash {
	return solstorage.MapAddress(at(electorateBase(k), electorateValidators), operator)
}

// captureElectorate stores snap as the newest held electorate, holding until
// the stake may change, and returns its id.
func (s store) captureElectorate(snap electorateSnapshot) uint64 {
	slot := solstorage.Slot(slotElectorateIDs)
	k := s.Uint64(at(slot, capturedElectorates), capturedElectorates.offset) + 1
	operators := at(electorateBase(k), electorateOperators)
	data := solstorage.ArrayData(operators)
	for i, v := range snap.validators {
		s.SetWord(solstorage.Offset(data, uint64(i)), common.BytesToHash(v.Operator[:])) //nolint:gosec // i is non-negative
		base := electorateValidatorBase(k, v.Operator)
		s.SetUint256(at(base, tallyValidatorBondedTokens), v.BondedTokens)
		s.SetUint256(at(base, tallyValidatorDelegatorShares), v.DelegatorShares)
	}
	s.SetWord(operators, solstorage.Slot(uint64(len(snap.validators))))
	s.SetUint64(at(slot, capturedElectorates), capturedElectorates.offset, k)
	return k
}

// electorateOperators returns electorate k's validators, failing when it holds
// more than an electorate can.
func (s store) electorateOperators(k uint64) ([]common.Address, error) {
	base := at(electorateBase(k), electorateOperators)
	n := s.Uint64(base, 0)
	if n > maxElectorate {
		return nil, fmt.Errorf("%w: electorate %d holds %d validators", errInvalidStoredElectorate, k, n)
	}
	data := solstorage.ArrayData(base)
	operators := make([]common.Address, n)
	for i := range operators {
		operators[i] = s.AddressAt(solstorage.Offset(data, uint64(i)), 0) //nolint:gosec // i is below n
	}
	return operators, nil
}

// electorate returns held electorate k, failing when gov does not hold it or
// it holds more validators than an electorate can.
func (s store) electorate(k uint64) (electorateSnapshot, error) {
	if first, last := s.heldElectorates(); k < first || k > last {
		return electorateSnapshot{}, fmt.Errorf("%w: electorate %d is not held", errInvalidStoredElectorate, k)
	}
	operators, err := s.electorateOperators(k)
	if err != nil {
		return electorateSnapshot{}, err
	}
	validators := make([]Validator, len(operators))
	for i, operator := range operators {
		base := electorateValidatorBase(k, operator)
		validators[i] = Validator{
			Operator:        operator,
			BondedTokens:    s.Uint256(at(base, tallyValidatorBondedTokens)),
			DelegatorShares: s.Uint256(at(base, tallyValidatorDelegatorShares)),
		}
	}
	snap := newElectorateSnapshot(validators)
	snap.id = k
	return snap, nil
}

// inElectorate reports whether operator is a validator of electorate k.
func (s store) inElectorate(k uint64, operator common.Address) bool {
	return s.Uint256(at(electorateValidatorBase(k, operator), tallyValidatorDelegatorShares)).Sign() != 0
}

// electorateUntil returns the time of the last block electorate k holds
// through, or 0 while it still holds.
func (s store) electorateUntil(k uint64) abevm.EvmTimestamp {
	return abevm.EvmTimestamp(s.Uint64(at(electorateBase(k), electorateUntil), electorateUntil.offset)) //nolint:gosec // This slot holds a block timestamp.
}

func (s store) setElectorateUntil(k uint64, until abevm.EvmTimestamp) {
	s.SetUint64(at(electorateBase(k), electorateUntil), electorateUntil.offset, until.UnixNano())
}

// clearElectorate zeroes electorate k, holding operators, and releases it
// along with every electorate older than it.
func (s store) clearElectorate(k uint64, operators []common.Address) {
	base := electorateBase(k)
	data := solstorage.ArrayData(at(base, electorateOperators))
	for i, operator := range operators {
		s.SetWord(solstorage.Offset(data, uint64(i)), common.Hash{}) //nolint:gosec // i is non-negative
		v := electorateValidatorBase(k, operator)
		s.SetUint256(at(v, tallyValidatorBondedTokens), nil)
		s.SetUint256(at(v, tallyValidatorDelegatorShares), nil)
	}
	s.SetWord(at(base, electorateOperators), common.Hash{})
	s.SetWord(at(base, electorateUntil), common.Hash{})
	s.setReleasedElectorates(k)
}

// setReleasedElectorates releases every electorate up to and including k.
func (s store) setReleasedElectorates(k uint64) {
	s.SetUint64(at(solstorage.Slot(slotElectorateIDs), releasedElectorates), releasedElectorates.offset, k)
}

// frozenDelegators is the delegators with a delegation frozen in electorate k.
func (s store) frozenDelegators(k uint64) solstorage.Set {
	return solstorage.Set{Store: s.Store, Base: at(electorateBase(k), electorateDelegators)}
}

// frozenValidators is the validators whose delegation from delegator staking
// changed after electorate k's last block.
func (s store) frozenValidators(k uint64, delegator common.Address) solstorage.Set {
	return solstorage.Set{Store: s.Store, Base: solstorage.MapAddress(at(electorateBase(k), electorateFrozenValidators), delegator)}
}

func frozenSharesSlot(k uint64, delegator, validator common.Address) common.Hash {
	return solstorage.MapAddress(solstorage.MapAddress(at(electorateBase(k), electorateFrozenShares), delegator), validator)
}

// frozenShares returns delegator's shares in validator through electorate k's
// last block, as recorded when staking changed them.
func (s store) frozenShares(k uint64, delegator, validator common.Address) *big.Int {
	return s.Uint256(frozenSharesSlot(k, delegator, validator))
}

func (s store) setFrozenShares(k uint64, delegator, validator common.Address, shares *big.Int) {
	s.SetUint256(frozenSharesSlot(k, delegator, validator), shares)
}
