# EVM RPC SPECS
EVM RPCs live under `evmrpc/` folder.

## HTTP middleware order (JSON-RPC)

When JWT is configured, unauthenticated requests are rejected before the byte
budget is touched:

```
jwt → requestSizeLimiter → rateLimitMiddleware → seiLegacyHTTPGate → gzip → vhost → cors → rpc.Server
```

Without JWT:

```
requestSizeLimiter → rateLimitMiddleware → seiLegacyHTTPGate → gzip → vhost → cors → rpc.Server
```

`requestSizeLimiter` caps each body with `http.MaxBytesReader`, charges the
global `max_concurrent_request_bytes` budget incrementally as body bytes are
read (64 KiB batches), and enforces `body_read_idle_timeout` between body
chunks via an idle timer that only sets the connection read deadline when a
stall actually expires (HTTP 408 on stall, HTTP 429 on mid-read budget
exhaustion). net/http's `ReadTimeout` is left untouched during normal reads.

EVM RPCs prefixed by `eth_` and `debug_` on Sei generally follows [Ethereum's spec](https://www.quicknode.com/docs/ethereum/api-overview). However, there are some notable distinctions.

- **Pending** - Sei has instant finality and thus has no concept of `pending` blocks. However, the RPCs still accept `pending` for applicable parameters, and will treat it equivalent to `final`/`safe`/`latest`.
- **No Uncle** - Sei does not have the concept of uncle blocks, so any endpoint relevant to uncle is not supported.
- **No Trie** - Sei does not store states in a trie, so any endpoint relevant to the trie data structure is not supported.
- **No PoW** - Sei has never used proof-of-work, so endpoints like `eth_mining` and `eth_hashrate` are not supported.
- **No Blobs** - Sei does not support EIP-4844 blob transactions. `eth_blobBaseFee` returns JSON-RPC error code `-32000` with message `blobs not supported on this chain`.
- **Pruned receipts** - A node's receipt store can start later than its block store, typically after a state-sync or snapshot restore. For a method that takes a block identifier or range, a height below the receipt floor returns JSON-RPC error `-32000` (`requested height N receipts have been pruned; earliest available is M`; ranges use the `ComputeBlockBounds` wording) rather than an empty or `null` result. `eth_feeHistory` instead starts its window at the receipt floor. Lookups by transaction hash (`eth_getTransactionReceipt`, `eth_getTransactionByHash`) still return `null` below the floor: a hash carries no height to compare. `filterTransactions` omits transactions whose receipts are missing, so a new handler that serves a block identifier must call `EnsureReceiptHeightAvailable` first.
- **`milliTimestamp`** — BEP-520-compatible block-header field carrying the header time as a hex quantity of **Unix milliseconds**, alongside the standard `timestamp`, which stays in **whole seconds** because every Ethereum client reads it that way. Sei block intervals are shorter than a second, so `timestamp` repeats across consecutive blocks. `milliTimestamp` is **not** unique per block either: under Autobahn a proposal spaces consecutive blocks by 1µs (`minTimestampDiff`), so blocks less than a millisecond apart tie. Unrelated to the seconds-based values feeding fork rules and the `TIMESTAMP` opcode (`vm.BlockContext.Time`, `MakeSigner`, `ethtypes.Header.Time`) — those must stay in seconds.
- **`mixHash`** — carries the block's PREVRANDAO, `types.PrevRandao(blockTime)`: a hash of the proposer-chosen block time, not randomness. It is the value `eth_call`, `eth_estimateGas` and `debug_trace*` see for opcode `0x44`, and equals what the block's EVM executed with. The synthetic genesis block reports zero. Blocks executed before v5.6.0 ran with a different PREVRANDAO derivation, so the reported value for those heights is not what their EVM saw.
- **Four separate encoders build block headers.** A field added to one is silently absent from the other three, so a new header field has to be added to all four:
  - `EncodeTmBlock` — `eth_getBlockByNumber` / `eth_getBlockByHash`
  - `encodeGenesisBlock` — the synthetic genesis block; both of the above return it early, before `EncodeTmBlock` is reached
  - `encodeCommittedBlock` — `eth_subscribe("newHeads")` under Autobahn
  - `encodeTmHeader` — `eth_subscribe("newHeads")` under CometBFT
- **A `newHeads` header reports what `eth_getBlockByNumber` reports** for `logsBloom`, `gasUsed` and `baseFeePerGas`. Both newHeads paths derive the first two from the block's receipts through `listedReceiptTotals`, as `EncodeTmBlock` does, and the base fee from the parent's state through `pickHeadBaseFee`. Commit queues receipts for an asynchronous write, so a header waits up to `newHeadReceiptsTimeout` for them. When they are not written by then, or a receipt read fails for any reason other than the receipt not existing, it reports a `logsBloom` with every bit set, which gives a client that filters on it false positives only, and the `TxResult` gas as `gasUsed`. Never report an all-zero bloom for a block whose receipts were not read: it tells clients the block has no logs. A block that gets no header, because the newHeads goroutine fell behind and its event was dropped upstream or because its base fee or its own state was unavailable, is logged at error level and counted in `evmrpc_newheads_dropped_blocks_total`.
- **Explicitly unsupported RPCs (same `-32000` pattern)** — Methods are registered so clients get a clear error instead of `-32601` method not found:
  - `debug_getRawBlock`, `debug_getRawHeader`, `debug_getRawReceipts`, `debug_getRawTransaction`
  - `eth_newPendingTransactionFilter`
  - `eth_syncing`
  - `eth_getProof` — deprecated rather than permanently incompatible; the message directs callers who need proofs to the Sei team.
- **Log filters poll from a cursor.** `eth_newFilter` fixes where its polls start, once: a numeric `fromBlock` (or `earliest`, which is block 0) as given, otherwise the block after the head at creation; a numeric `toBlock` below that start is rejected. Each `eth_getFilterChanges` scans from that cursor to the head, or to a numeric `toBlock` below it; a tag `toBlock` such as `latest` follows the head and never ends the filter. A numeric `fromBlock` above 0 that is below the earliest available block is rejected, while a `fromBlock` of 0 polls from that block. When pruning passes the cursor of a filter, its next poll fails with an error naming the pruned blocks, and the filter continues from the earliest block. A poll covers at most `max_blocks_for_log` blocks, and fewer when its logs exceed the log caps; later polls return the rest. A block whose logs alone exceed the caps fails the poll that reaches it with an error naming the block, and the filter or subscription continues after it. Unlike geth, a numeric `fromBlock` in the past makes the first poll return that history. `eth_getFilterLogs` resolves tags when called and never moves the cursor. `eth_getLogs`, `eth_getFilterLogs` and each `eth_getFilterChanges` poll pass the same admission before reading anything: `eth_getLogs` and `eth_getFilterLogs` are refused for a range over `max_blocks_for_log`, which a poll never covers; a range over 100 blocks takes a token from one node-wide large-query rate limit shared by all three and all clients (`large_log_query_rps`, default 30, 0 disables it), and without one `eth_getLogs` and `eth_getFilterLogs` are refused while a poll scans only the next 100 blocks, so a filter that has fallen behind keeps advancing and catches up as long as it is polled more often than every 100 blocks of chain time (a slower poller falls further behind, and a cut poll looks like any other on the wire); and any read is refused while the worker queue or the DB read semaphore is 80% used, as seen when it arrives and before it takes a token, so a burst of concurrent reads can pass together and only the worker queue's capacity bounds it. The rate and load refusals carry code `-32005` (limit exceeded, retry later). A refused poll leaves the cursor where it was, so the next poll retries the same blocks. Subscription polls are not admitted. `eth_subscribe("logs")` polls through the same cursor logic, and treats a `fromBlock` of 0 with a tag `toBlock`, which ethclient sends for an open-ended query, as an omitted `fromBlock`. A failed subscription poll notifies `{"error": message}` in place of logs, adding the skipped block's `blockNumber` when the subscription continues past an oversized block; any other failure, pruned blocks included, ends the subscription.
- **Block filters.** Under Autobahn, `eth_newBlockFilter` collects hashes from the `BlockHeaderNotifier`, and a filter holding `max_block_filter_hashes` unpolled hashes is removed. Otherwise there is no notifier, and the filter polls the CometBFT block store from a cursor that starts at the block after the head at creation, so no poll returns a block from before the filter existed. Each `eth_getFilterChanges` covers at most `max_block_filter_hashes` heights from the cursor up to the head and returns their hashes oldest first; later polls cover the rest. A block store read failure leaves the cursor where it was, so the next poll retries the same heights. When pruning passes the cursor, before or during a poll, that poll fails with a `-32000` error naming the pruned blocks, and the filter continues from the earliest block. Concurrent polls of one filter may return the same hashes. `eth_getFilterLogs` rejects a block filter as not existing, as geth does.

## `sei_` prefixed endpoints
The legacy `sei_` namespace contains address and Cosmos transaction helpers.

Legacy **`sei_*`** JSON-RPC (EVM HTTP only) are **gated** by the `[evm].enabled_legacy_sei_apis` list in `app.toml` (after `deny_list`). Enforcement is **centralized** in `wrapSeiLegacyHTTP` (see `sei_legacy_http.go`): it inspects the JSON-RPC `method` field only. Wired from `HTTPServer.EnableRPC` via `HTTPConfig.SeiLegacyAllowlist` — handlers do not duplicate gate logic. The surface is **deprecated** and scheduled for removal; **only methods named in that array** are allowed. `seid init` / `DefaultConfig` and **Docker localnet** (`docker/localnode/config/app.toml`) enable all three remaining address/Cosmos helpers. **HTTP 200** for all responses. **Disabled** methods return JSON-RPC `error` code `-32601`, `message` explains not enabled + deprecated, `data` `"legacy_sei_deprecated"`. **Allowed** single-object bodies pass through **unchanged**; JSON **batches** may be subset-forwarded with responses merged by `id` (for requests that include `id`). Per JSON-RPC 2.0, **notifications** (no `id` in the request) do not produce entries in the batch response array, so the merged array is **not** 1:1 with the request batch when notifications are present; if nothing would be returned, the gateway sends an **empty HTTP body** (not `[]`). Optional deprecation signal: HTTP header `Sei-Legacy-RPC-Deprecation` (`SeiLegacyDeprecationHTTPHeader` in `sei_legacy.go`). Coverage: `evmrpc/sei_legacy_test.go` and `integration_test/evm_module/rpc_io_test/testdata/sei_legacy_deprecation/*.iox`.

## `debug_` prefixed endpoints
`debug_trace*` endpoints should faithfully replay historical execution. If a transaction encountered an error during its actual execution, a `debug_trace*` call for it should reflect so. If a transction consumed X amount of gas during its actual execution, a `debug_trace*` call should show that exact amount as well.

**Committed transactions are traced by executing them, not by simulating them.** `debug_traceTransaction`, `debug_traceTransactionProfile`, `debug_traceBlockBy*` and the trace baker go through `replayTracer` (`trace_replay.go`), which hands each transaction of the block to `TxExecutor.DeliverTxWithResult`, the method the app executes blocks with. The tracer's hooks travel on the `sdk.Context` (`WithEVMHooks`) and only `msgServer.EVMTransaction` reads them. When changing this path:
- Never add a second way to execute, prepare, charge or roll back a committed transaction for tracing. If a trace is wrong, the state it starts from is wrong or execution branches on `IsTracing()`; fix that.
- A tracer only watches. `txObserver` stops calling one that panics or times out, and the transaction finishes without it, so whether a trace succeeds never changes the state later transactions see.
- A transaction the chain kept without executing it has a trace like any other. Every tracer reports a failed top-level call with the nonce bump and the gas the replay charged, never an error or an empty trace. Whether that applies is read from the replay's result, not from what the tracer saw: the chain can discard a call the EVM ran.
- `tracing.Hooks` fields are forwarded one by one in `txObserver.hooks`. `TestTxObserverForwardsEveryHook` fails when a go-ethereum upgrade adds one that is not.

`debug_traceCall` is a simulation and stays with `eth_call` and `eth_estimateGas` on `traceCallBackend`.

**Replay check (`trace_replay_check.go`, off by default):** with `trace_replay_check_enabled = true` under `[evm]`, every block that `replayTracer.traceBlock` replays, for `debug_traceBlockBy*` or the trace baker, is compared with what the node committed for it: the status, gas used and EVM logs of each traced transaction with its stored receipt, and every bank balance the replay wrote with the state at that height. Differences that the block's own events account for (payments at the end of the block) are not reported, and module accounts that every block changes after its last transaction are left out. When changing it:
- It only reports. It has no return value, runs once the traces are complete, turns its own panics into skips, and gets at most half of the time the request has left, because `resultUnlessExpired` drops a trace returned after the deadline.
- `writeRecorder` is in the write path of the replay, so it must not do anything that can fail. With the check off it is not installed.
- It does not cover `debug_traceTransaction`, blocks served from the trace cache, blocks traced through `enable_parallelized_block_trace`, or balances the replay did not write, which show up only through receipts.

To run it over a range of blocks, set `trace_replay_check_enabled = true`, make sure `max_trace_lookback_blocks` reaches the first height (negative for no limit), restart, and request the blocks one by one with `noopTracer`, which is never served from the trace cache:

```bash
for h in $(seq "$FROM" "$TO"); do
  curl -s localhost:8545 -H 'Content-Type: application/json' \
    -d "{\"jsonrpc\":\"2.0\",\"id\":$h,\"method\":\"debug_traceBlockByNumber\",\"params\":[\"$(printf '0x%x' "$h")\",{\"tracer\":\"noopTracer\"}]}" |
    grep -q '"result"' || echo "$h was not traced"
done
```

- Metrics (exported with the prefix `sei_chain_`): `evmrpc_trace_replay_check_blocks_total` counts blocks compared in full, `evmrpc_trace_replay_check_mismatched_blocks_total{kind}` blocks with a difference in a `balance` or `receipt`, `evmrpc_trace_replay_check_skipped_blocks_total{reason}` blocks not compared in full (`parallel`, `upgrade`, `cancelled`, `deadline`, `unavailable`, `panic`), and `evmrpc_trace_replay_check_seconds` the time spent. Compared and skipped blocks add up to the blocks replayed. A block traced twice counts twice.
- Logs: logger `evmrpc/trace-replay-check` writes one warning per block with a difference, `block replay differs from committed state`, with the height, up to 20 differences and how many were left out. `tx` is the position among all transactions of the block, for a balance that of the last one to write it. Skips are logged at debug level.

**Tracer gating (deviation from geth defaults):** caller-supplied `TraceConfig.Tracer` values on `debug_traceCall` / `debug_traceTransaction` / `debug_traceBlockBy*` / `debug_traceTransactionProfile` are gated by `[evm]` config in `app.toml`. `trace_allowed_tracers` lists the native geth tracer names callers may request (validated native-only at startup; `muxTracer` nested tracer names are validated recursively with a bounded depth). `trace_allow_js_tracers` (default `false`) is a separate explicit opt-in for request-supplied JavaScript tracer source — upstream geth accepts JS tracers by default, Sei does not. Enabling JS does **not** widen the native allowlist. Validation runs in `validateTraceTracer` (`tracers.go`) before trace-cache lookups and before any tracer is constructed; the default struct logger (no `tracer` field) is always available. `trace_bake_tracers` is held to the same native-only rule at startup.

**Trace cache format version:** the trace baker's cache (`x/evm/keeper/trace_db.go`) is stamped with `traceDBFormatVersion`, and a node deletes every cached trace when it opens a cache stamped with any other version. A change that alters the trace a replay of an already committed block produces (the state `initializeBlock` rebuilds, transaction execution during replay, tracer output or its encoding) must increment `traceDBFormatVersion` in the same PR. Otherwise nodes that baked before the change keep serving the old traces, because cached results are served before any replay and are never pruned under the default `trace_bake_window_blocks = 0`.

## Consistency
RPC responses for historical heights should never change as the blockchain progresses, or as the blockchain code gets upgraded.

## Store-read cancellation

Deadline-aware store reads attach the RPC request context to height-specific `sdk.Context` values through `readStoreAtHeight` or `readStores`. Receipt-store enforcement lives in `Keeper.GetReceipt`, while cached receipt reads enforce the same rule in `getOrSetCachedReceiptErr`; callers propagate those errors rather than adding their own guards. Current point-read APIs such as Cosmos `KVStore.Get`, StateDB, Pebble, and Litt do not accept a request context, so an in-progress point read finishes before the RPC returns the request context error; do not move those reads to abandoned goroutines.

## Exported receivers are RPC surface — treat every export as a new endpoint

`go-ethereum`'s `rpc.Server` registers **every exported method** on a `Service`
struct passed to `RegisterName` (see `evmrpc/server.go`) as a callable JSON-RPC
method, named by lower-casing the method's first letter and prefixing with the
service's namespace (e.g. `InfoAPI.GasPriceHelper` → `eth_gasPriceHelper`).
This applies to `InfoAPI`, `FilterAPI`, `DebugAPI`, and every other struct
registered as a `Service` in `server.go` — there is no separate allowlist step
for "internal" helper methods.

**Any exported method added to a registered API struct is automatically a
live, unaudited RPC endpoint** — with no request validation, no rate-limit
review, and no `sei_*`-style gating unless someone deliberately adds it.

**When reviewing or writing code in `evmrpc/`:** if a change adds, renames, or
un-exports a method on any struct registered via `RegisterName` in
`server.go`, call this out loudly — do not treat it as a routine
rename/refactor. Concretely:

- A new exported method on a registered API struct that is not meant to be a
  public RPC method is a bug, not a style nit. Keep helper/internal methods
  lower-case.
- If a helper genuinely needs to be called from tests outside the package
  (`evmrpc_test`, `evmrpc/tests`), export it via a `*ForTest` wrapper in
  `evmrpc/export_test.go` (see existing examples there) instead of exporting
  the production method itself — `_test.go` files are excluded from
  production builds, so this does not create a real endpoint.
- When reviewing a diff, cross-check any newly-exported method against the
  registered `Service` list in `server.go`; if the receiver type is on that
  list, flag the export explicitly rather than letting it pass as normal Go
  visibility hygiene.
