package gov

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
)

// paramChange is the ABI tuple submitParamChangeProposal takes.
type paramChange struct {
	Subspace string
	Key      string
	Value    []byte
}

func uintValue(v uint64) []byte {
	return common.BigToHash(new(big.Int).SetUint64(v)).Bytes()
}

func secondsValue(s uint64) []byte {
	return uintValue(s * second)
}

func (h *harness) submitParamChange(expedited bool, changes ...paramChange) (uint64, error) {
	values, err := h.call(alice, callOpts{value: usei(10)}, SubmitParamChangeProposalMethod, "t", "d", expedited, changes)
	if err != nil {
		return 0, err
	}
	return values[0].(uint64), nil
}

// passID votes proposal id through and ends its voting period.
func (h *harness) passID(id uint64) {
	for _, voter := range []common.Address{alice, bob, carol} {
		h.vote(voter, id, OptionYes)
	}
	h.time += newStore(h.state).params().VotingPeriod
	h.endBlock(1)
}

func TestTypedParamChangeAppliesWhenPassed(t *testing.T) {
	h := newElectedHarness(t, equalElectorate)
	id, err := h.submitParamChange(false,
		paramChange{"gov", "votingparams.voting_period", secondsValue(300)},
		paramChange{"gov", "tallyparams.quorum", uintValue(400_000_000_000_000_000)},
	)
	require.NoError(t, err)
	require.Equal(t, testParams, newStore(h.state).params(), "nothing changes before the proposal passes")

	h.passID(id)
	require.Equal(t, StatusPassed, h.status(id))
	want := testParams
	want.VotingPeriod = 300 * second
	want.Quorum = 400_000_000_000_000_000
	require.Equal(t, want, newStore(h.state).params())

	next := h.open(textProposal, usei(10))
	require.Equal(t, h.time+300*second, h.proposal(next).VotingEndTime, "later proposals use the new voting period")
}

func TestParamChangeContentIsStored(t *testing.T) {
	h := newHarness(t)
	changes := []paramChange{
		{"gov", "votingparams.voting_period", secondsValue(300)},
		{"gov", "tallyparams.quorum", uintValue(400_000_000_000_000_000)},
	}
	id, err := h.submitParamChange(true, changes...)
	require.NoError(t, err)
	got := h.proposal(id)
	require.True(t, got.IsExpedited)
	content, err := decodeContent(got.ContentType, got.Content)
	require.NoError(t, err)
	require.Equal(t, paramChangeContent{Title: "t", Description: "d", IsExpedited: true, Changes: []chainparams.Change{
		chainparams.Change(changes[0]), chainparams.Change(changes[1]),
	}}, content)
}

func TestParamChangeFailingAtExecutionChangesNothing(t *testing.T) {
	h := newElectedHarness(t, equalElectorate)
	raised, err := h.submitParamChange(false, paramChange{"gov", "tallyparams.quorum", uintValue(600_000_000_000_000_000)})
	require.NoError(t, err)
	lowered, err := h.submitParamChange(false, paramChange{"gov", "tallyparams.expedited_quorum", uintValue(500_000_000_000_000_000)})
	require.NoError(t, err, "valid against the params at submission")
	for _, id := range []uint64{raised, lowered} {
		for _, voter := range []common.Address{alice, bob, carol} {
			h.vote(voter, id, OptionYes)
		}
	}
	h.time += testParams.VotingPeriod
	h.endBlock(1)

	require.Equal(t, StatusPassed, h.status(raised))
	require.Equal(t, StatusFailed, h.status(lowered), "expedited quorum is no longer above the quorum")
	want := testParams
	want.Quorum = 600_000_000_000_000_000
	require.Equal(t, want, newStore(h.state).params())
}

