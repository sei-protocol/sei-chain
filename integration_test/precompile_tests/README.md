# precompile_tests

Self-contained module for verifying Sei's **custom EVM precompiles** end-to-end
against a live Sei chain. Sibling of `integration_test/rpc_tests/` and built on
the same conventions (bootstrap-once state seeding, one spec file per subject,
serial single-process run, mochawesome reports); like that suite it deliberately
imports nothing from top-level test utilities — everything it needs lives under
`integration_test/precompile_tests/` with its own `package.json`, `tsconfig.json`
and Hardhat compile config.

## Scope boundary vs. rpc_tests

- **rpc_tests** owns *how precompile transactions surface through `eth_*`
  endpoints* (receipt schema, logs, gas fields, blocks).
- **precompile_tests** (this suite) owns *precompile method semantics*: per-method
  behavior, error handling, and Cosmos-side state effects.

Don't duplicate an assertion across the boundary — e.g. the staking-precompile
`Delegate` log shape in `eth_getLogs` belongs to rpc_tests, while "delegate
actually creates a delegation the staking module can see" belongs here.

## What this suite proves

There is no geth reference for precompiles (they are Sei-only, like `sei_*` RPC
methods). The **parity oracle is the chain itself**: EVM-side effects and
precompile-reported values are asserted against Cosmos-side queries (bank
balances, associations, …) over RPC/REST. For every precompile, the spec file in
`precompiles/` answers:

- **Happy path & state parity.** The method works and its effect/answer matches
  the Cosmos-side truth.
- **Error handling.** Bad input reverts, and out-of-gas failures never leak a
  Go panic — a consensus-relevant guard inherited from the legacy suite. (The
  precise OOG shape differs per precompile: bank/addr executors convert the
  gas-meter panic to `execution reverted`, while a starved staking call runs
  out inside the cosmos store layer and surfaces a location-tagged
  `out of gas` error instead.)
- **Dispatch semantics.** Real `CALL` / `STATICCALL` / `DELEGATECALL` from
  deployed contract bytecode (via the `PrecompileCaller` fixture) behave
  correctly: view methods respond under STATICCALL, state-changing methods
  reject readOnly and delegatecall contexts, payable rules hold. This is the
  layer the Go unit tests under `precompiles/` cannot exercise — they invoke
  executors directly and bypass interpreter dispatch.

ABIs are loaded from the repo's own `precompiles/<name>/abi.json` (the files the
chain binary embeds), so specs can never drift from the deployed interface.

### Current coverage (phases 1–3, wasm-free)

| Precompile | Spec |
|---|---|
| bank (0x…1001) | `precompiles/bank.spec.ts` |
| json (0x…1003) | `precompiles/json.spec.ts` (retirement assertion) |
| addr (0x…1004) | `precompiles/addr.spec.ts` |
| staking (0x…1005) | `precompiles/staking.spec.ts` |
| gov (0x…1006) | `precompiles/gov.spec.ts` |
| distribution (0x…1007) | `precompiles/distribution.spec.ts` |
| oracle (0x…1008) | `precompiles/oracle.spec.ts` (retirement assertion) |
| pointerview (0x…100A) | `precompiles/pointerview.spec.ts` (retirement assertion for the CW lookups) |
| pointer (0x…100b) | `precompiles/pointer.spec.ts` (retirement assertion) |
| auth (0x…100D) | `precompiles/auth.spec.ts` |
| authz (0x…100E) | `precompiles/authz.spec.ts` (retirement assertion) |
| evidence (0x…100F) | `precompiles/evidence.spec.ts` |
| p256 (0x…1011) | `precompiles/p256.spec.ts` (retirement assertion) |
| mint (0x…1012) | `precompiles/mint.spec.ts` |
| params (0x…1013) | `precompiles/params.spec.ts` |
| slashing (0x…1014) | `precompiles/slashing.spec.ts` |
| upgrade (0x…1015) | `precompiles/upgrade.spec.ts` |

Phase 3 (PLT-372) covers the v6.7 non-wasm precompiles and the post-phase-2
methods on bank/staking/gov/distribution (query surface).
Wasm-gated flows (wasmd) stay in a later `wasm/` spec dir
behind a live `isWasmEnabled()` check. The ibc precompile and the
unregistered feegrant precompile (0x…1010) are out of scope.

Hard-won facts encoded in these specs (read before writing a new one):

- **Exact Go error strings never reach `eth_call`** — precompile errors are
  rewritten to a bare `execution reverted` (the oracle, authz, p256, json and
  pointerview CW lookup retirement errors are the exceptions, carrying real
  `Error(string)` data), and no RPC serves them for mined txs either. To assert
  that a call fails, mine it with an explicit `gasLimit` and check its status
  (`expectMinedFailure` in `utils/precompileUtils.ts`).
- **Mining a tx auto-associates its sender**, so "unassociated caller" errors
  can only be exercised via `eth_call`/`staticCall`, never a real tx.
- **Guard tables differ per precompile** — e.g. pointerview accepts
  DELEGATECALL, staking/gov/distribution reject it precompile-wide, and
  `distribution.rewards` accepts value (no non-payable check). Don't
  generalize dispatch tests; copy the per-method guards from the Go source.
- **Staking `delegate`/`createValidator` and gov `deposit`/`submitProposal`
  take whole-usei values**: `msg.value` must be a multiple of 10^12 wei or the
  call reverts with a wei-remainder error. `bank.sendNative` is the exception —
  it forwards wei-precision values (the usei/wei split is handled internally).

## Layout

