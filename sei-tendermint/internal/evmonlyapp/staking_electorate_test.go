package evmonlyapp

import (
	"crypto/ecdsa"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/distribution"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// keyedAccount is an EVM account with a key to sign for it.
type keyedAccount struct {
	key     *ecdsa.PrivateKey
	address common.Address
}

// newKeyedAccount returns the account whose key is derived from seed.
func newKeyedAccount(seed string) keyedAccount {
	key := utils.OrPanic1(crypto.ToECDSA(crypto.Keccak256([]byte(seed))))
	return keyedAccount{key: key, address: crypto.PubkeyToAddress(key.PublicKey)}
}

// The staked gov tests' validators and delegator. Validator A self-delegates
// 30 SEI and B 20, and the delegator holds 1,000 SEI and no stake at genesis.
var (
	stakedGovOperatorA = newKeyedAccount("staked-gov-operator-a")
	stakedGovOperatorB = newKeyedAccount("staked-gov-operator-b")
	stakedGovDelegator = newKeyedAccount("staked-gov-delegator")
)

// stakedGovGenesisElectorate is the staked gov tests' genesis electorate: two
// voters with no key.
var stakedGovGenesisElectorate = gov.GenesisElectorate{
	common.HexToAddress("0xc1"): big.NewInt(1),
	common.HexToAddress("0xc2"): big.NewInt(1),
}

// stakedGovStakingGenesis returns the staked gov tests' staking genesis.
func stakedGovStakingGenesis() staking.Genesis {
	return staking.Genesis{Params: staking.DefaultParams(), Validators: []staking.GenesisValidator{
		testGenesisValidator(stakedGovOperatorA.address, ed25519.TestSecretKey([]byte("staked-gov-a")).Public(), 30),
		testGenesisValidator(stakedGovOperatorB.address, ed25519.TestSecretKey([]byte("staked-gov-b")).Public(), 20),
	}}
}

// stakedGovParams returns gov's default params voting for votingPeriod.
func stakedGovParams(votingPeriod time.Duration) gov.Params {
	params := gov.DefaultParams()
	params.VotingPeriod = uint64(votingPeriod)
	params.ExpeditedVotingPeriod = uint64(votingPeriod / 2)
	return params
}

// stakedGovRegistry returns the registry a node with evm_staking runs, with
// the staked gov tests' genesis and gov voting for votingPeriod.
func stakedGovRegistry(votingPeriod time.Duration) precompiles.Registry {
	return NewGovRegistry(stakedGovParams(votingPeriod), 0, stakedGovGenesisElectorate, GovUpgrades{Applied: testAppliedUpgrades}, utils.Some(stakedGovStakingGenesis()), utils.None[distribution.Genesis](), nil)
}

// stakedGovBalances returns the staked gov tests' genesis balances: each
// operator holds its self-delegation and 1 SEI for gas.
func stakedGovBalances() map[common.Address]*big.Int {
	return map[common.Address]*big.Int{
		stakedGovOperatorA.address: testSei(31),
		stakedGovOperatorB.address: testSei(21),
		stakedGovDelegator.address: testSei(1_000),
	}
}

// stakedGovTestChain is an EVM-only application running stakedGovRegistry,
// with epochs of stakingTestEpochLength.
type stakedGovTestChain struct {
	t      *testing.T
	app    abapp.Application
	signer ethtypes.Signer
	height int64
	nonces map[common.Address]uint64
}

// newStakedGovTestChain returns an initialized staked gov test chain whose gov
// votes for votingPeriod.
func newStakedGovTestChain(t *testing.T, votingPeriod time.Duration) *stakedGovTestChain {
	t.Helper()
	balances := map[common.Address]*uint256.Int{}
	for addr, balance := range stakedGovBalances() {
		balances[addr] = uint256.MustFromBig(balance)
	}
	storage := openEVMOnlyTestStorageAt(t, t.TempDir())
	app, err := NewEVMOnlyApplication(
		evmOnlyTestChainID, storage,
		openEVMOnlyTestEpochsWithLength(t, storage, nil, 1, stakingTestEpochLength),
		gigaconfig.DefaultConfig.Execution,
		utils.Some(stakedGovRegistry(votingPeriod)),
		GenesisAlloc{InitialHeight: 1, Accounts: balanceAlloc(balances)},
		utils.None[string](),
	)
	require.NoError(t, err)
	t.Cleanup(func() { closeEVMOnlyTestApp(t, app, storage) })
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	return &stakedGovTestChain{
		t:      t,
		app:    app,
		signer: ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)),
		nonces: map[common.Address]uint64{},
	}
}