func TestSubmitRejectsInvalidParamChanges(t *testing.T) {
	h := newHarness(t)
	for name, changes := range map[string][]paramChange{
		"none":                {},
		"undeclared subspace": {{"baseapp", "TimeoutParams", uintValue(1)}},
		"undeclared key":      {{"gov", "votingparams", secondsValue(1)}},
		"short value":         {{"gov", "votingparams.voting_period", []byte{1}}},
		"duration overflow":   {{"gov", "votingparams.voting_period", common.BigToHash(new(big.Int).Lsh(big.NewInt(1), 64)).Bytes()}},
		"below the floor":     {{"gov", "votingparams.voting_period", secondsValue(299)}},
	} {
		_, err := h.submitParamChange(false, changes...)
		require.ErrorIs(t, err, vm.ErrExecutionReverted, name)
	}
	_, err := h.submitParamChange(false, paramChange{"gov", "votingparams.expedited_voting_period", uintValue(testParams.VotingPeriod)})
	require.Error(t, err, "fails validation against the current params")
	require.NotErrorIs(t, err, vm.ErrExecutionReverted, "a check that needs state fails without a revert")
	_, err = h.call(alice, callOpts{}, SubmitParamChangeProposalMethod, "", "d", false,
		[]paramChange{{"gov", "votingparams.voting_period", secondsValue(300)}})
	requireReverts(t, err, errMissingText)
	require.Zero(t, newStore(h.state).lastProposalID())
}

func TestParamsReadThroughTheParamsPrecompile(t *testing.T) {
	state := newMemState()
	require.NoError(t, SetParams(state, testParams))
	stored := chainparams.ReadGov(state)
	require.Equal(t, testParams.VotingPeriod, stored.VotingPeriod)
	require.Equal(t, usei(10), stored.MinDeposit, "wei")

	stored.VotingPeriod = 1_500_000_001
	stored.ExpeditedVotingPeriod = 1_000_000_000
	state = newMemState()
	require.NoError(t, chainparams.WriteGov(state, stored))
	require.Equal(t, uint64(1_500_000_001), newStore(state).params().VotingPeriod, "nanoseconds, unrounded")
}

// TestSettleCostCoversEachParamChange checks that the content words settleCost
// charges cover what applying the changes does: reading the gov subspace, one
// word per param, and writing one word per change.
func TestSettleCostCoversEachParamChange(t *testing.T) {
	all := []paramChange{
		{"gov", "votingparams.voting_period", secondsValue(300)},
		{"gov", "votingparams.expedited_voting_period", secondsValue(60)},
		{"gov", "tallyparams.quorum", uintValue(400_000_000_000_000_000)},
	}
	var govParams uint64
	for _, k := range chainparams.Keys() {
		if k.Subspace == "gov" {
			govParams++
		}
	}
	for n := 1; n <= len(all); n++ {
		h := newHarness(t)
		id, err := h.submitParamChange(false, all[:n]...)
		require.NoError(t, err)
		require.GreaterOrEqual(t, must(newStore(h.state).proposalContentChunks(id)), govParams+uint64(n),
			"%d changes: the content words settleCost charges cover the subspace read and each write", n)
	}
}

// TestAParamChangeGovernsLaterProposalsInTheSameEndBlock pins that EndBlock
// reads params for each proposal it settles: a quorum raised by a proposal that
// settles first decides a proposal settled after it in the same EndBlock.
func TestAParamChangeGovernsLaterProposalsInTheSameEndBlock(t *testing.T) {
	for name, changeFirst := range map[string]bool{"change settles first": true, "change settles second": false} {
		h := newElectedHarness(t, equalElectorate)
		raiseQuorum := func() uint64 {
			id, err := h.submitParamChange(false,
				paramChange{"gov", "tallyparams.quorum", uintValue(800_000_000_000_000_000)},
				paramChange{"gov", "tallyparams.expedited_quorum", uintValue(900_000_000_000_000_000)},
			)
			require.NoError(t, err)
			for _, voter := range []common.Address{alice, bob, carol} {
				h.vote(voter, id, OptionYes)
			}
			return id
		}
		twoThirdsTurnout := func() uint64 {
			id := h.open(textProposal, usei(10))
			h.vote(alice, id, OptionYes)
			h.vote(bob, id, OptionYes)
			return id
		}
		var change, other uint64
		if changeFirst {
			change, other = raiseQuorum(), twoThirdsTurnout()
		} else {
			other, change = twoThirdsTurnout(), raiseQuorum()
		}
		h.time += testParams.VotingPeriod
		h.endBlock(1)

		require.Equal(t, StatusPassed, h.status(change), name)
		want := StatusPassed
		if changeFirst {
			want = StatusRejected
		}
		require.Equal(t, want, h.status(other), name)
	}
}

