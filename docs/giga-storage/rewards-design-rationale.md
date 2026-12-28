# Giga staking rewards: design

This describes how the EVM-only chain pays staking rewards: how transaction
fees are collected, how new tokens are minted, and how both reach validators
and their delegators. The distribution precompile (`0x1007`) implements it,
following SIP-8.

It builds on two documents in this directory and does not repeat them:

- `staking-design-rationale.md`: how precompile state is laid out in slots,
  staking's epochs, staged operations and epoch snapshot, and the hooks staking
  calls. This document answers the questions its *Principle 3* left open.
- `params-design.md`: how governable params are stored and changed.

Distribution's storage is `DistributionStorage.sol`: V2's x/distribution
records, copied one to one, followed by a few Giga-only values introduced
below.

---

## The short version

1. Every transaction's fee, base fee and tip alike, is paid to one **fee
   collector** address, the block's coinbase.
2. At the end of every block, that block's **base fees go to the DAO**.
3. At the end of each epoch's last block, the **epoch is settled**. Half the
   tips go to the DAO. The other half, plus the tokens minted for the epoch,
   form the **reward pool**, which is split across the validators by voting
   power. Whatever does not divide evenly goes to the DAO.
4. A validator's share is **credited, not paid**. Its commission and its
   delegators' part are recorded in V2's F1 records, and the tokens wait in the
   distribution escrow.
5. Delegators and validators **withdraw** when they choose. A delegator is also
   paid automatically whenever staking changes their delegation.

```
              every tx          end of every block       end of epoch N's last block
 senders ──fees──▶ fee collector ──base fees──▶ DAO
                       │
                       └── tips P ──▶ ½P ──────────────▶ DAO
                                      ½P + mint G = pool Q
                                            │ split by voting power
                                            ▼
                          shares R_i ──▶ distribution escrow ──▶ withdrawals
                          (commission + F1 records)               and auto-payouts
                          leftover D ─────────────────▶ DAO
```

Four principles shape the rest:

1. **Settle once per epoch, at the one point where the epoch's money is
   final.**
2. **Keep V2's F1 accounting.** Rewards are pulled by their owners, never
   pushed to every delegator.
3. **Every wei has a home.** Amounts are whole wei, only floors are used, and
   whatever a floor leaves goes to the DAO.
4. **A problem with money never halts the chain.** A failed step is reported
   and its funds wait or go to the DAO. The one exception is staking's rule for
   hooks.

---

## Fees

### The fee collector

Every block's coinbase is `precompiles.FeeCollector`, `CREATE(0x1, nonce 42)`. That is V2's
EVM coinbase, the EVM address of the `fee_collector` module account. No key
controls it and no contract can be deployed to it, so only distribution moves
funds out.

EVM-only chains pay the coinbase the base fee as well as the tip
(`SeiCoinbaseReceivesBaseFee`), so a block's fees are its gas used times
(base fee + tip), and nothing is burned. A transaction's fee lands there once,
whether it succeeds or reverts, net of refunds. Transactions that are rejected
pay nothing. So the fee collector holds only real charges.

### Base fees leave every block

Distribution's EndBlock is given the block's gas used, and sends gas used ×
base fee from the fee collector to the epoch's DAO. SIP-8 allows base fees to
move as they are collected. Doing so means that, at settlement, the fee
collector's balance *is* the epoch's tips, so nothing has to count tips block
by block.

### Tips wait for settlement

Whatever is left in the fee collector at settlement is the epoch's tips. A
plain transfer into it counts as a tip too.

---

## The DAO

The DAO address is the `distribution` subspace's `daoaddress` param. Governance
can change it, and it can never be zero (see `params-design.md`).

Distribution copies it into `epochDAO` when an epoch starts, which is right
after the previous one is settled. Every DAO payment during the epoch (base
fees, half the tips, leftovers) uses that copy. A proposal that changes the
address mid-epoch takes effect from the next epoch. SIP-8 fixes an epoch's
parameters at its start, and this also means one epoch's money never goes to
two DAOs. A payment to the DAO is a plain balance credit; no DAO code runs.