// finalize finalizes the next block, holding txs.
func (c *stakedGovTestChain) finalize(txs ...[]byte) {
	c.t.Helper()
	c.height++
	raw := make([]abevm.RawTx, len(txs))
	for i, tx := range txs {
		raw[i] = tx
	}
	finalizeEVMOnlyTestBlock(c.t, c.app, evmOnlyTestBlock(c.app, c.height, raw...))
}

// finalizeThrough finalizes empty blocks up to and including height.
func (c *stakedGovTestChain) finalizeThrough(height int64) {
	c.t.Helper()
	for c.height < height {
		c.finalize()
	}
}

// tx returns from's signed call of contract's method at to, sending value.
func (c *stakedGovTestChain) tx(from keyedAccount, to common.Address, contract abi.ABI, value *big.Int, method string, args ...any) []byte {
	c.t.Helper()
	input, err := contract.Pack(method, args...)
	require.NoError(c.t, err)
	tx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    c.nonces[from.address],
		GasPrice: big.NewInt(evmOnlyMinGasPrice),
		Gas:      2_000_000,
		To:       &to,
		Value:    value,
		Data:     input,
	}), c.signer, from.key)
	require.NoError(c.t, err)
	c.nonces[from.address]++
	raw, err := tx.MarshalBinary()
	require.NoError(c.t, err)
	return raw
}

// proposal returns proposal id as gov stores it.
func (c *stakedGovTestChain) proposal(id uint64) gov.ProposalData {
	c.t.Helper()
	out, err := govCall(c.t, c.app, gov.ProposalMethod, id)
	require.NoError(c.t, err)
	return *abi.ConvertType(out[0], new(gov.ProposalData)).(*gov.ProposalData)
}

// tallyInSei returns r's Yes, Abstain, No and NoWithVeto in whole SEI.
func tallyInSei(r gov.TallyResultData) [4]string {
	sei := func(v *big.Int) string { return new(big.Int).Div(v, testSei(1)).String() }
	return [4]string{sei(r.Yes), sei(r.Abstain), sei(r.No), sei(r.NoWithVeto)}
}

func TestStakedGovPassesOrFailsByStakedPower(t *testing.T) {
	c := newStakedGovTestChain(t, 10*time.Second)
	a, b, d := stakedGovOperatorA, stakedGovOperatorB, stakedGovDelegator
	c.finalize()
	// The delegation is staged in epoch 0 and takes effect at its end of epoch 1.
	c.finalize(c.tx(d, staking.Address, staking.ABI, testSei(25), staking.DelegateMethod, b.address))
	c.finalizeThrough(6)

	minDeposit := gov.DefaultParams().MinDeposit
	submit := func() []byte {
		return c.tx(d, gov.Address, gov.ABI, minDeposit, gov.SubmitTextProposalMethod, "staked", "weighed by stake", false)
	}
	vote := func(from keyedAccount, id uint64, option int32) []byte {
		return c.tx(from, gov.Address, gov.ABI, nil, gov.VoteMethod, id, option)
	}
	c.finalize(submit(), submit())
	c.finalize(
		vote(a, 1, gov.OptionNo), vote(b, 1, gov.OptionYes),
		vote(a, 2, gov.OptionNo), vote(b, 2, gov.OptionYes), vote(d, 2, gov.OptionNo),
	)
	c.finalizeThrough(c.height + 11)

	first, second := c.proposal(1), c.proposal(2)
	require.Equal(t, gov.StatusPassed, first.Status, "B's 45 SEI outweigh A's 30")
	require.Equal(t, [4]string{"45", "0", "30", "0"}, tallyInSei(first.FinalTallyResult))
	require.Equal(t, gov.StatusRejected, second.Status, "the delegator takes its 25 SEI from B's vote")
	require.Equal(t, [4]string{"20", "0", "55", "0"}, tallyInSei(second.FinalTallyResult))
}

