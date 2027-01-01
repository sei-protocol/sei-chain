# Giga staking, distribution and slashing: storage proposal

This is a proposal for how state for the EVM-only staking (`0x1005`),
distribution (`0x1007`) and slashing (`0x1014`) precompiles could be stored. It
is not a settled design. It starts from three principles and works forward, so
each choice can be traced back to the principle behind it, and it calls out the
places where the principles pull against each other and the choice is still
open.

The draft layouts are the `.sol` files in this directory: `StakingStorage.sol`,
`DistributionStorage.sol`, `SlashingStorage.sol`, and the shared `Sets.sol`.
`staking-design.md` is a terser working draft of the same proposal. Nothing here
is implemented.

The three principles:

1. **Storage follows Solidity's layout rules**, ideally declared in a `.sol`
   file.
2. **Migration from V2 should be easy**, so the proposal copies V2's record
   structures wherever it can, while using Ethereum-native data types. V2's
   precompiles would be shut off before the migration and the giga precompiles
   turned on after it.
3. **How staking rewards are applied during execution is not designed yet.**
   The storage should be able to support that design without presuming it.

---

## Principle 1: storage follows Solidity's layout rules

### What it means

Each precompile would keep its state as the contract storage of its own
address, as a deployed contract does. The slot for every value is the slot the
Solidity compiler would assign if the `.sol` file in this directory were
compiled. Go code reads and writes those slots through the `solstorage`
helpers, the same way gov and params do today.

Solidity's rules, briefly:

- State variables take slots in declaration order, starting at 0.
- Small fields (`bool`, `uint8`, `uint64`, `address`) are packed into one
  32-byte slot when they fit next to each other.
- A struct starts on a fresh slot and takes consecutive slots for its fields.
- A static array (`uint256[8]`) is laid out inline, like a struct.
- A dynamic array keeps its length in its own slot; its elements start at
  `keccak256(slot)`.
- A mapping's own slot stays empty; the value for key `k` lives at
  `keccak256(k . slot)`. Nested mappings apply this once per level.
- `string` and `bytes` are stored inline when short and spill out to
  `keccak256(slot)` when long.

For example, a delegation's shares would live at
`delegations[delegator][validator].shares`. In the draft, `delegations` sits at
slot 7 of `StakingStorage` (the set before it takes two slots), so the shares
are at `keccak256(validator . keccak256(delegator . 7))`, with each key padded
to 32 bytes.

`Validator` shows the struct rules on a larger record. In the draft it takes 15
slots:

| Slot offset | Fields |
|---|---|
| 0 | `consensusPubkey` |
| 1 | `jailed`, `status` (packed) |
| 2 | `tokens` |
| 3 | `delegatorShares` |
| 4–8 | `description` (five strings) |
| 9 | `unbondingHeight`, `unbondingTime` (packed) |
| 10–13 | `commission` (three rates, then `updateTime`) |
| 14 | `minSelfDelegation` |

### Why

- **The `.sol` file is the spec.** `solc --storage-layout` or `forge inspect`
  on it gives the exact slot of every field, so there is no second,
  hand-written description of the storage to drift out of date.
- **Standard tooling can read the state.** `eth_getStorageAt`, explorers and
  debuggers already understand this layout, and a contract could be written
  against the same file to read it.
- **It matches gov and params**, so all giga precompiles would share one
  storage model and one set of helpers.

### Consequences

**Layouts only grow.** Once a public network runs a layout, no state variable
or field can move, change type or go away. A retired field keeps its slot, and
the slot is not reused for anything else, since records written before still
hold the old values. New state variables go after the last one. A new field
reads as zero in every record written before it, so zero has to mean what the
code did before, or the upgrade that adds the field writes it. A delete has to
clear every slot the record has used, fields added since included, or a record
later created under the same key reads the old values. What can change depends
on where the state is stored:

- **A top-level value** (`lastTotalPower`, `communityPool`, `previousProposer`)
  cannot change type. A new state variable replaces it, and the upgrade copies
  the value over.
- **A mapping value** (`Validator`, `Delegation`, the queue entries,
  `DelegatorStartingInfo`, `ValidatorSigningInfo`) grows at its end. Each value
  starts at its own hashed slot, so the slots after it are free, and no
  reserved slots are needed.
- **A mapping value that is not a struct** (`validatorOutstandingRewards`,
  `delegatorWithdrawAddr`, `redelegationEntryCounts`) can become a struct whose
  first field is the old value, which stays in the same slot.
- **A struct inside another** (`Description` and `Commission` in `Validator`)
  cannot grow without moving the fields after it. A new field goes at the end
  of the outer struct instead.
- **A top-level struct with state variables after it** grows only into room it
  already has: `ParamsStorage`'s subspaces into their `__gap`, a `QueueBounds`
  into the 16 free bytes of its slot.
- **An array element** grows only into a `__gap` of its own, since a larger
  element moves every element after the first. A gap costs nothing to store, as
  a zero slot is not stored, provided adding, moving and clearing elements
  write only the fields in use: Solidity's `delete` and `pop` zero every slot.
  `ValidatorSlashEvent` has one, since `validatorSlashEvents` is kept for good.
  The other arrays have none: `lastValidators` holds at most 100, so the
  upgrade can rewrite it, and unbonding entries complete within the unbonding
  time, so a new layout can start in a new state variable while the old one
  drains.
