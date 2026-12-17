package gov

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// Proposal statuses, numbered as x/gov's ProposalStatus.
const (
	StatusDepositPeriod int32 = 1
	StatusVotingPeriod  int32 = 2
	StatusPassed        int32 = 3
	StatusRejected      int32 = 4
	StatusFailed        int32 = 5
)

// Vote options, numbered as x/gov's VoteOption.
const (
	OptionYes        int32 = 1
	OptionAbstain    int32 = 2
	OptionNo         int32 = 3
	OptionNoWithVeto int32 = 4
)

const maxVoteOptions = 4

var (
	errUnknownProposal      = errors.New("unknown proposal")
	errInactiveProposal     = errors.New("inactive proposal")
	errInvalidVote          = errors.New("invalid vote option")
	errZeroDeposit          = errors.New("set `value` field to non-zero to deposit fund")
	errWeiRemainder         = errors.New("selected precompile function does not allow payment with non-zero wei remainder")
	errTooManyDepositors    = errors.New("proposal has the most depositors allowed")
	errDepositTooSmall      = errors.New("deposit is too small")
	errProposalIDsExhausted = errors.New("every proposal id has been assigned")
)

// maxDepositors is the most distinct depositors a proposal may have.
const maxDepositors = 200

// depositorShare is the least a depositor's first deposit may be: the minimum
// deposit split across maxDepositors, rounded up to whole usei, so a proposal
// with every depositor slot taken has reached its minimum deposit.
func depositorShare(params Params, expedited bool) *big.Int {
	usei := new(big.Int).Quo(minDeposit(params, expedited), weiPerUsei)
	usei.Add(usei, big.NewInt(maxDepositors-1)).Quo(usei, big.NewInt(maxDepositors))
	return usei.Mul(usei, weiPerUsei)
}

func (p Precompile) vote(ctx *precompiles.Context, s store, method *abi.Method, args []interface{}) ([]byte, error) {
	id := args[0].(uint64)
	option := args[1].(int32)
	if err := castVote(ctx, s, id, []weightedVote{{option: option, weight: decOne}}); err != nil {
		return nil, err
	}
	return method.Outputs.Pack(true)
}

func (p Precompile) voteWeighted(ctx *precompiles.Context, s store, method *abi.Method, args []interface{}) ([]byte, error) {
	id := args[0].(uint64)
	raw := weightedOptionsArg(args[1])
	options := make([]weightedVote, len(raw))
	for i, o := range raw {
		options[i] = weightedVote{option: o.Option, weight: o.Weight.Uint64()}
	}
	if err := castVote(ctx, s, id, options); err != nil {
		return nil, err
	}
	return method.Outputs.Pack(true)
}

// castVote records options as the caller's vote on proposal id, replacing any
// earlier vote.
func castVote(ctx *precompiles.Context, s store, id uint64, options []weightedVote) error {
	prop, ok := s.proposal(id)
	if !ok {
		return fmt.Errorf("%w: %d", errUnknownProposal, id)
	}
	if !votingOpen(s, id, prop, ctx.Block.Timestamp) {
		return fmt.Errorf("%w: %d", errInactiveProposal, id)
	}
	s.setVote(id, ctx.Caller, options)
	s.votersByProposal(id).Add(solstorage.AddressKey(ctx.Caller))
	return emit(ctx, ProposalVoteEvent, []common.Hash{idTopic(id), addressTopic(ctx.Caller)}, voteData(id, ctx.Caller, options).Options)
}

func (p Precompile) deposit(ctx *precompiles.Context, s store, method *abi.Method, args []interface{}) ([]byte, error) {
	id := args[0].(uint64)
	amount, err := depositAmount(ctx.ApparentValue)
	if err != nil {
		return nil, err
	}
	if amount.Sign() == 0 {
		return nil, errZeroDeposit
	}
	prop, ok := s.proposal(id)
	if !ok {
		return nil, fmt.Errorf("%w: %d", errUnknownProposal, id)
	}
	if _, err := addDeposit(ctx, s, s.params(), id, prop, amount); err != nil {
		return nil, err
	}
	return method.Outputs.Pack(true)
}