// registryTestState is a precompiles.State held in memory, which undoes writes
// back to a snapshot from a journal of them.
type registryTestState struct {
	balances map[common.Address]*big.Int
	storage  map[common.Address]map[common.Hash]common.Hash
	journal  []func()
}

var (
	_ precompiles.State   = (*registryTestState)(nil)
	_ precompiles.LogSink = (*registryTestState)(nil)
)

var errInsufficientTestBalance = errors.New("insufficient balance")

func newRegistryTestState(balances map[common.Address]*big.Int) *registryTestState {
	s := &registryTestState{balances: map[common.Address]*big.Int{}, storage: map[common.Address]map[common.Hash]common.Hash{}}
	for addr, balance := range balances {
		s.balances[addr] = new(big.Int).Set(balance)
	}
	return s
}

func (s *registryTestState) GetBalance(addr common.Address) *big.Int {
	if balance, ok := s.balances[addr]; ok {
		return new(big.Int).Set(balance)
	}
	return new(big.Int)
}

func (s *registryTestState) setBalance(addr common.Address, balance *big.Int) {
	prior, had := s.balances[addr]
	s.journal = append(s.journal, func() {
		if had {
			s.balances[addr] = prior
		} else {
			delete(s.balances, addr)
		}
	})
	s.balances[addr] = balance
}

func (s *registryTestState) AddBalance(addr common.Address, amount *big.Int) {
	s.setBalance(addr, new(big.Int).Add(s.GetBalance(addr), amount))
}

func (s *registryTestState) SubBalance(addr common.Address, amount *big.Int) error {
	balance := s.GetBalance(addr)
	if balance.Cmp(amount) < 0 {
		return errInsufficientTestBalance
	}
	s.setBalance(addr, balance.Sub(balance, amount))
	return nil
}

func (s *registryTestState) GetNonce(common.Address) uint64  { return 0 }
func (s *registryTestState) SetNonce(common.Address, uint64) {}
func (s *registryTestState) GetCode(common.Address) []byte   { return nil }
func (s *registryTestState) Failed() bool                    { return false }
func (s *registryTestState) AddLog(*ethtypes.Log)            {}

func (s *registryTestState) GetState(addr common.Address, key common.Hash) common.Hash {
	return s.storage[addr][key]
}

func (s *registryTestState) SetState(addr common.Address, key, value common.Hash) {
	if s.storage[addr] == nil {
		s.storage[addr] = map[common.Hash]common.Hash{}
	}
	prior := s.storage[addr][key]
	s.journal = append(s.journal, func() { s.storage[addr][key] = prior })
	s.storage[addr][key] = value
}

func (s *registryTestState) Snapshot() int {
	return len(s.journal)
}

func (s *registryTestState) RevertToSnapshot(id int) {
	for len(s.journal) > id {
		s.journal[len(s.journal)-1]()
		s.journal = s.journal[:len(s.journal)-1]
	}
}

// unlimitedGas is a GasMeter that never runs out.
type unlimitedGas struct{}

func (unlimitedGas) UseGas(uint64) bool { return true }

// registryTestChain runs a registry's precompiles against a registryTestState
// as the app runs them, with blocks one second apart and epochs of
// stakingTestEpochLength.
type registryTestChain struct {
	t        *testing.T
	registry precompiles.Registry
	state    *registryTestState
	number   uint64
}

