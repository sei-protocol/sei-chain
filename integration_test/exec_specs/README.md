# Ethereum Execution Specs

This suite runs the upstream Ethereum execution-spec tests against a live,
local Sei devnet through EEST's remote execution mode. It covers the
transaction, RLP, and state-transition vectors that can be represented on a
persistent Sei chain, for Osaka plus the four Amsterdam EIPs Sei activates
(EIP-7708, EIP-7954, EIP-8024 and EIP-8246).

The patch defines that rule set as the EEST fork `SeiAmsterdam`, and the suite
runs with `--fork SeiAmsterdam`. Upstream vectors that branch on those EIPs
therefore expect Sei's post-state, and the EIPs' own tests under
`tests/amsterdam/` run too. Sei activates these EIPs at v6.10; against an older
chain, run with `EEST_FORK=Osaka`. The twelve `test_eip_mainnet.py` smoke
vectors under `tests/osaka/` are marked `valid_at("Osaka")` and so collect
only under `EEST_FORK=Osaka`; the full test directories for the same EIPs run
under SeiAmsterdam.

Despite their names, the `config/osaka-*.list` files select vectors for the
full SeiAmsterdam rule set.

It also runs the legacy `ethereum/tests` `TransactionTests` and `RLPTests`
directly through Sei's pinned go-ethereum fork. Those library-level suites are
fast and do not require a devnet.

The upstream repository and revision are pinned in `scripts/install.sh`. A
versioned compatibility patch adapts the remote runner to Sei without copying
the upstream vectors into this repository. Applicability exclusions are
documented under `config/`, while predicate-based skips and deterministic
sharding live under `plugin/`.

## Run locally

Prerequisites:

- a running four-node devnet (`make docker-cluster-start`)
- Node.js and the dependencies from `integration_test/precompile_tests`
- Python 3.12 and [`uv`](https://docs.astral.sh/uv/)

From the repository root:

```bash
npm ci --prefix integration_test/precompile_tests
seed_key="$(
  npm exec --prefix integration_test/precompile_tests -- \
    tsx integration_test/exec_specs/scripts/prepare_admin.ts
)"
EEST_SEED_KEY="${seed_key}" \
  bash integration_test/exec_specs/scripts/run_suite.sh
```

Run the transaction and RLP fixtures from the repository root:

```bash
bash integration_test/exec_specs/scripts/run_transaction_rlp.sh
```

Run only the converted legacy state tests against the funded devnet:

```bash
EEST_SEED_KEY="${seed_key}" \
EEST_TEST_PATHS_FILE=integration_test/exec_specs/config/ported-static-paths.list \
  bash integration_test/exec_specs/scripts/run_suite.sh
```

`prepare_admin.ts` creates a fresh mnemonic in memory and reuses the existing
integration-test funding and association helpers. The mnemonic is never stored
in this repository. `EEST_SEED_KEY` may also point to another funded,
disposable account when running against a non-local chain.

Local runs strictly validate pending `eth_getTransactionByHash` responses.
CI explicitly sets `EEST_TOLERATE_MALFORMED_PENDING_TX=1` because Sei currently
omits `chainId`, `accessList`, `maxFeePerGas`, and `maxPriorityFeePerGas` from
pending typed-transaction responses. Tolerated validation errors remain visible
as warnings and polling validates the transaction after block inclusion.

## Compatibility patch policy

Most of `patches/sei-compat.patch` adapts EEST's remote runner: it funds
ephemeral accounts, submits transactions in order, polls delayed post-state,
and handles Sei RPC compatibility. Beyond that, it changes three framework
behaviours:

- The `SeiAmsterdam` fork (`forks/forks/forks.py`, exported from
  `forks/__init__.py`): Osaka plus EIP-7708, EIP-7954, EIP-8024 and EIP-8246.
- `valid_before("EIP<n>")` also admits a fork that does not enable EIP-n even
  when it is not an ancestor of the upstream fork that does, so SeiAmsterdam
  keeps vectors such as those marked `valid_before("EIP8037")`. Without it,
  about 400 vectors drop out of collection.
- `Initcode` uses a `PUSH2` copy offset when its prefix is longer than a
  `PUSH1` can address. The remote allocator seeds a contract's storage with
  an `SSTORE` prefix, which exceeds 255 bytes from about 50 slots.

The upstream test-body changes are limited
to cases that cannot otherwise execute faithfully against a live Sei chain:

- `test_chainid.py` and `test_eip150_selfdestruct.py` use the devnet gas price
  instead of fixed legacy prices below Sei's admission minimum.
- Two converted static tests drop `pre_alloc_mutable` because their current
  bodies only create fresh accounts; the marker makes EEST's remote executor
  skip them even though they do not mutate existing pre-state.
- The EIP-150 SELFDESTRUCT tests skip vectors that require restoring a
  precompile's balance, which a persistent remote chain cannot do.
- `test_set_code_txs.py` raises fixed EIP-1559 fee caps above the devnet base
  fee so the transaction reaches the behavior under test.
- `test_selfdestruct.py` zeroes the byte its entry contracts return as runtime
  code. Upstream relies on that memory byte being zero, but it holds part of a
  live-chain contract address and is sometimes `0xEF`, which EIP-3541 rejects.
- `test_transfer_logs.py` (EIP-7708) checks only the transfer log, not the
  balance, for transfers to the system address, which a persistent chain may
  already have funded.

These changes adapt transaction construction or remote-state limitations. They
never change an expected value; at most they drop an assertion a persistent
chain cannot make. Re-evaluate each hunk when updating the pinned EEST
revision.

## Why a vector does not run

Every exclusion carries a comment (in the `config/*.list` files) or a `reason`
string (in `plugin/eest_plugin.py`). Each falls into one of four groups.

### Sei chain defects

- `eip7623-admission` and `eip7623-floor-data-gas`: Sei admission checks
  intrinsic gas but not the EIP-7623 calldata floor, so it accepts a
  transaction below the floor that it must reject
  ([#4068](https://github.com/sei-protocol/sei-chain/issues/4068)). The defect
  is unfixed. CI skips the affected vectors rather than failing them, so a
  green run does not show it. The rules cover EIP-2930 access-list, EIP-7825
  gas-cap and EIP-7954 initcode vectors. Delete both rules when admission
  checks the floor, and do not extend them to vectors that fail for another
  reason.

An exclusion for a chain defect links the issue that reports it. When you add
one, file the issue and put the link in the reason.

### Vectors that assume a different rule set

Sei is correct; the vector hard-codes a rule set without one of Sei's EIPs.
No Sei fix is owed, and the skip can go once the upstream vector is updated.

- `pre-eip7954-code-size`: a ported vector hard-codes the 24 KiB code limit
  that EIP-7954 raises to 64 KiB.
- `eip7954-initcode-floor-fixture`: an upstream fixture asserts the calldata
  floor never exceeds intrinsic gas. That holds upstream only because the
  module stops at EIP-8037, which Sei does not activate; 128 KiB of non-zero
  initcode breaks it.

### Deliberate protocol differences

Sei has no blob transactions, Engine API, beacon roots or execution requests,
and its consensus bounds block size. The `config/osaka-ignores.list` entries
for those features fall in this group. The EIP-4844 point-evaluation
precompile is live on Sei, so its two test files run even though the rest of
`tests/cancun/eip4844_blobs` is ignored.

### Harness and persistent-chain limitations

Everything else: a persistent chain cannot restore a balance or reach genesis,
remote mode cannot build a block or construct certain invalid transactions,
and Sei's 1 MiB transaction size limit rejects some vectors before the rule
under test applies.

## CI

The jobs run only after changes reach `main`:

- Transaction and RLP fixtures run together on one standard runner.
- Regular execution-spec vectors are distributed over eight independent
  devnets.
- The EIP-2929 precompile family is excluded from remote execution because its
  vectors require clean state per test. It will remain disabled until it can
  run through a state-isolated fixture runner.
- Converted legacy state tests also run as one explicit, unsharded partition
  so their established ~18 minute result remains easy to review. The EIP-2929
  family is excluded there for the same persistent-state limitation.

JUnit reports are uploaded per EEST partition and summarized in the workflow
run. Transaction/RLP results are printed directly in their job log.

The workflow runs only after changes reach `main`, so it is not a pull-request
gate. Failures remain visible as failed post-merge workflow runs instead of
being converted into green results.