- **An enumeration set** keeps its shape, and dropping one only stops its
  writes. Adding one after launch means filling it with the existing members,
  and a mapping's keys cannot be listed from its slots, so a set can be added
  only where its members can be found another way. The sets a later upgrade may
  need are decided before launch (see *Prefix walks*).

`layout_test.go` pins every slot and offset, so a change that moves one fails
it.

**No library dependencies.** The draft layouts import nothing from outside this
directory, including OpenZeppelin. The precompiles need enumerable sets, and
OpenZeppelin's `EnumerableSet` has the right shape, but importing it would tie
the storage to a third-party version. `Sets.sol` instead declares `AddressSet`
and `UintSet` as plain structs with the same slot layout:

```solidity
struct AddressSet {
    address[] values;                       // members, in insertion order
    mapping(address => uint256) positions;  // 1-based index into values; 0 = absent
}
```

Removing a member moves the last value into the gap, so each operation is a
constant number of writes. `solstorage.Set` already reads this layout.

**Some things IAVL can do, slots cannot.** V2 stores state in an ordered key
value store. It can walk keys in sorted order, walk every key under a prefix,
delete every key under a prefix, and ask whether any key under a prefix exists.
Contract storage is a hash map with none of those operations. Most places this
proposal departs from V2's structures come from that gap. The largest, the
prefix walks, is answered by keeping only the walks an on-chain path needs; see
below.

---

## Principle 2: copy V2's structures

### What it means

The migration from V2 is likely the riskiest step in this work. It moves the
stake and pending rewards of every delegator on the chain, and it has to finish
while blocks keep coming. One way to keep it manageable is to make it close to
a transcription: each V2 record becomes one giga record with the same shape, so
the migration code is a field-by-field conversion and a test can compare V2 and
giga record for record.

The proposal copies **structure**, not data types:

- **Each V2 store prefix that an on-chain path reads becomes one state
  variable**, named after the V2 record and commented with the prefix it came
  from. Indexes that only queries or entry slashing read are left out; see
  *Prefix walks*.
- **Each record keeps V2's fields, field order and names.**
- **Data types are Ethereum-native.** Amounts are wei, not usei. Shares, rates
  and reward ratios are 1e18-scaled fixed point, which is also V2's `sdk.Dec`
  scale. Addresses are EVM addresses, times are Unix nanoseconds.
- **The rewards accounting stays F1.**

**Converting amounts to wei.** One usei is 10¹² wei, so the migration would
multiply token amounts by 10¹². To keep each validator's exchange rate between
tokens and shares unchanged, shares would be multiplied by the same factor, as
would delegations' starting stake. F1's reward ratios are rewards per token, so
they are unchanged when both sides scale. V2 keeps rewards as `Dec` because usei
is coarse. In wei the fractional part is far smaller; one option is to store
reward and pool amounts as whole wei and drop the sub-wei remainder (under one
wei per record) at migration, another is to keep them 1e18-scaled as V2 does.
This needs a decision.

**Why F1.** V2 does not credit each delegator every block. It credits each
*validator* with a running "rewards per token" total, and records, for each
delegation, the period of that total it started in. When a delegator acts, their
rewards are `stake × (current total − total when they started)`. Nothing
per-delegation is written until the delegator does something. A simpler
rewards-per-share model was considered, but it would mean settling every
delegation's pending rewards at cutover, which with something on the order of a
million delegations is not a single-block operation. Keeping F1 lets pending
rewards carry over in the same shape.

### The mapping

Staking:

| V2 prefix | V2 record | Proposed giga state variable |
|---|---|---|
| `0x11` | last validator power | `lastValidators` (array, one slot per bonded validator) |
| `0x12` | last total power | `lastTotalPower` |
| none | the bonded set the latest epoch end projected | `epochValidators` (see *The epoch snapshot*) |
| `0x21` | validators | `validators` (+ set) |
| `0x22` | validator by consensus address | `validatorsByConsensusPubkey`, keyed by the key itself |
| `0x23` | validators by power | `validatorsByPower` (sorted array) |
| `0x31` | delegations | `delegations` (+ set per delegator) |
| `0x37` | delegations by validator | `delegationsByValidator` (set per validator) |
| `0x32`, `0x33` | unbonding delegations and their index | `unbondingDelegations`; the index is not carried over |
| `0x34`–`0x36` | redelegations and their indexes | `redelegationEntryCounts` and `redelegationsByValDst`; entries live in the redelegation queue, and `0x35` is not carried over |
| `0x41`–`0x43` | unbonding, redelegation, validator queues | three queues |
| none | delegates, undelegates and redelegates waiting for their epoch's end | `currentEpoch`, `stagedQueue`, `stagedDelegations` and `stagedInbound` (see *Staged operations*) |
| none | the work staged during the current epoch, which prices the next call | `stagedWork` (see *Staged operations*) |
| none | commission rate changes waiting for their epoch's end | `pendingCommissionSet` and `pendingCommissions` (see *Staged operations*) |
| none | the params staking applies | `params`, a copy of the params precompile's staking params (see *Staged operations*) |
| `0x50` | historical info | not carried over (see below) |