// newStakedGovRegistryChain returns a registry test chain running
// stakedGovRegistry, with gov voting for votingPeriod, at the start of block 1.
func newStakedGovRegistryChain(t *testing.T, votingPeriod time.Duration) *registryTestChain {
	return &registryTestChain{t: t, registry: stakedGovRegistry(votingPeriod), state: newRegistryTestState(stakedGovBalances()), number: 1}
}

// block returns the current block's context.
func (c *registryTestChain) block() precompiles.BlockContext {
	length := uint64(stakingTestEpochLength)
	epoch := (c.number - 1) / length
	block := precompiles.BlockContext{
		Number:   c.number,
		UnixNano: uint64(evmOnlyTestBlockTime(int64(c.number)).UnixNano()), //nolint:gosec // G115: test heights and times are positive.
		ChainID:  new(big.Int).SetUint64(evmOnlyTestChainID),
		GasLimit: 30_000_000,
		Epoch:    utils.Some(epoch),
	}
	if c.number%length == 0 {
		block.ClosingEpoch = utils.Some(epoch)
	}
	return block
}

// registryCall is a call of a method of the precompile at to, sending value.
type registryCall struct {
	from   common.Address
	to     common.Address
	value  *big.Int
	input  []byte
	method string
}

// call returns from's call of contract's method at to, sending value.
func (c *registryTestChain) call(from common.Address, to common.Address, contract abi.ABI, value *big.Int, method string, args ...any) registryCall {
	c.t.Helper()
	input, err := contract.Pack(method, args...)
	require.NoError(c.t, err)
	return registryCall{from: from, to: to, value: value, input: input, method: method}
}

// beginBlock runs the registry's begin blockers.
func (c *registryTestChain) beginBlock() {
	c.t.Helper()
	for _, addr := range c.registry.BeginBlockers() {
		contract, _ := c.registry.Get(addr)
		_, err := contract.(precompiles.BeginBlocker).BeginBlock(c.block(), c.state)
		require.NoError(c.t, err)
	}
}

// endBlock runs the registry's end blockers and starts the next block.
func (c *registryTestChain) endBlock() {
	c.t.Helper()
	for _, addr := range c.registry.EndBlockers() {
		contract, _ := c.registry.Get(addr)
		failures, err := contract.(precompiles.EndBlocker).EndBlock(c.block(), c.state)
		require.NoError(c.t, err)
		require.Empty(c.t, failures)
	}
	c.number++
}

// finalize runs the current block: its begin blockers, calls in order, each
// of which must succeed, then its end blockers.
func (c *registryTestChain) finalize(calls ...registryCall) {
	c.t.Helper()
	c.beginBlock()
	for _, call := range calls {
		c.run(call)
	}
	c.endBlock()
}

// finalizeThrough finalizes empty blocks up to and including number.
func (c *registryTestChain) finalizeThrough(number uint64) {
	c.t.Helper()
	for c.number <= number {
		c.finalize()
	}
}

// run runs call, moving its value to the precompile first as the EVM does.
func (c *registryTestChain) run(call registryCall) {
	c.t.Helper()
	contract, ok := c.registry.Get(call.to)
	require.True(c.t, ok)
	if call.value != nil {
		require.NoError(c.t, c.state.SubBalance(call.from, call.value))
		c.state.AddBalance(call.to, call.value)
	}
	_, err := contract.Run(&precompiles.Context{
		Caller:        call.from,
		Address:       call.to,
		ApparentValue: call.value,
		GasRemaining:  math.MaxUint64,
		Gas:           unlimitedGas{},
		Block:         c.block(),
		State:         c.state,
		Logs:          c.state,
	}, call.input)
	require.NoError(c.t, err, call.method)
}