```
integration_test/precompile_tests/
├── package.json                # module deps + scripts (compile / precompile:* / test:precompile)
├── tsconfig.json               # TypeScript config for the module
├── hardhat.config.ts           # compile-only config: contracts/ -> artifacts/
├── contracts/                  # PrecompileCaller.sol (CALL/STATICCALL/DELEGATECALL fixture)
├── .mocharc.bootstrap.json     # runs _start/ sequentially
├── .mocharc.run.json           # mocha config for the spec run (single process)
├── scripts/run-ci.sh           # orchestrator: deps + compile + wait-for-chain + bootstrap + run + merge
├── config/endpoints.ts         # env-driven endpoints
├── utils/
│   ├── constants.ts            # HD path, WEI_PER_USEI, docker devnet constants
│   ├── format.ts               # regex matchers: ADDRESS / HASH32 / SEI_ADDRESS / …
│   ├── chainUtils.ts           # provider + raw JSON-RPC + waitUntil
│   ├── evmUtils.ts             # EvmAccount + funding + association + contract deploy
│   ├── cosmosUtils.ts          # bank query oracle + admin funding/association
│   ├── precompileUtils.ts      # address book + ABI loading + revert/trace assertions
│   └── testUtils.ts            # typed RuntimeState + claimPool
├── runtime/                    # gitignored, holds runtime.json
├── _start/
│   └── 00_bootstrap.spec.ts    # one-time setup
└── precompiles/                # the actual specs (one file per precompile)
```

New precompiles just need a `<name>.spec.ts` in `precompiles/`; the runner picks
up any `*/*.spec.ts` automatically.

## Runner (recommended)

```bash
cd integration_test/precompile_tests
npm install && npm run compile     # one-time
# start your local Sei devnet first (e.g. `make docker-cluster-start` from the repo root)
npm run precompile:ci              # == bash scripts/run-ci.sh
```

`scripts/run-ci.sh` is the single orchestrator, used both locally and by the
`EVM Module (Precompile & Endpoints) & Precompiles` matrix row in
`.github/workflows/integration-test-matrix.json`. It
assumes a Sei EVM RPC is already reachable (the workflow boots the 4-node
cluster; locally you start it yourself), then end to end:

1. Installs deps (`npm ci`; skip with `SKIP_NPM_CI=true`) and compiles contracts.
2. Waits for the Sei EVM RPC on `:8545` and for the chain to be producing blocks.
3. Runs `precompile:bootstrap` then `precompile:run` in a single mocha process.
4. Merges the per-phase mochawesome JSON into one combined HTML report at
   `reports/merged/precompile-tests.html`.

Knobs: `SEI_EVM_RPC`, `SEI_TIMEOUT`, `SKIP_NPM_CI`.

## Running manually

All commands run from `integration_test/precompile_tests/`.

```bash
# 1. Make sure a local Sei node is up on http://localhost:8545 (the project's
#    usual local devnet, e.g. `make docker-cluster-start` from the repo root).

# 2. Run the suite (single mocha process).
npm run test:precompile      # bootstrap + run, recommended
# or, piecewise:
npm run precompile:bootstrap # writes runtime/runtime.json
npm run precompile:run       # runs every precompiles/*.spec.ts via .mocharc.run.json
```

> **Why a single process.** Every spec shares the one Sei chain and the
> bootstrap's funded-account pool (`claimPool` hands out disjoint slices via a
> module-level cursor, which is only correct in-process), so the suite runs
> serially.

Individual files can be run with `mocha` (which picks up `tsx` via `.mocharc`):

```bash
npx mocha --require tsx precompiles/bank.spec.ts
```

…but only after `npm run precompile:bootstrap` has produced `runtime/runtime.json`.
**Re-run the bootstrap before re-running a state-mutating spec file** (staking,
distribution, gov, …): the `claimPool` cursor resets per process, so a second
run hands the same pool accounts — permanently mutated by the first run
(delegations, validator creation) — to specs whose assertions assume fresh
accounts.

## Configuration

| Variable | Default |
| --- | --- |
| `SEI_EVM_RPC` | `http://localhost:8545` |
| `SEI_COSMOS_RPC` | `http://localhost:26657` |
| `SEI_ADMIN_MNEMONIC` | unset (a random admin is minted and funded via the docker devnet) |
| `PRECOMPILE_TESTS_RUNTIME_STATE` | `runtime/runtime.json` |
| `PRECOMPILE_POLLING_INTERVAL_MS` | `100` (Sei blocks are ~400ms; ethers default 4s is too slow) |

## Authoring a new spec

Structure every spec into the three sections (happy path & state parity /
error handling / dispatch semantics). Rules of the road:

1. **Read-only at runtime.** Bootstrap is the only writer of `runtime.json`. If
   you need new pre-computed state, add it to the `RuntimeState` interface and
   populate it in `_start/00_bootstrap.spec.ts`.
2. **Pool accounts are single-use.** Claim fresh accounts with
   `claimPool(runtime, provider, count, label)` (testUtils), which hands out a
   disjoint slice of `runtime.funded.pool` on every call; never reuse a pool key
   across specs. Association is permanent, so anything a spec associates must be
   a `EvmAccount.random()` wallet or a pool account claimed by that spec.
3. **No imports from repo-level test utilities** — keep this module self-contained.
4. **Assert against the Cosmos oracle.** A state-changing method isn't verified
   by its receipt alone; check the effect through `cosmosUtils` (bank balances,
   etc.), the way a Cosmos-side observer would see it.
5. **Load ABIs via `precompileUtils`** (`precompileContract` / `precompileInterface`),
   never hand-written fragments, so specs track `precompiles/<name>/abi.json`.
6. **Negative tests may go through `rawSei`** to bypass ethers' client-side
   validation when the *node's* behavior is the subject.