**The DAO replaces the community pool.** x/distribution adds three kinds of
money to its community pool: rounding dust, the rewards of a validator left
with no stake, and what is left when a validator is removed. Here all three go
to the DAO.
- `communityPool` stays in the layout, and is used only before distribution's
  params are written, when there is no DAO to pay.
- x/distribution's community tax and proposer rewards are not carried over. All
  three params are zero on pacific-1, and SIP-8 sends what they would split to
  the DAO.

---

## Settling an epoch

### When

An epoch is settled at the end of the block that closes it. Autobahn marks that
block with the epoch it closes (`ClosingEpoch`). Settlement runs in
distribution's EndBlock, after the block's transactions, after gov and before
staking.

Why this point:

- All of the epoch's fees are in, and nothing from the next epoch has arrived.
- The tokens to mint can be measured up to this block's time.
- Staking has not yet applied the operations due at this epoch's end, so its
  bonded set is still the committee that served the epoch.

Settling at a fixed point keeps each epoch's money apart from the next one's
without per-epoch pools or "due" markers. SIP-8 allows settling later in the
next epoch, to leave time for liveness evidence to arrive. There is no
liveness score yet, so there is nothing to wait for (see *Not yet covered*).

### Exactly once

`nextSettlementEpoch` stores the epoch the next settlement pays. A closing
block settles when its epoch is at or past that value, and then advances it to
the epoch after. A "last settled" value could not say "none yet", because
epoch 0 is a real epoch.

The first EndBlock after distribution's params are written starts things off.
It fixes `epochDAO` and makes the epoch that block is in the first to be
settled.

### Who is paid: the committee

Settlement pays the validators that served the epoch, weighted as consensus
weighted them.

It reads staking's stored bonded set, `lastValidators`. When epoch N is being
settled, that set is the one staking stored at the end of N−1, and it is
exactly N's committee:

- N's committee is the snapshot staking took at the end of N−2.
- That snapshot projected the staged operations the end of N−1 applies, and
  the projection is exact (see *Staged operations* in the staking document).
- The bonded set changes only at epoch ends, so nothing has moved it since.

Each validator's weight is its consensus power, ⌊tokens ÷ 10¹⁸⌋, i.e. whole
SEI. That is the number consensus counted, and it differs from exact stake by
less than 1 SEI per validator.

Why not the other sources:

- **Staking's epoch snapshot.** Staking keeps only the latest snapshot, and at
  settlement time that is already the committee of N+1.
- **The app's epoch registry.** It is app state, and precompiles read only EVM
  state, so it would need new plumbing to reach them. The bonded set holds the
  same thing for free. It can be revisited if the two ever stop matching.

**One known mismatch.** Consensus runs on the configured validators and weights
until staking takes its first snapshot, which covers the first two epochs after
staking starts. Settlement in those epochs pays staking's genesis validators,
by their stake.

### The math

For epoch N, all in wei:

| Term | Meaning |
|---|---|
| P | the epoch's tips: the fee collector's balance at settlement |
| G | the epoch's mint (see *Minting*) |
| sᵢ, S | validator i's consensus power, and the committee's total |
| H = ⌊P / 2⌋ | the DAO's half of the tips (an odd wei stays in the pool) |
| Q = G + P − H | the reward pool |
| Rᵢ = ⌊Q · sᵢ / S⌋ | validator i's share: multiply first, floor once |
| D = Q − ΣRᵢ | the leftover, to the DAO: under 1 wei per validator |

Every wei collected or minted ends up with a validator or the DAO:
B + P + G = ΣRᵢ + (B + H + D), where B is the base fees already sent to the
DAO during the epoch. If the committee is empty (S = 0), the whole pool goes
to the DAO.

The funds then move:

1. G is minted into the fee collector.
2. ΣRᵢ goes from the fee collector to the escrow.
3. Everything left goes to the DAO, so the fee collector ends the epoch empty.

**Example.** Two validators have power 30 and 10, the epoch collected 10 SEI of
tips, and the schedule releases 20 SEI. Then:

- H = 5 SEI goes to the DAO, and Q = 25 SEI.
- The first validator is credited 18.75 SEI and the second 6.25 SEI.
- D is 0, so the DAO receives 5 SEI in all.

When liveness lands, each share becomes ⌊Q · sᵢ · Lᵢ / S⌋, with Lᵢ between 0
and 1. What a validator does not earn falls into D, so it reaches the DAO with
no other change.

---

## Minting

### The schedule

New tokens follow V2's token release schedule (x/mint), with the same amounts
and the same end dates. pacific-1's schedule has ten yearly periods, from 15
August 2023 to 14 August 2033. The current period releases 165M SEI between
15 August 2026 and 14 August 2027.

### Prorated by time

Each settlement mints the share of the current period for the time since the
last mint:

G = ⌊remaining × (t − lastMintTime) ÷ (periodEnd − lastMintTime)⌋

Here t is the closing block's time in nanoseconds, and the result is
subtracted from `remaining`.

- **Why time, not V2's once a day.** Epochs are counted in blocks, so their
  length in time varies. A daily mint would put a whole day's amount into
  whichever epoch holds the day boundary. Prorating by time gives every epoch
  its share at the schedule's rate.
- **Nothing is lost to rounding.** The floor stays in `remaining` and is
  minted later. A period that t has passed releases everything it has left,
  and minting continues from the next period's start. So each period mints
  exactly its total.
- **Gaps and the end.** A gap between periods releases nothing, and after the
  last period G is zero.
- **After an outage,** the next settlement catches up at once. V2 spreads the
  missed days over the rest of the period instead. The totals and the end date
  are the same either way.

Minting is a balance credit to the fee collector, made only by settlement.
There is no mint precompile.

### Storage

Two Giga-only state variables follow the V2 records:

- `releaseSchedule`: the periods, each with a start, an end (Unix nanoseconds)
  and an amount (wei). It is written once at genesis. Writing it checks that
  there are 1 to 64 periods, in order and not overlapping. A chain that releases
  no tokens writes no schedule.
- `mint`: how far minting has got. It holds the current period's end, the time
  of the last mint, and what is left of the period. A period is copied in when
  minting reaches it.

The schedule is not a param. Params store one-word values, and the schedule is
a list. In V2 it is a mint param that governance can change, so a governance
path for it is open (see *Open questions*).

A chain that starts mid-schedule mints nothing for periods that have already
ended. A period still in progress releases its whole amount over what is left
of it.

---

## Crediting rewards: F1

### Why pull, not push

Paying every delegator each epoch would cost one write per delegation, on the
order of a million writes. F1 does a few writes per committee member, at most
100, and keeps records from which each delegation's rewards can be computed
when its owner acts. It is also what V2 runs, so pending rewards carry over at
migration without settling every delegation.

### F1 in brief

Each validator keeps one running number: rewards earned per staked token so
far. Settlement raises it by the delegators' part divided by the validator's
total stake. A delegation remembers its stake and the value of the number when
it started, and is owed stake × (number now − number then). Withdrawing pays
that and restarts the delegation at the current value. Any change of stake
first pays what is owed at the old stake, so each stretch of a delegation has
one constant stake.

For example, Alice delegates 100 and Carol 300. Settling 40 raises the number
by 40 ÷ 400 = 0.1, so Alice is owed 10 and Carol 30. Bob then joins with 400
and is owed nothing yet. Settling 80 raises it by 80 ÷ 800 = 0.1 again, so
Alice is owed 20, Carol 60 and Bob 40.

V2 saves writes by adding settlements to the validator's open *period* and
folding them into the running number only when a delegation changes. Each
closed period keeps the number it reached and a count of the delegations that
started there, so it can be deleted once none do. The records keep V2's shape:

| Record | Holds |
|---|---|
| `validatorCurrentRewards` | the open period and the rewards credited to it |
| `validatorHistoricalRewards` | each closed period's rewards per token, and how many delegations still start from it |
| `delegatorStartingInfo` | each delegation's starting period, height and stake |
| `validatorAccumulatedCommission` | commission not yet withdrawn |
| `validatorOutstandingRewards` | everything credited to the validator and not yet paid |
| `validatorSlashEvents` | slashes, which lower the stake later periods pay |
| `delegatorWithdrawAddr` | where a delegator's rewards are paid, if not to itself |