func TestSubmitRevertsOnARepeatedParam(t *testing.T) {
	h := newHarness(t)
	_, err := h.submitParamChange(false,
		paramChange{"gov", "votingparams.voting_period", secondsValue(300)},
		paramChange{"gov", "votingparams.voting_period", secondsValue(300)})
	requireReverts(t, err, errors.New("param changed more than once"))
	require.Zero(t, newStore(h.state).lastProposalID())
}

func TestSubmitRevertsOnMoreChangesThanParams(t *testing.T) {
	h := newHarness(t)
	changes := make([]paramChange, maxParamChanges.Int64()+1)
	for i := range changes {
		changes[i] = paramChange{"gov", "votingparams.voting_period", secondsValue(300)}
	}
	_, err := h.submitParamChange(false, changes...)
	requireReverts(t, err, errTooManyChanges)

	// Entries sharing one encoded change are counted before decoding copies them.
	method := ABI.Methods[SubmitParamChangeProposalMethod]
	args, err := method.Inputs.Pack("t", "d", false, changes[:1])
	require.NoError(t, err)
	offset := new(big.Int).SetBytes(args[3*32 : 4*32]).Uint64()
	n := uint64(200)
	aliased := append([]byte{}, args[:offset]...)
	aliased = append(aliased, common.BigToHash(new(big.Int).SetUint64(n)).Bytes()...)
	entry := new(big.Int).SetBytes(args[offset+32 : offset+64]).Uint64()
	for i := uint64(0); i < n; i++ {
		aliased = append(aliased, common.BigToHash(new(big.Int).SetUint64(entry)).Bytes()...)
	}
	aliased = append(aliased, args[offset+32+entry:]...)
	out, err := h.gov.Run(&precompiles.Context{Caller: alice, Address: Address, Block: h.block(), State: h.state, Logs: h.state}, append(method.ID, aliased...))
	require.ErrorIs(t, err, vm.ErrExecutionReverted)
	reason, err := abi.UnpackRevert(out)
	require.NoError(t, err)
	require.Contains(t, reason, errTooManyChanges.Error())
	decoded, err := method.Inputs.Unpack(aliased)
	require.NoError(t, err, "the aliased encoding decodes")
	require.Len(t, paramChangesArg(decoded[3]), int(n))
	require.Zero(t, newStore(h.state).lastProposalID())
}

func TestEveryGovParamChangesThroughAProposal(t *testing.T) {
	h := newElectedHarness(t, equalElectorate)
	want := Params{
		VotingPeriod:          400 * second,
		ExpeditedVotingPeriod: 30 * second,
		MinDeposit:            usei(20),
		MaxDepositPeriod:      60 * second,
		MinExpeditedDeposit:   usei(50),
		Quorum:                300_000_000_000_000_000,
		Threshold:             550_000_000_000_000_000,
		VetoThreshold:         400_000_000_000_000_000,
		ExpeditedQuorum:       700_000_000_000_000_000,
		ExpeditedThreshold:    750_000_000_000_000_000,
	}
	wantValues := map[string][]byte{
		"votingparams.voting_period":           uintValue(want.VotingPeriod),
		"votingparams.expedited_voting_period": uintValue(want.ExpeditedVotingPeriod),
		"depositparams.min_deposit":            common.BigToHash(want.MinDeposit).Bytes(),
		"depositparams.max_deposit_period":     uintValue(want.MaxDepositPeriod),
		"depositparams.min_expedited_deposit":  common.BigToHash(want.MinExpeditedDeposit).Bytes(),
		"tallyparams.quorum":                   uintValue(want.Quorum),
		"tallyparams.threshold":                uintValue(want.Threshold),
		"tallyparams.veto_threshold":           uintValue(want.VetoThreshold),
		"tallyparams.expedited_quorum":         uintValue(want.ExpeditedQuorum),
		"tallyparams.expedited_threshold":      uintValue(want.ExpeditedThreshold),
	}
	params := func(method string, args ...interface{}) interface{} {
		m := chainparams.ABI.Methods[method]
		input, err := m.Inputs.Pack(args...)
		require.NoError(t, err)
		out, err := chainparams.Precompile{}.Run(&precompiles.Context{Address: chainparams.Address, State: h.state}, append(m.ID, input...))
		require.NoError(t, err, args)
		got, err := m.Outputs.Unpack(out)
		require.NoError(t, err)
		return got[0]
	}
	var changes []paramChange
	for _, k := range chainparams.Keys() {
		if k.Subspace == "gov" {
			changes = append(changes, paramChange{k.Subspace, k.Key, wantValues[k.Key]})
		}
	}
	require.Len(t, changes, len(wantValues), "every declared gov param")
	id, err := h.submitParamChange(false, changes...)
	require.NoError(t, err)
	h.passID(id)
	require.Equal(t, StatusPassed, h.status(id))
	require.Equal(t, want, newStore(h.state).params())
	for key, value := range wantValues {
		require.Equal(t, value, params(chainparams.ParamMethod, "gov", key), key)
	}
}