// govQuery returns the first output of gov's read-only method called with
// args.
func (c *registryTestChain) govQuery(method string, args ...interface{}) interface{} {
	c.t.Helper()
	input, err := gov.ABI.Pack(method, args...)
	require.NoError(c.t, err)
	contract, _ := c.registry.Get(gov.Address)
	out, err := contract.Run(&precompiles.Context{Address: gov.Address, ReadOnly: true, Block: c.block(), State: c.state, Logs: c.state}, input)
	require.NoError(c.t, err)
	values, err := gov.ABI.Methods[method].Outputs.Unpack(out)
	require.NoError(c.t, err)
	return values[0]
}

// proposal returns proposal id as gov stores it.
func (c *registryTestChain) proposal(id uint64) gov.ProposalData {
	c.t.Helper()
	return *abi.ConvertType(c.govQuery(gov.ProposalMethod, id), new(gov.ProposalData)).(*gov.ProposalData)
}

// tallyResult returns proposal id's tally as gov's tallyResult query does.
func (c *registryTestChain) tallyResult(id uint64) gov.TallyResultData {
	c.t.Helper()
	return *abi.ConvertType(c.govQuery(gov.TallyResultMethod, id), new(gov.TallyResultData)).(*gov.TallyResultData)
}

func TestStakingElectorateIsTheGenesisElectorateUntilStakingBonds(t *testing.T) {
	c := newStakedGovRegistryChain(t, 10*time.Second)
	e := stakingElectorate{genesis: stakedGovGenesisElectorate}
	a, b := stakedGovOperatorA.address, stakedGovOperatorB.address

	c.beginBlock()
	require.Positive(t, staking.DelegationShares(c.state, a, a).Sign(), "the first block begins by writing staking's genesis")
	require.Equal(t, utils.OrPanic1(stakedGovGenesisElectorate.BondedValidators(c.state)), utils.OrPanic1(e.BondedValidators(c.state)), "which bonds nothing yet")
	require.Zero(t, e.DelegationCount(c.state, a))
	require.Empty(t, e.Delegations(c.state, a))
	require.Zero(t, e.Delegation(c.state, a, a).Sign())

	c.endBlock()
	// Staking's shares are 1e18-scaled.
	shares := func(n int64) *big.Int { return new(big.Int).Mul(testSei(n), testSei(1)) }
	require.ElementsMatch(t, []gov.Validator{
		{Operator: a, BondedTokens: testSei(30), DelegatorShares: shares(30)},
		{Operator: b, BondedTokens: testSei(20), DelegatorShares: shares(20)},
	}, utils.OrPanic1(e.BondedValidators(c.state)))
	require.Equal(t, uint64(1), e.DelegationCount(c.state, a))
	require.Equal(t, []gov.Delegation{{Validator: a, Shares: shares(30)}}, e.Delegations(c.state, a))
	require.Equal(t, shares(30), e.Delegation(c.state, a, a))
}

// TestStakedGovCountsDelegationsAsTheyWereWhenCountingBegan has the voting
// period end at a block that closes an epoch, with more votes than one
// EndBlock counts. Staking applies the delegator's staged undelegation at the
// end of that block, after gov has begun counting but before it reaches the
// delegator's vote.
func TestStakedGovCountsDelegationsAsTheyWereWhenCountingBegan(t *testing.T) {
	c := newStakedGovRegistryChain(t, 5*time.Second)
	a, b, d := stakedGovOperatorA.address, stakedGovOperatorB.address, stakedGovDelegator.address
	c.finalize()
	c.finalize(c.call(d, staking.Address, staking.ABI, testSei(25), staking.DelegateMethod, b))
	c.finalizeThrough(6)

	// Block 7 opens voting until block 12, which closes epoch 3. Votes are
	// counted newest first, so the fillers' come before the stakers'.
	votes := []registryCall{
		c.call(d, gov.Address, gov.ABI, gov.DefaultParams().MinDeposit, gov.SubmitTextProposalMethod, "staked", "weighed by stake", false),
		c.call(d, gov.Address, gov.ABI, nil, gov.VoteMethod, uint64(1), gov.OptionNo),
		c.call(a, gov.Address, gov.ABI, nil, gov.VoteMethod, uint64(1), gov.OptionNo),
		c.call(b, gov.Address, gov.ABI, nil, gov.VoteMethod, uint64(1), gov.OptionYes),
	}
	for i := range 3_000 {
		filler := common.BigToAddress(big.NewInt(int64(0xf000_0000 + i)))
		votes = append(votes, c.call(filler, gov.Address, gov.ABI, nil, gov.VoteMethod, uint64(1), gov.OptionAbstain))
	}
	c.finalize(votes...)
	// Staged in epoch 2, the undelegation takes effect at the end of epoch 3.
	c.finalize(c.call(d, staking.Address, staking.ABI, nil, staking.UndelegateMethod, b, testSei(25)))
	c.finalizeThrough(12)
	require.Equal(t, gov.StatusVotingPeriod, c.proposal(1).Status, "the count is not done")
	require.Zero(t, staking.DelegationShares(c.state, d, b).Sign(), "the end of epoch 3 undelegated the delegator")

	c.finalize()
	got := c.proposal(1)
	require.Equal(t, gov.StatusRejected, got.Status)
	require.Equal(t, [4]string{"20", "0", "55", "0"}, tallyInSei(got.FinalTallyResult), "the delegator's 25 SEI still count against B's vote")
}