### The escrow

Credited rewards sit in `DistributionEscrow`, an address derived the way
staking derives its escrows, like V2's distribution module account. Its
balance equals the sum of every validator's outstanding rewards:

- settlement puts each share in;
- withdrawals, automatic payouts and commission take from it;
- a removed validator's leftover goes from it to the DAO.

Every payout checks the balance before moving funds.

### Commission

When a share is credited, ⌊share × rate⌋ is the validator's commission and the
rest goes to its delegators' open period. The rate is the validator's
commission rate in staking at the moment of settlement.

### Keeping the records in step with staking

Staking calls distribution's hooks whenever it changes a validator or a
delegation:

| Staking event | Distribution |
|---|---|
| a validator is created | starts its records |
| a delegation is created | closes the validator's open period |
| a delegation's shares are about to change | pays what the delegation is owed |
| a delegation was changed | restarts its record at the new stake |
| a validator is removed | pays its commission, and sends its leftover to the DAO |

Because staking stages operations (see the staking document), a change
requested during epoch N plays out like this:

1. The change is checked and staged, and nothing moves.
2. It is counted in the snapshot taken at the end of N, so it first weighs in
   N+2's committee.
3. Staking applies it at the end of N+1, after distribution has settled N+1.
   The hooks fire then.
4. The delegation is first paid under its new stake by N+2's settlement, the
   first epoch whose committee counts it.

Stake that is leaving earns through N+1 and is paid out when the change
applies. A withdrawal requested while a change is pending pays up to the last
settlement, under the old record.