// TestEVMParamsChangeThroughAProposal changes base fee params with a passed
// proposal, leaving the param it does not name.
func TestEVMParamsChangeThroughAProposal(t *testing.T) {
	h := newElectedHarness(t, equalElectorate)
	genesis := chainparams.EVM{
		MaxDynamicBaseFeeUpwardAdjustment:   big.NewInt(6_000_000_000_000_000),
		MaxDynamicBaseFeeDownwardAdjustment: big.NewInt(6_000_000_000_000_000),
		MinFeePerGas:                        new(big.Int).Mul(big.NewInt(1_000_000_000), big.NewInt(1_000_000_000_000_000_000)),
		BaseFeeLag:                          2,
	}
	require.NoError(t, chainparams.WriteEVM(h.state, genesis))
	up := big.NewInt(125_000_000_000_000_000) // 12.5%, as a Dec

	id, err := h.submitParamChange(false,
		paramChange{"evm", "KeyMaxDynamicBaseFeeUpwardAdjustment", common.BigToHash(up).Bytes()},
	)
	require.NoError(t, err)
	h.passID(id)

	require.Equal(t, StatusPassed, h.status(id))
	want := genesis
	want.MaxDynamicBaseFeeUpwardAdjustment = up
	require.Equal(t, want, chainparams.ReadEVM(h.state))
}

// TestSubspacesFitTheExecutionCharge checks that applying any set of changes,
// which reads each changed subspace one storage word per param and reads and
// writes each change's slot, stays within the content words settleCost charges.
func TestSubspacesFitTheExecutionCharge(t *testing.T) {
	perSubspace := map[string]int{}
	shortest := map[string]string{}
	var names []string
	for _, k := range chainparams.Keys() {
		typ, err := abi.NewType(k.SolType, "", nil)
		require.NoError(t, err)
		require.Contains(t, []byte{abi.UintTy, abi.IntTy, abi.BoolTy, abi.AddressTy, abi.FixedBytesTy}, typ.T,
			"%s/%s is stored in one word; a longer kind needs settleCost to charge its words", k.Subspace, k.Key)
		if _, ok := perSubspace[k.Subspace]; !ok {
			names = append(names, k.Subspace)
		}
		perSubspace[k.Subspace]++
		if s, ok := shortest[k.Subspace]; !ok || len(k.Key) < len(s) {
			shortest[k.Subspace] = k.Key
		}
	}
	// The cheapest content touching a set of subspaces changes one param of
	// each, by its shortest key, under a one-byte title and description.
	for set := 1; set < 1<<len(names); set++ {
		var changes []chainparams.Change
		work := 0
		for i, name := range names {
			if set&(1<<i) != 0 {
				changes = append(changes, chainparams.Change{Subspace: name, Key: shortest[name], Value: make([]byte, 32)})
				work += perSubspace[name] + 2
			}
		}
		_, encoded := encodeContent(paramChangeContent{Title: "t", Description: "d", Changes: changes})
		require.LessOrEqual(t, work, len(encoded)/32, "changing %d subspaces outruns its content words", len(changes))
	}
}