func TestStakedGovProposalsDueTogetherWeighTheSameStake(t *testing.T) {
	c := newStakedGovRegistryChain(t, 5*time.Second)
	a, b, d := stakedGovOperatorA.address, stakedGovOperatorB.address, stakedGovDelegator.address
	c.finalize()
	c.finalize(c.call(d, staking.Address, staking.ABI, testSei(25), staking.DelegateMethod, b))
	c.finalizeThrough(6)

	// Block 7 opens two proposals' voting until block 12, which closes epoch
	// 3. Counting the first's fillers spends block 12's budget, so the second's
	// count begins only after the epoch's end.
	votes := []registryCall{
		c.call(d, gov.Address, gov.ABI, gov.DefaultParams().MinDeposit, gov.SubmitTextProposalMethod, "fillers", "spends the budget", false),
		c.call(d, gov.Address, gov.ABI, gov.DefaultParams().MinDeposit, gov.SubmitTextProposalMethod, "staked", "weighed by stake", false),
		c.call(d, gov.Address, gov.ABI, nil, gov.VoteMethod, uint64(2), gov.OptionNo),
		c.call(a, gov.Address, gov.ABI, nil, gov.VoteMethod, uint64(2), gov.OptionNo),
		c.call(b, gov.Address, gov.ABI, nil, gov.VoteMethod, uint64(2), gov.OptionYes),
	}
	for i := range 3_000 {
		filler := common.BigToAddress(big.NewInt(int64(0xf000_0000 + i)))
		votes = append(votes, c.call(filler, gov.Address, gov.ABI, nil, gov.VoteMethod, uint64(1), gov.OptionAbstain))
	}
	c.finalize(votes...)
	// Staged in epoch 2, the undelegation takes effect at the end of epoch 3.
	c.finalize(c.call(d, staking.Address, staking.ABI, nil, staking.UndelegateMethod, b, testSei(25)))
	c.finalizeThrough(12)
	require.Equal(t, gov.StatusVotingPeriod, c.proposal(1).Status, "the first count is not done")
	require.Equal(t, gov.StatusVotingPeriod, c.proposal(2).Status, "the second count has not begun")
	require.Zero(t, staking.DelegationShares(c.state, d, b).Sign(), "the end of epoch 3 undelegated the delegator")
	require.Equal(t, [4]string{"20", "0", "55", "0"}, tallyInSei(c.tallyResult(2)), "the live tally weighs what the count will")

	c.finalize()
	got := c.proposal(2)
	require.Equal(t, gov.StatusRejected, got.Status)
	require.Equal(t, [4]string{"20", "0", "55", "0"}, tallyInSei(got.FinalTallyResult), "the delegator's 25 SEI still count against B's vote")
}