Distribution: prefixes `0x00`–`0x08` map one to one onto the nine state
variables in `DistributionStorage.sol`, from `communityPool` to
`validatorSlashEvents`.

Slashing: signing info (`0x01`) and Sei's packed missed-block array (`0x02`)
map one to one, keyed by operator rather than consensus address. The missed-block
`uint64[]` packs four words per slot, so the bits are V2's bits. The
address-to-pubkey relation (`0x03`) is not carried over, since the key is on the
staking `Validator`.

### The power index

V2 keeps validators sorted by power under `0x23`, and EndBlock walks that range
from the top to pick the active set. The proposal keeps the same structure: a
stored index, `validatorsByPower`, holding the validators V2 indexes (jailed
validators are left out), up to the cap described below, in V2's order:
descending by consensus power, ties to the lower address. Because it is
committed state, the index is the same on every node, survives restarts and
state sync without a rebuild, and can be built from V2's validators at cutover.
V2 breaks ties by Sei address and giga by EVM address, so validators of equal
power have to be sorted again rather than copied in V2's order. A validator's
`unranked` flag is stored negated, so a copied record, like any whose flag was
never written, reads as ranked.

Slots cannot keep keys sorted for free, so the index is an `address[]` that the
precompile keeps in order. When a validator's power changes, its old position is
found by binary search over the array (reading each probed validator's power),
and it moves up or down until it is in order again, one slot write for each
place it passes. A change that does not pass a neighbour costs reads only, since
the validator's tokens are written anyway.

**How often that happens.** Over about 28 hours of pacific-1 (216,000 blocks,
ending at height 241,156,163), the 40 bonded validators saw 60 delegations, 29
undelegations and 2 incoming redelegations, about one power change every 2,400
blocks, touching 23 validators. The gaps between neighbours in the ranking are
large: the smallest gap between adjacent bonded validators is about 225k SEI,
the median 1.9M SEI, and 40th place sits 27.8M SEI above 41st. Almost every
change moves its validator zero places; a full re-sort never happens.

**The worst case and whether it can be abused.** The most a single transaction
can cost is moving one validator from last to first: about N slot writes, where
N is the number of indexed validators (88 today). The precompile would charge
gas for each place moved, so whoever causes a reorder pays for it, and the cost
of a transaction is bounded by N.

Flipping a validator between first and last repeatedly is not a cheap way to
load the chain:

- Moving from 41st to 1st today needs more than the top validator's stake,
  about 183M SEI on top of the 17.6M already there. Even a one-place move needs
  at least the smallest gap, about 225k SEI.
- Moving the stake back is rate-limited. Undelegating locks funds for 21 days.
  A redelegation's destination cannot be redelegated out of until that entry
  matures, and `maxEntries` caps open entries at 7 per pair. Each tranche of
  capital gets roughly two large moves per unbonding period.
- The capital is not lost; it stays staked and earns rewards. The limit on the
  attacker is the capital needed and the lock-ups, and the cost is the gas,
  which is no worse than a contract writing N slots.

A cheaper variant would be to register many validators with small, nearly equal
stakes, so that small delegations cause long moves. That is bounded by a cap on
the index, `maxRankedValidators`, twice the most a committee holds, and a
minimum self-delegation to create a validator, together with the per-place gas
charge. V2's index has the same economics for active-set churn; the difference
is that V2 pays a fixed IAVL delete and insert, where slots pay per place moved.

The cap is on ranked validators, not on records, so filling it with small
validators blocks nobody. A validator outside the index is never bonded. It
enters when its stake changes, if the index has room or it outranks the last
validator there, which then leaves the index keeping its stake and delegations,
and enters again the same way. Holding a place in the index therefore takes
more stake than anyone who wants it brings, as holding one in the bonded set
does. A validator that
leaves the index while bonded begins unbonding at the same epoch's end. An
unranked validator that comes to outrank a ranked one, because the ranked one
lost stake, stays out until its own stake next changes; finding it sooner would
need the outsiders kept in order too.

**Scaling.** At tens of thousands of ranked validators, gaps shrink and changes
move further, so the per-place cost grows. The cap keeps N in the range where
that cost is small.

**Alternatives considered:**

- **Rank in memory at EndBlock.** Read every validator, sort, take the top
  `maxValidators`. Nothing extra is stored, but every validator is read every
  block.
- **A node-local cache.** The same sorted list held in memory instead of slots.
  The reorder is not gas-metered, and the cache must be rebuilt identically on
  every node, follow tx reverts and snapshots, and be rebuilt after state sync.
- **Ordered flatkv keys**, V2's approach exactly. See *Prefix walks*.

### The epoch snapshot

V2 hands CometBFT a new validator set every block. Autobahn changes its
committee once per epoch: on an epoch's last block, the app derives the
committee two epochs ahead and writes it to the epoch registry.

So at the end of an epoch's last block, EndBlock records in `epochValidators`,
with each member's consensus key, the bonded set as it will be once the
operations still staged take effect, and once the block has run the app derives
the committee from it: the committee that serves a block in epoch E is the
snapshot taken at the end of epoch E−2, or the configured validators until
staking has taken one. The operations that snapshot counts
take effect at the end of E−1, so the committee matches the delegations during
E (see *Staged operations*). The snapshot is committed state, so every node
reads the same one, and a node that state-syncs gets it too. The app tells
EndBlock, from its epoch registry, which epoch each block is in and whether it
closes it, so staking never needs the epoch length.

Staking keeps only the latest snapshot: the app reads it in the block that takes
it, and from then on the epoch registry holds the committee. A snapshot that
fails leaves the one before it in place, and the keys are copied so that one
still reads after a member has been removed. Rewards, which need the committee
that served a block, would take it from the app rather than from staking.

### Staged operations

Staking treats an epoch as its unit: a delegate, undelegate or redelegate
called during epoch T takes effect at the end of epoch T+1, so delegations hold
still through every epoch and change only at its end. V2 applies each at once.

A call checks the operation as V2 would at that block and queues it in
`stagedQueue`, a first-in first-out queue like the others, under the epoch it
waits for: `currentEpoch` plus one. Each EndBlock sets `currentEpoch` to the
epoch the next block is in: the one after the epoch the block closes, whether or
not the snapshot is taken, or else the block's own. A call reads it from
storage, since the EVM's block context has no place for the epoch, and staking
refuses calls until its first EndBlock has set it. At the end of each epoch,
EndBlock applies the operations due, in the order they were called, through the
same code V2's messages run, then updates the bonded set, completes the
validators whose unbonding period is over and adopts the params precompile's
staking params. Nothing else changes a delegation, the validator set or the
params staking applies: EndBlock on any other block only completes unbonding
and redelegation entries, which change none of them. So a validator finishes
unbonding at the first epoch's end after its unbonding time, and a param change
takes effect at the first epoch's end after the proposal passes, where V2 does
both at once. Before staking has bonded a set, any EndBlock bonds the genesis
validators, as V2 does at genesis, and once it has, its genesis writes of params
and validators fail.

EndBlock then projects the snapshot: it applies the operations still staged,
those called during the epoch now ending, takes the bonded set they would
produce, and reverts them, calling no hooks. So the snapshot taken at the end of
T counts the operations called during T, and the committee of T+2, derived from
it, changes in the same epoch as the delegations. Snapshotting the bonded set as
it is would count each change one epoch late, and for that epoch part of a
validator's voting power would be stake already unbonding, which staking does
not slash.

The projection is exact. Nothing between the ends of T and T+1 changes a
delegation, the validator set or the params staking applies, so the operations
it applies meet the same state, under the same params, when they take effect,
and one that will be dropped then is left out of it too. Validators finish
unbonding after the operations due and before the projection for the same
reason. `stagedInbound` counts, for each validator, the delegates and
redelegates staged to it, and a validator is not removed while that count is
above zero, even once it is unbonded with no shares, so an operation finds its
validator as the projection did. Unbonding and redelegation entries do mature in
between, so `maxEntries`, which counts them, is checked only when an
undelegation or redelegation is called; one already staged takes effect even if
`maxEntries` has since been lowered. The projection calls no hooks, so a hook
must not fail. An error a hook returns, or a state access it fails, fails the
block, which halts the chain until an upgrade fixes the hook: dropping the
operation would leave the committee holding power no stake backs, and making it
without the hook would leave rewards out of step with stake unnoticed.

The params need the same, so staking applies its own copy, `params`, rather
than the params precompile's. A proposal can change those in any block, and a
lower max voting power ratio or max validators in effect by the end of T+1 would
apply the operations under other rules than the projection did: a delegation the
snapshot counted could be dropped, and the committee would hold power no stake
backs. Staking adopts the params precompile's at each epoch's end, after the
validators finish unbonding and before the projection. A change made during T+1
is adopted at its end, so it first shapes the snapshot taken there and then the
end of T+2 that snapshot projects, as an operation called during T+1 does.
Genesis writes both.

Every operation staged during an epoch takes effect at the end of the next,
however many there are, and the projection counts every one, so neither runs
under EndBlock's budget. The calls pay for that work instead. `stagedWork`
counts the work staged during the current epoch, one unit per delegation an
operation changes, so a redelegation is two, and one per commission rate
change. The first 10,000 units an epoch
stages cost nothing extra. Past them each unit charges 100,000 gas through the
call's gas meter, doubling every 2,000 units up to a quarter of the block's gas
limit, so no operation needs more than half a block. From there the gas an
epoch can spend bounds its work: with a base fee that rises once blocks use more
than half their gas limit, about two units fit a block before block space gets
dearer, so an epoch of 108,000 blocks stages about 240,000 units at most for
the price of every block's target gas. An epoch's end applies the previous
epoch's operations and rate changes, and projects its own epoch's operations and
passes over its rate changes, so it does at most twice that.

The tokens a delegate sends wait in `StagedEscrow`, apart from any validator's,
and count toward no power until the delegation takes effect. Stake an
undelegate or redelegate takes stays with its validator, and keeps counting,
until then; the unbonding or redelegation period begins only when it takes
effect.

Because the operations a delegation has staged have not changed it yet, a call
has to count them to be checked as V2 checks it: `stagedDelegations` holds, for
each delegation, the shares staged to leave it and how many undelegations,
redelegations out and redelegations in are staged, in two slots that are zero
again once everything staged has taken effect. A call may not stage away shares
already staged away, its undelegations count toward `maxEntries`, a staged
redelegation into a validator blocks one out of it as a redelegation in progress
does, and redelegations staged out of a validator count toward `maxEntries` for
every destination, since they are not counted per destination.

What can still change between the call and its epoch's end is what other
operations, and the validators finishing unbonding before them, do, and the
params, since a call is checked against those staking applies and the end of
the epoch it is called in can adopt new ones. A delegation can reach the max
voting power ratio once others ahead of it take effect, as it is checked against
the bonded set's power as they leave it, not as last stored, or once the ratio
is lowered. An operation that then fails is dropped and reported: a
delegation's tokens go back to its delegator, the stake an undelegation or
redelegation would have moved stays where it is, and a validator kept only for
the stake it would have moved is removed.

The other queries show a delegation as it stands, so `stagedOperations` pages
through `stagedQueue` itself, filtered by delegator. Its page key is a queue
index rather than an offset, so a walk that spans the end of an epoch resumes at
the first operation still staged instead of skipping some.

A validator is created when `createValidator` is called: its record is
written at once, unbonded, holding no tokens and outside the power index, and
its self-delegation is staged as a delegate. A record outside the index is never
bonded, so it changes nothing a projection counts, and its stake arrives through
the staged queue, so the snapshot taken at the end of the epoch it is created in
counts it. Since the record exists from the call, a second create for the same
operator or consensus key is refused at once, with no pending-create state, and
delegations to the new validator can be staged behind its self-delegation.
`stagedInbound` keeps the record until the self-delegation takes effect; if that
is dropped, its tokens are refunded and the validator is removed unless another
staged delegation names it. A created validator is ranked when its
self-delegation takes effect, as *The power index* describes, so creation is
never refused for want of room.

`editValidator` changes the description and the minimum self-delegation at
once, since neither is stake or power, but a commission rate change waits, as a
staged operation does, for the end of the epoch after the one it is made in.
Rewards for an epoch are paid in its last block at the rate found then, so a
rate changed in that block would apply to the whole epoch, and delegators could
not leave in time, since their undelegations are staged too. Taking effect when
an undelegation staged alongside it does, a change never charges a delegator
who reacts in the epoch it is made in, and charges one who reacts later for one
epoch at most. The new rate is kept in `pendingCommissions`, with
`pendingCommissionSet` listing the validators that have one, and each epoch's
end applies those due before the staged operations, calling
`BeforeValidatorModified` there; a hook that fails fails the block, as the other
EndBlock hooks do.

The checks V2 makes run at the call: a day since the rate in effect took effect,
at most the max rate, and a rise of at most the max change rate over the rate in
effect. The commission's update time is when its rate took effect, not when the
change was asked for. A second change is refused while one is pending: the rate
and update time it would be checked against have not moved yet, so two rises
could pass the max change rate together, or come less than a day apart. A
change is one unit of staged work, priced as a staged operation is, and a
validator has at most one pending. An epoch's end applies the changes made
during the epoch before and passes over those made during its own, and the
calls made during those two epochs paid for both. The `validator` query and the
`ValidatorEdited` event show the rate in effect beside the pending one and the
epoch it takes effect at the end of.

A new minimum self-delegation must rise and be at most the validator's tokens,
as V2 requires, and those tokens still hold stake staged to leave it. Nothing
enforces the minimum after the call, since a validator is never jailed, so
checking it net of staged exits would bound nothing: the operator could stage
an undelegation below it straight after.

`createValidator` is refused while the params precompile's staking param
`CreateValidatorEnabled` is off, as it is at genesis. A created validator joins
the committee, but nodes dial only the members their static autobahn config
lists, so nobody dials it and its weight never votes. More than a third of a
committee's weight held that way stops every quorum for good, since a committee
changes only through blocks the chain executes, so creation stays off until
committee members can be found without that config. Staking reads the param as
it stands rather than from the copy it adopts at an epoch's end, so turning
creation off acts at once; the gate only refuses calls, so flipping it leaves
what is staged, and the projection, as they were.

### Where the structures don't carry over

Each of these is a place where slot storage, or a deliberate simplification,
forces a change from V2. The first is the hardest.

#### Prefix walks

Anywhere V2 walks every key under a prefix ("all delegations of this delegator",
"all delegators of this validator", "all validators"), slot storage needs an
explicit enumeration set, and each set adds two or three slot writes whenever a
member joins or leaves. The draft keeps three:

- `delegationsByDelegator`, which gov's tally walks for each voter.
- `delegationsByValidator`, which `validatorDelegations` pages through, as V2's
  staking precompile serves it to contracts. Its members are found only through
  the delegations themselves, so it could not be filled after launch.
- `validatorSet`, every validator record, which `validators` pages through.
  Nothing else walks it while `validatorsByPower` holds the unjailed
  validators, so whether it stays is open.

V2's other walks have no on-chain reader in giga:

| V2 walk | Read by |
|---|---|
| `0x33`, unbonding delegations by validator | slashing unbonding entries |
| `0x35`, redelegations by source validator | slashing redelegation entries |
| unbonding delegations and redelegations by delegator | queries |
| slashing `0x01`, signing infos | queries; liveness reads each voter's by key |

Queries would be served by an off-chain indexer reading the precompile's logs.
Slashing unbonding and redelegation entries is deferred (see *Not yet covered*).
Both kinds of entry keep their creation height and amounts, so turning it on
needs only a way to find a validator's entries: these walks back, or a check
made as each entry matures.

Ordered flatkv keys, V2's approach on IAVL, are the alternative for the walks
that remain and for the power index. They would give back ordered and prefix
iteration, prefix delete and existence checks, but give up Principle 1 for
those records: they would not be described by a `.sol` file or readable through
`eth_getStorageAt`. They also depend on flatkv exposing ordered prefix
iteration to the precompiles, as part of committed state.

#### Smaller changes

**"Does any key exist under this prefix" becomes a counter.** V2 refuses to
chain redelegations by checking whether any key exists under
`0x36 ‖ dst ‖ delegator`. The draft counts open entries in
`redelegationsByValDst` instead.

**Redelegation entries live in the queue.** On chain, V2 reads a redelegation
entry's fields only to slash it. Completing one moves no funds, since the stake
moved when the redelegation began. The draft keeps each entry's fields in its
`redelegationQueue` entry, and counts open entries per delegator, source and
destination in `redelegationEntryCounts` for `maxEntries`. A matured entry pops
off the queue and decrements that count and `redelegationsByValDst`.

**Time-ordered queues become first-in, first-out lists.** V2 keys its maturity
queues by completion time and walks them up to the current time. The draft
makes each queue an array read from its head, with each new entry's completion
time clamped to be no earlier than the entry before it. Two kinds of entry are
clamped:

- A redelegation from an unbonding validator. V2 completes it when that
  validator finishes unbonding. The clamp moves it to the completion time of the
  entry queued before it, up to one unbonding period from now. The stake moves
  when the redelegation takes effect either way, so the entry only holds the
  delegator to the chaining rule and `maxEntries` for longer, by at most the
  time since the source began unbonding.
- Every new entry after governance shortens `unbondingTime`, which waits behind
  older ones rather than overtaking them.

A validator that re-bonds before its unbonding finishes would leave a stale
queue entry, which EndBlock skips. Ordered flatkv keys would avoid the clamp.

**Slash events become an array ordered by height**, found by binary search,
where V2 uses a key range by height.

**No prefix delete.** When a validator is removed, V2 deletes its whole
historical-rewards prefix. The draft deletes the periods that can still be
referenced (the slash events' periods and the last period); F1's reference
counts mean no others are live.

**One denomination.** V2's rewards are `DecCoins`, a list of amounts by denom.
Multi-denom rewards are going away, so each amount is a single `uint256` of wei.
On pacific-1 the community pool and the outstanding rewards sampled are usei
only today; the pre-migration checklist would confirm it for everything.

**Typed keys.** Bech32 strings become EVM addresses, and the consensus public key
(a protobuf `Any` in V2) becomes a `bytes32` ed25519 key. All 88 validators on
pacific-1 use ed25519.

**No consensus address.** Staking, distribution and slashing key a validator by
its operator. The one lookup by key, `validatorsByConsensusPubkey`, rejects a
key another validator already uses, as V2's `0x22` does, and resolves a key that
consensus names; autobahn names committee members by key. Keying validators by
an address derived from the key would make the duplicate check free, but nobody
could sign for that address, so a validator would still need a separate
operator, and could never change its key.

**Historical info is not carried over.** V2 writes the full validator set into
`0x50` every block, and its only reader is IBC, which giga does not run.

### A consequence for gov

V2 tallies a proposal inside one EndBlock, so it sees state at one instant. Gov
on giga counts votes under a per-block budget, so a proposal with many voters is
counted over several blocks, and a delegation that changes mid-count could be
counted on both sides.

One way to handle this without giving staking a history is to freeze the inputs
while gov counts:

- staking refuses delegate, undelegate and redelegate while a tally is being
  counted, with a revert naming the tally;
- gov stores the bonded validator set (at most `maxValidators` records) when
  counting starts, since jailing can change the set without any delegation
  write.

That would reproduce V2's single-instant tally. The lock would last a few blocks
for a typical proposal and about two minutes for one with a million voters. Both
are small changes to gov's existing tally code.

### Principle 2.1: precompiles are off during the migration

V2's staking, distribution and slashing precompiles would be shut down ahead of
the migration, and the giga precompiles turned on only once it finishes. In
between, no user transaction can touch this state.

That keeps the migration simple. If nothing writes a delegation while it runs, a
V2 record has been migrated exactly when it lies behind the migration cursor.
There is no promote-on-write path, no "already migrated" marker, and no conflict
between a user's write and the copy.

A possible sequence:

1. **At the cutover height, copy everything per validator in one go**:
   validator records, power, the validator queue, every per-validator rewards
   record, slash events, the community pool, signing info and missed blocks,
   params, both the params precompile's and staking's copy, and escrow
   balances. This is about a hundred validators' worth of state.
2. **Sweep the per-delegation state over the following blocks.** Staking's
   EndBlock copies V2 records in V2 key order, a budgeted number per block, and
   saves its position in `migrationCursor`. Delegations first, each with its F1
   starting info, the historical rewards entry it references, and the
   delegator's withdraw address; then unbonding entries, redelegation entries
   and the two remaining queues. A record that cannot be copied goes into
   `migrationFailures` and is skipped, so one bad record does not stall the
   sweep.
3. **Finish.** When the cursor passes the last V2 key, `migrating` clears, V2
   state is no longer read, and the giga precompiles turn on.

Sei has done something similar in V2: the `0x37` delegation-by-validator index
was backfilled with a cursor key and a ready marker.

**How long it might take.** Roughly V2 keys × writes per key ÷ the per-block
budget. V2 holds about three or four keys per delegation, and each takes at
most three or four slot writes; the index keys giga does not carry over
(`0x33`, `0x35`) take none. At a million delegations and 10,000 keys per
block, that is about 1,500 blocks, or ten minutes at 400 ms blocks. Pacific-1
has far fewer: 79,756 delegations and about 320,000 V2 keys, or about 32 blocks.

**Measured size.** Pacific-1 around height 250,516,000 (2026-12-24) has 79,756
delegations from 62,731 delegators. Copying its staking and distribution records
writes about 784,000 slots, 2.45 for each V2 key:

| Giga record | Slots | Total |
|---|---|---|
| `delegations` | 1 per delegation | 79,756 |
| `delegationsByDelegator` | 2 per delegation, 1 per delegator | 222,243 |
| `delegationsByValidator` | 2 per delegation, 1 per validator | 159,601 |
| `delegatorStartingInfo` | 2 per delegation | 159,512 |
| `validatorHistoricalRewards` | 2 per record, about one record per delegation | at most 159,822 |
| everything else: 89 validators, 115 unbonding entries, 13 redelegation entries, 66 slash events, 106 withdraw addresses, params | varies | about 3,200 |
| **Total** | | **about 784,000** |

As a rule, slots ≈ 9 × delegations + delegators + 3,500. The delegations were
listed over public RPC, and their shares add up to every validator's
`delegatorShares` but one's, which took a delegation during the listing. The historical rewards total is a bound from F1's reference
counts, and the V2 key count assumes the `0x37` index is fully populated.
Slashing state is not included: about 8,500 more slots, or 33,000 if every
missed-block word is non-zero.

**Where V2 state is read from.** The sweep would read V2 through an interface
implemented in `evmonlyapp`, so `giga/evmonly` only sees decoded records. The
`Migrate*` functions in the staking and distribution packages turn each one into
the slots it becomes; nothing calls them yet. Every node needs the frozen V2
state as of the cutover for the whole sweep, including nodes that state-sync
during it. If the existing memiavl-to-flatkv migration has moved staking and
distribution into flatkv by then, that store may serve as the source.

**What still runs during the migration.** Turning the precompiles off stops
user writes, but some work is driven by the chain itself:

- Unbonding and redelegation maturity could pause, with entries that come due
  paid on the first block after the migration.
- Gov could defer any tally that would start during the migration.
- Whether the validator set can change during the window (jailing for downtime,
  validators finishing their unbonding) is open. The per-validator records are
  migrated first, so it is possible, but freezing the set is simpler.
- Whether rewards accrue during the window depends on Principle 3.

---

## Principle 3: applying rewards during execution is not designed yet

How fees and inflation are collected and credited each block is a separate
design. This proposal does not try to answer it; it aims to keep the storage
able to carry whatever that design decides, and lists the assumptions it would
need to confirm.

**What the storage would support.** With F1, crediting rewards only touches
per-validator records: the validator's outstanding rewards, current rewards and
commission. Distribution could expose two Go entry points for that:

- `AllocateTokensToValidator(state, from, validator, amount)`: moves funds into
  the distribution escrow and splits commission as V2 does;
- `FundCommunityPool(state, from, amount)`.

The rewards code would call these and write no distribution slots directly.

**What it would not support cheaply.** Anything that writes to every delegation
on a schedule. With F1, a delegation is written only when its owner acts. A
design that pushes rewards to each delegator every epoch would be on the order
of a million state writes per epoch.

**Assumptions for the rewards design to confirm or replace:**

- Rewards are allocated in a new BeginBlock step, before slashing and before any
  transaction, using the previous block's votes. The giga executor has no
  BeginBlock hook today.
- The fee pot is for the rewards design to define. Giga's coinbase and base fee
  are zero today.
- Minting belongs to the rewards design. pacific-1's release schedule is empty.
- Power and the bonded set are read, not copied: the committee that served a
  block from the app, which holds it in the epoch registry, and delegations
  from staking.
- A block's rewards go only to the committee that served it, split by committee
  power, and within each member among its delegators by the shares they hold,
  as in V2. Both hold still through an epoch, and they match: committee power
  is the snapshot taken two epochs before, which counts the operations that take
  effect at the end of the epoch before, and delegations change only at epoch
  ends (see *Staged operations*). A delegation's rewards are settled before every change to it,
  through staking's delegation hooks, so staking keeps no history of past
  delegations. Validators outside the committee earn nothing, as jailed
  validators earn nothing in V2. A member with no delegator shares left cannot
  pay its part to anyone, and V2 sends such a part to the community pool.
- `communityTax` and the proposer reward params stay in distribution's params
  (all zero on pacific-1).

---

## How the pieces could fit together

**Funds in escrow addresses.** The tokens would be the balances of derived
addresses, the pattern gov uses for deposits:

| Escrow | V2 module account | Holds |
|---|---|---|
| staking bonded escrow | `bonded_tokens_pool` | bonded validators' tokens |
| staking not-bonded escrow | `not_bonded_tokens_pool` | unbonded validators' tokens and unbonding entries |
| distribution escrow | `distribution` | outstanding rewards and the community pool |

Escrows and records both hold wei. Each payout would check the escrow balance
before moving funds.

**Precompiles call each other in Go.** Staking would define a hooks interface
equivalent to V2's `StakingHooks`, and `evmonlyapp` would wire distribution and
slashing into it. Gov would read staking through an adapter, so no precompile
package imports another.

**Block order follows V2.** BeginBlock would run rewards, then slashing.
EndBlock would run gov, then staking: the migration sweep while it is running,
then the validator set update, then the three queues. Each EndBlock step would
follow gov's fail-safe rule: each item runs in its own snapshot, a failure
reverts that item and is reported, and the block does not halt. Two guards
would sit where every path passes: the validator set update never sends a set
with zero total power, and a payout that finds its escrow short leaves the
funds where they are and reports it.

---

## Checklist before the migration

Proposed steps on pacific-1 before a cutover height is chosen.

1. **Confirm there are no CosmWasm delegators.** The proposal keys everything by
   EVM address. A CosmWasm contract has a 32-byte address with no EVM
   equivalent, so its delegations would have no owner on giga. Walk every
   delegator in `0x31`, `0x32` and `0x34` and flag any 32-byte address. The same
   walk can flag multisig and module accounts, and any account that has never
   signed a transaction (no public key in x/auth, so no derivable EVM address).
   Each one found needs a decision: undelegate it before cutover, or map it some
   other way. On 2026-12-24, 8 delegators in `0x31` had 32-byte addresses, with
   58 delegations between them, and `0x32` held 7 unbonding delegations from
   32-byte addresses.
2. **Confirm every reward balance is usei.** Multi-denom rewards are going away,
   and the proposal stores a single amount. Check the community pool and every
   validator's outstanding rewards and accumulated commission. If another denom
   is present, one fix is to force a distribution before cutover: withdraw all
   delegator rewards and validator commission so non-usei amounts are paid out
   in V2, leaving only usei to migrate.
3. **Shadow-migrate.** The delegation count sets how long the sweep runs and how
   much the set overhead matters; see *Measured size* for pacific-1's. Run the
   migration against snapshots, more than once, before doing it for real. Each
   shadow run could report how many blocks the sweep took, any entries in
   `migrationFailures`, and these invariants:
   - each validator's `delegatorShares` equals the sum of its delegations'
     shares;
   - the bonded escrow equals the total tokens of bonded validators, and the
     not-bonded escrow equals unbonded validators' tokens plus every unbonding
     balance;
   - the distribution escrow covers every outstanding reward plus the community
     pool;
   - a sample of delegators' pending rewards computed on giga matches V2, ×10¹².

---

## Not yet covered

Known gaps that need an owner or a decision.

- **Vesting accounts.** V2 tracks delegated vesting and delegated free amounts
  on vesting accounts. Giga has no vesting accounts; what happens when a
  vesting delegator undelegates is undecided.
- **Bank balances and escrow funding** at cutover belong to the bank migration.
- **Validator operations through authz.** Some operators run validator
  operations through authz grants, which the giga precompiles would not
  support.
- **Signing state at cutover.** Whether missed-block windows, jail times and
  tombstones copy as they are, or liveness windows restart, is undecided.
- **Slashing stake.** Both slash fractions are zero on pacific-1. The proposal
  pins them at zero and defers slashing unbonding and redelegation entries.
- **Existing callers of the V2 precompiles.** Contracts calling the V2
  selectors would get a revert naming the method to use instead.
- **Events.** Indexers and explorers would move from Cosmos events to EVM logs.
- **Parallel execution.** The escrows, `lastTotalPower` and the validator
  records make staking transactions conflict with each other. Custom
  precompiles run sequentially today.
- **In-flight gov proposals** at cutover belong to gov's migration.

## Open questions

1. Power index: what cap on ranked validators, and what minimum to create
   one? And is gas per place moved the right charge for a reorder?
2. Prefix walks: does `validatorSet` stay? And do the remaining sets and the
   power index stay in slots, or move to ordered flatkv keys?
3. Reward and pool amounts: whole wei, or 1e18-scaled wei?
4. Is the clamped queue behaviour acceptable: a redelegation from an unbonding
   validator held to the chaining rule for longer, and new entries waiting
   behind older ones after a shortened `unbondingTime`?
5. Do the gov changes (counting lock and stored bonded set) land in the gov PR
   stack or with the staking work, and is a tally lock of a couple of minutes
   acceptable for very large proposals?
6. Is the validator set frozen during the migration, or can it change?
7. Who owns the V2 read side of the sweep, and can the flatkv copy serve it?