func (p Precompile) submitTextProposal(ctx *precompiles.Context, s store, method *abi.Method, args []interface{}) ([]byte, error) {
	content := textContent{Title: args[0].(string), Description: args[1].(string), IsExpedited: args[2].(bool)}
	return submit(ctx, s, method, content, content.IsExpedited)
}

func (p Precompile) submitParamChangeProposal(ctx *precompiles.Context, s store, method *abi.Method, args []interface{}) ([]byte, error) {
	content := paramChangeContent{Title: args[0].(string), Description: args[1].(string), IsExpedited: args[2].(bool), Changes: paramChangesArg(args[3])}
	return submit(ctx, s, method, content, content.IsExpedited)
}

func (p Precompile) submitSoftwareUpgradeProposal(ctx *precompiles.Context, s store, method *abi.Method, args []interface{}) ([]byte, error) {
	content := softwareUpgradeContent{Title: args[0].(string), Description: args[1].(string), IsExpedited: args[2].(bool), Plan: upgradePlanArg(args[3])}
	return submit(ctx, s, method, content, content.IsExpedited)
}

func (p Precompile) submitCancelSoftwareUpgradeProposal(ctx *precompiles.Context, s store, method *abi.Method, args []interface{}) ([]byte, error) {
	content := cancelSoftwareUpgradeContent{Title: args[0].(string), Description: args[1].(string), IsExpedited: args[2].(bool), Name: args[3].(string)}
	return submit(ctx, s, method, content, content.IsExpedited)
}

// submit creates a proposal of content and returns its packed id. It reverts
// when content encodes to more than maxContentLength bytes.
func submit(ctx *precompiles.Context, s store, method *abi.Method, content govContent, isExpedited bool) ([]byte, error) {
	contentType, encoded := encodeContent(content)
	if len(encoded) > maxContentLength {
		return precompiles.Revert(fmt.Sprintf("%v: %d bytes encoded, max %d", errContentTooLong, len(encoded), maxContentLength))
	}
	id, err := createProposal(ctx, s, content, contentType, encoded, isExpedited)
	if err != nil {
		return nil, err
	}
	return method.Outputs.Pack(id)
}

// createProposal checks content against state, assigns the proposal an id,
// stores contentType and encoded as its content, opens its deposit period, and
// deposits the call's value on it.
func createProposal(ctx *precompiles.Context, s store, content govContent, contentType uint8, encoded []byte, isExpedited bool) (uint64, error) {
	if err := content.validate(ctx.Block, s); err != nil {
		return 0, err
	}
	amount, err := depositAmount(ctx.ApparentValue)
	if err != nil {
		return 0, err
	}

	params := s.params()
	id, err := s.nextProposalID()
	if err != nil {
		return 0, err
	}
	depositEnd, err := ctx.Block.Timestamp.AddNanoseconds(params.MaxDepositPeriod)
	if err != nil {
		return 0, err
	}
	prop := proposal{
		status:          StatusDepositPeriod,
		isExpedited:     isExpedited,
		submitTime:      ctx.Block.Timestamp,
		depositEndTime:  depositEnd,
		totalDeposit:    new(big.Int),
		tallyYes:        new(big.Int),
		tallyAbstain:    new(big.Int),
		tallyNo:         new(big.Int),
		tallyNoWithVeto: new(big.Int),
	}
	s.setProposal(id, prop)
	if err := s.setProposalContent(id, contentType, encoded); err != nil {
		return 0, err
	}
	s.depositQueue().add(id, prop.depositEndTime)

	votingStarted := false
	if amount.Sign() > 0 {
		if votingStarted, err = addDeposit(ctx, s, params, id, prop, amount); err != nil {
			return 0, err
		}
	}
	return id, emit(ctx, SubmitProposalEvent, []common.Hash{idTopic(id), addressTopic(ctx.Caller)}, contentType, votingStarted)
}