A hook that returns an error fails the block, which halts the chain
(staking's rule; see *Staged operations*). So distribution's hooks return an
error only when its records are corrupted. They never return one over a
business condition.

### Whole wei

V2 keeps amounts as decimals. Here amounts are whole wei, and rewards per
token are 1e18-scaled.

- Truncation leaves under 1 wei per delegation per period in a validator's
  outstanding rewards. That dust reaches the DAO when the validator is removed.
- A delegation is never paid more than its validator's outstanding rewards.

---

## The precompile

`0x1007` is V2's distribution precompile address, and `Distribution.sol` is its
interface.

| Calls | Queries |
|---|---|
| `setWithdrawAddress(address)` | `rewards(address)`: every delegation's rewards and the total |
| `withdrawDelegationRewards(address)` | `delegationRewards(address,address)` |
| `withdrawMultipleDelegationRewards(address[])` | `validatorOutstandingRewards(address)` |
| `withdrawValidatorCommission()` | `validatorCommission(address)` |
| | `delegatorWithdrawAddress(address)` |
| | `params()` |

- **Withdrawals pay at once,** inside the transaction, everything owed up to the
  last settlement. Nothing is queued.
- **Changes from V2's interface:**
  - validators are addressed by operator address instead of bech32 strings;
  - amounts are a single `uint256` of wei instead of a list of coins;
  - V2's string variants, `validatorSlashes`, `delegatorValidators` and
    `communityPool` keep their selectors but revert with a reason naming what
    to use instead, as the params precompile does for its retired method.
- **Withdraw addresses:**
  - setting one requires the `withdrawaddrenabled` param;
  - the fee collector and the staking and distribution escrows are refused,
    since paying into them would mix rewards with funds they account for.
- **Gas** is flat per call plus a per-byte charge, priced like staking's.

---

## Order in a block, and wiring

EndBlock runs gov, then distribution, then staking:

- **Gov comes first, as in V2.**
- **Distribution comes before staking,** so an epoch is settled before staking
  applies the changes of its end and moves the bonded set.

Both are wired into the app from `autobahn` in `genesis.json`: staking from
`evm_staking`, and distribution from `evm_distribution`, which requires
`evm_staking`. With both set:

- distribution is registered beside staking;
- staking runs distribution's hooks, then gov's;
- distribution's BeginBlock writes its params and release schedule at the
  start of the chain's first block, ahead of staking's genesis. That is V2's
  BeginBlock order (upgrade, distribution, staking), and it means the hooks
  keep records of the genesis validators from the start.

Distribution only starts at a chain's first block. Its hooks, its EndBlock and
its calls all do nothing until its params are written. A gov param change
cannot write them first: it is refused for distribution until genesis has
written them. So a chain that began without `evm_distribution` runs staking
as before, even on a node that sets it.

Starting rewards on a chain whose staking is already running is not supported
yet. It needs records for every existing validator and delegation, created at
the starting height, since only the hooks create them. It also needs a rule for
the fees the fee collector holds by then, which the first settlement would
otherwise pay out as one epoch's tips.

---

## When something goes wrong

| Problem | What happens |
|---|---|
| The fee collector cannot cover a block's base fees | they stay, and become part of the epoch's tips; reported |
| The stored release schedule does not add up | nothing is minted and the tips settle as usual; once the schedule is repaired, the mint catches up by time; reported |
| Settlement cannot be made (the bonded set does not add up) | it writes nothing, and the next epoch's settlement pays both: tips accumulate, and the mint catches up by time; reported |
| A committee member has no distribution records | its share goes to the DAO; reported |
| A hook finds corrupted records | the block fails and the chain halts, as staking requires |
| The escrow cannot cover a withdrawal | the call reverts |

---

## Departures from x/distribution

| x/distribution | Here | Why |
|---|---|---|
| allocates every block, from the previous block's votes | settles once per epoch, by committee power | SIP-8; the committee changes only per epoch |
| proposer rewards and community tax | none; their share goes to the DAO | SIP-8; all zero on pacific-1 |
| community pool | the DAO | SIP-8 |
| decimal amounts | whole wei, 1e18-scaled rewards per token | EVM-native types; dust goes to the DAO |
| a delegation started in the current block is owed nothing | the periods alone decide | V2 credits at a block's start, but here settlement credits at its end, after the transactions that may start a delegation |
| x/mint releases a day's amount once a day | prorated by time at each settlement | epochs vary in length |
| the release schedule is a governable mint param | written once at genesis | params hold one-word values; see *Open questions* |

---

## Not yet covered

- **Liveness.** SIP-8 weighs each validator's share by how much of its block
  production, voting and state attestation it did. Consensus does not supply
  that evidence yet, so every validator scores 1. When it does, settlement may
  move later into the next epoch to give the evidence time to arrive.
- **Slashing.** F1 already reads slash events. Staking needs a hook that tells
  distribution about a slash so it can record one.
- **Commission changes within an epoch.** Genesis validators have a 0% rate. A
  validator created by `createValidator` sets its own, and `editValidator`
  changes it at once. Settlement applies the rate at the epoch's last block to
  the whole epoch, so a change late in an epoch counts for all of it, where V2
  applies it only to later blocks. Fixing each validator's rate at the epoch's
  start, as `epochDAO` fixes the DAO address, would close that.
- **Migration from V2.**
  - Records copy one to one, as the staking document describes.
  - The community pool, and the sub-wei dust left by V2's decimals, move to the
    DAO.
  - The mint state comes from V2's minter: what remains of the current period,
    with minting resuming at the start of the day after its last mint.
- **Tail emission** after the schedule ends, which SIP-8 leaves to a later SIP.
- **The cost of the hooks at epoch ends.** The hooks add storage work to every
  staged operation that staking applies. The surcharge staking charges when an
  operation is staged was calibrated without them, so it should be measured
  again.

## Open questions

1. **Weights.** Is whole-SEI consensus power acceptable as the weight, where
   SIP-8 speaks of stake? It matches what consensus counted, and the rounding
   goes to the DAO.
2. **The first two epochs.** Is paying them by genesis stake acceptable, rather
   than by the configured weights consensus used?
3. **The release schedule.** Should governance be able to change it, as in V2?
   That would need a list-valued param, or a distribution method that a passed
   proposal calls.
4. **Short escrow inside a hook.** Today a hook payout that finds the escrow
   short fails the block. Should it pay what is there and report the rest
   instead?