// addDeposit moves amount from the precompile's balance into escrow, credits it
// to the caller on proposal id, and opens voting once the minimum is reached,
// reporting whether it did.
func addDeposit(ctx *precompiles.Context, s store, params Params, id uint64, prop proposal, amount *big.Int) (bool, error) {
	switch {
	case prop.status == StatusDepositPeriod && ctx.Block.Timestamp.UnixNano() <= prop.depositEndTime.UnixNano():
	case votingOpen(s, id, prop, ctx.Block.Timestamp):
	default:
		return false, fmt.Errorf("%w: %d", errInactiveProposal, id)
	}
	depositors := s.depositors(id)
	if !depositors.Contains(solstorage.AddressKey(ctx.Caller)) {
		if depositors.Len() >= maxDepositors {
			return false, fmt.Errorf("%w: %d", errTooManyDepositors, id)
		}
		if share := depositorShare(params, prop.isExpedited); amount.Cmp(share) < 0 {
			return false, fmt.Errorf("%w: a first deposit must be at least %s wei", errDepositTooSmall, share)
		}
	}
	if err := ctx.State.SubBalance(ctx.Address, amount); err != nil {
		return false, err
	}
	ctx.State.AddBalance(DepositEscrow, amount)

	prop.totalDeposit = new(big.Int).Add(prop.totalDeposit, amount)
	votingStarted := prop.status == StatusDepositPeriod && prop.totalDeposit.Cmp(minDeposit(params, prop.isExpedited)) >= 0
	if votingStarted {
		if err := activateVotingPeriod(ctx.Block.Timestamp, s, params, id, &prop); err != nil {
			return false, err
		}
	}
	s.setProposal(id, prop)

	s.setDeposit(id, ctx.Caller, new(big.Int).Add(s.deposit(id, ctx.Caller), amount))
	depositors.Add(solstorage.AddressKey(ctx.Caller))
	return votingStarted, emit(ctx, ProposalDepositEvent, []common.Hash{idTopic(id), addressTopic(ctx.Caller)}, amount, votingStarted)
}

func activateVotingPeriod(now abevm.EvmTimestamp, s store, params Params, id uint64, prop *proposal) error {
	period := params.VotingPeriod
	if prop.isExpedited {
		period = params.ExpeditedVotingPeriod
	}
	end, err := now.AddNanoseconds(period)
	if err != nil {
		return err
	}
	prop.status = StatusVotingPeriod
	prop.votingStartTime = now
	prop.votingEndTime = end
	s.depositQueue().remove(id, prop.depositEndTime)
	s.votingQueue().add(id, prop.votingEndTime)
	return nil
}

// votingOpen reports whether proposal id takes votes and deposits for voting at now.
func votingOpen(s store, id uint64, prop proposal, now abevm.EvmTimestamp) bool {
	return prop.status == StatusVotingPeriod && now.UnixNano() <= prop.votingEndTime.UnixNano() && !s.tallyCounting(id)
}

func minDeposit(params Params, expedited bool) *big.Int {
	if expedited {
		return params.MinExpeditedDeposit
	}
	return params.MinDeposit
}

// depositAmount returns value in wei, rejecting amounts that are not whole usei.
func depositAmount(value *big.Int) (*big.Int, error) {
	if value == nil {
		return new(big.Int), nil
	}
	if new(big.Int).Mod(value, weiPerUsei).Sign() != 0 {
		return nil, fmt.Errorf("%w: received %s", errWeiRemainder, value)
	}
	return value, nil
}

func validOption(option int32) bool {
	return option >= OptionYes && option <= OptionNoWithVeto
}

// emit logs event name with the indexed topics after its signature and data as
// its non-indexed fields.
func emit(ctx *precompiles.Context, name string, indexed []common.Hash, data ...interface{}) error {
	event := ABI.Events[name]
	bz, err := event.Inputs.NonIndexed().Pack(data...)
	if err != nil {
		return err
	}
	ctx.Logs.AddLog(&ethtypes.Log{Address: ctx.Address, Topics: append([]common.Hash{event.ID}, indexed...), Data: bz})
	return nil
}

func idTopic(id uint64) common.Hash {
	return common.BigToHash(new(big.Int).SetUint64(id))
}

func addressTopic(a common.Address) common.Hash {
	return common.BytesToHash(a[:])
}
