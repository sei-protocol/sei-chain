# Autobahn EVM-only integration tests and JSON-RPC

Run the Autobahn integration suite locally with `make autobahn-integration-test`,
or start a four-validator local Docker cluster directly with:

```sh
AUTOBAHN=true DOCKER_DETACH=true make docker-cluster-start
```

For local debugging, follow a validator's `seid` log:

```sh
tail -f build/generated/logs/seid-0.log
```

## EVM-only JSON-RPC

The EVM-only JSON-RPC serves these methods over HTTP (port 8545 by default) and
WebSocket (port 8546 by default). An HTTP request body may be gzip-compressed
(`Content-Encoding: gzip`); the request size limit applies to the decompressed
body.

- Transactions: `eth_sendRawTransaction` (used by `sei-load` and
  `cast publish`), `eth_getTransactionReceipt`, `eth_getTransactionByHash`,
  `eth_getRawTransactionByHash`, and `eth_getTransactionByBlockNumberAndIndex` /
  `eth_getTransactionByBlockHashAndIndex`, which return the transaction at a
  position in a block exactly as the full-transaction block lists it.
- State: `eth_getBalance`, `eth_getTransactionCount`, `eth_getCode`,
  `eth_getStorageAt`, `eth_call`, `eth_estimateGas`, `eth_createAccessList`,
  and `eth_estimateGasAfterCalls` (which applies up to
  `max_estimate_gas_calls` calls before estimating), at the latest block or a
  past one, named by number or hash, still within a full node's retention
  window. `eth_getProof` returns a not-supported error, as on the regular RPC.
- Blocks: `eth_blockNumber`, `eth_getBlockByNumber`, `eth_getBlockByHash`,
  `eth_getBlockTransactionCountByNumber` /
  `eth_getBlockTransactionCountByHash`, and `eth_getBlockReceipts`. Block
  lookups accept any height still within the node's retention window.
  `eth_getBlockReceipts` lists only receipts stored for that block: a rejected
  transaction with no receipt is skipped, and a repeated transaction's receipt
  stays with the block where it first executed. Its tags resolve to the latest
  block whose receipts are indexed, and a block whose receipts are not indexed
  yet returns `null`.
- Logs: `eth_getLogs`.
- Filters: `eth_newFilter`, `eth_newBlockFilter`, `eth_getFilterChanges`,
  `eth_getFilterLogs`, and `eth_uninstallFilter`, polling from a cursor as the
  regular RPC does (see `evmrpc/AGENTS.md`). `eth_newPendingTransactionFilter`
  returns a not-supported error, as on the regular RPC.
- Fees: `eth_gasPrice`, `eth_maxPriorityFeePerGas`, and `eth_feeHistory`.
  `eth_blobBaseFee` returns a not-supported error, as on the regular RPC.
- Node: `eth_chainId`, `net_version`, `net_peerCount`, which counts the nodes
  this node holds a Giga connection with, `web3_clientVersion`, which returns
  `Sei/<seid version>/<os>-<arch>/<go version>` (the regular RPC reports
  `Geth/...`), and `eth_syncing`, which returns `false` while the node is at
  most two view timeouts behind the chain, and go-ethereum's `startingBlock`,
  `currentBlock` and `highestBlock` otherwise. The node is as far behind as its
  head is stale, the longer of the head block's age by its timestamp and how
  long the node has served that head, or as the finalized blocks it holds but
  has not executed take to produce at one block per road interval, whichever is
  longer. `highestBlock` is the highest block the node knows is finalized, so a
  node cut off from its validators reports its own head there. The result
  assumes the node's clock agrees with the block timestamps leaders choose: a
  node whose clock runs more than two view timeouts ahead of them reports
  syncing while it keeps up, and one whose clock runs behind them reports a
  stalled head only once two calls far enough apart both find it unchanged.
- Tracing: `debug_traceTransaction`, `debug_traceCall`,
  `debug_traceBlockByNumber`, and `debug_traceBlockByHash`, with
  go-ethereum's tracers (see
  [Trace transactions](#trace-transactions-with-debug_trace)).
  `debug_getRawHeader`, `debug_getRawBlock`, `debug_getRawReceipts`, and
  `debug_getRawTransaction` return a not-supported error, as on the regular
  RPC.
- Subscriptions, over WebSocket only: `eth_subscribe("newHeads")` and
  `eth_subscribe("logs")`, which polls through the same cursor as a log
  filter as blocks execute.

A lookup for a pending or unknown hash returns `null`. Every other method
returns JSON-RPC method-not-found, and `eth_subscribe` rejects any
subscription other than `newHeads` and `logs`:

- Not supported yet: the other `debug_*` methods, such as
  `debug_traceTransactionProfile`.
- Not planned, because they need something the EVM-only chain does not have
  (Cosmos accounts or stores, server-side keys, or a mempool view), duplicate
  another method, or are development-only: `sei_getSeiAddress`,
  `sei_getEVMAddress`, `sei_getCosmosTx`, `eth_sign`, `eth_signTransaction`,
  `eth_sendTransaction`, `eth_accounts`, `eth_coinbase`, `eth_getNonce`,
  `txpool_content`, `debug_traceStateAccess`, and the `echo` and `test`
  namespaces.

### Known limitations

- Past state needs a full node. `eth_getBalance`, `eth_getTransactionCount`,
  `eth_getCode`, `eth_getStorageAt`, `eth_call`, `eth_estimateGas`,
  `eth_createAccessList`, and `eth_estimateGasAfterCalls` answer a past
  height, block hash, or `earliest` only on a node that keeps the EVM state
  store (a full node, not a validator), and only within its retention window.
  A validator answers only the latest block.
- `pending` in other methods means the latest committed state, and there is no
  mempool view, so a submitted transaction is not returned by hash until it
  executes. Only `eth_getTransactionCount` reads the pending nonce.
- Block fields: `baseFeePerGas` is always zero, `gasLimit` is the current
  limit even for old blocks, and `gasUsed` and `logsBloom` cover one Autobahn
  lane. `stateRoot` is the app hash and `receiptsRoot` the
  results hash, not Ethereum trie roots.
- A block lists every finalized transaction, including rejected ones, and
  `transactionIndex` is the position in that list, so a block's receipts can
  skip positions. Hiding rejected transactions from block results is planned.
- In `debug_traceBlockByNumber` and `debug_traceBlockByHash`, the
  `flatCallTracer`'s `transactionPosition`, including inside `muxTracer`,
  counts only the transactions that executed, so after a rejected transaction
  it is lower than the receipt's `transactionIndex`. `debug_traceTransaction`
  reports the receipt's index.
- `eth_getLogs` covers at most 2,000 blocks and 10,000 logs per query, and a
  bound outside the indexed, retained range returns an error. A log filter's
  `eth_getFilterChanges` poll covers at most as much, and later polls return
  the rest. `eth_feeHistory` covers at most 1,024 blocks.
- A `logs` subscription whose poll fails pushes `{"error": "..."}` in place
  of a log, as the regular RPC does. When one block's logs alone exceed the
  `eth_getLogs` caps, the message also carries that block's `blockNumber`, and
  the stream skips the block and continues; after any other failure the stream
  ends. go-ethereum's `ethclient` cannot decode this message and ends its
  subscription. A stream with a numeric `toBlock` or a `blockHash` also ends
  once delivered, without a final message.
- A `logs` subscription with a `fromBlock` of `0` or `earliest` and a tag
  `toBlock` delivers new logs only, as with no `fromBlock`, because that is how
  `ethclient` sends an open-ended query. Use `eth_getLogs` for that history.
- Blocks and receipts below the node's retention window are pruned: a lookup by
  number returns an error, and a lookup by hash returns `null`.
- Blob (EIP-4844) transactions are not accepted.

`make autobahn-integration-test` starts a local four-validator cluster and,
after a 4,000-transfer load and a contract deploy,
checks every method above except the `debug_trace*` methods on all four
validators, including that they return the same blocks and receipts. It traces
the deploy and its block on the RPC node, which keeps the state history a past
transaction replays on, and a call to the contract on every node. On the RPC
node it also reads the contract's code and slot, calls it, estimates a call to
it alone and after a first call, and builds the call's access list, before and
at the deploy block, by number and by hash, and checks that a validator refuses
a call at a past block. On every node it runs `eth_call`,
`eth_estimateGas`, and `debug_traceCall` with state and block overrides, and on
the RPC node an `eth_call` before the deploy with the contract supplied by a
state override.

### Request and WebSocket limits

The same methods are served over WebSocket on port 8546
(`giga.execution.evm_ws_port`), which also serves `eth_subscribe`.
The `[giga.rpc]` section of `app.toml` sets the limits the server enforces,
with the same defaults as the regular EVM RPC; `0` disables a limit unless
the row says otherwise:

| Key | Default | Limit |
| --- | --- | --- |
| `max_subscriptions_new_head` | 10000 | open `newHeads` subscriptions across all connections |
| `max_subscriptions_logs` | 1000 | open `logs` subscriptions across all connections |
| `max_subscriptions_per_connection` | 100 | open subscriptions on one WebSocket connection |
| `max_request_body_bytes` | 5242880 (5 MiB) | size of one HTTP request body (larger ones get HTTP 413) or WebSocket message (closes the connection with code 1009); must be positive |
| `max_concurrent_request_bytes` | 134217728 (128 MiB) | WebSocket request bytes read and processed at once; values below `max_request_body_bytes` act as `max_request_body_bytes` |
| `ws_admission_timeout` | `30s` | how long a WebSocket connection waits for that byte budget before it is closed with error `-32005`; `0` means 30s |
| `batch_request_limit` | 100 | requests in one JSON-RPC batch |
| `batch_response_max_size` | 25000000 | bytes of responses in one JSON-RPC batch |
| `max_ws_connections` | 2000 | open WebSocket connections; further connections wait |
| `max_estimate_gas_calls` | 100 | calls one `eth_estimateGasAfterCalls` request may apply |
| `filter_timeout` | `120s` | how long a filter lives without being polled |
| `max_filters` | 1000 | installed `eth_newFilter` and `eth_newBlockFilter` filters |
| `max_block_filter_hashes` | 1000 | unpolled blocks a block filter may fall behind by before it is removed |
| `max_concurrent_send_calls` | 4096 | `eth_sendRawTransaction` calls in flight across HTTP and WebSocket; excess calls are refused before decoding or proxying; `0` disables transaction submission |
| `max_concurrent_trace_calls` | 10 | `debug_trace*` calls running at once; a call past it is refused |
| `max_concurrent_simulation_calls` | `4 * GOMAXPROCS` | `eth_call`, `eth_estimateGas`, `eth_estimateGasAfterCalls` and `eth_createAccessList` calls running at once across HTTP and WebSocket; a call past it is refused; `eth_estimateGasAfterCalls` may hold at most half of it |
| `trace_timeout` | `30s` | how long one `debug_trace*` call may run |
| `max_trace_struct_log_bytes` | 33554432 (32 MiB) | output of the default struct logger for each traced transaction; a trace past it fails with `-32005`, unless the request sets a `limit` at or below it, which truncates the output instead |
| `max_state_override_accounts` | 100 | accounts one `eth_call`, `eth_estimateGas`, `eth_estimateGasAfterCalls`, or `debug_traceCall` state override may name |
| `max_state_override_slots` | 1000 | storage slots such a state override may set for one account |
| `default_timeout` | `30s` | how long a method with no `method_timeouts` entry may run, over HTTP and WebSocket, before it fails with error `-32002` |
| `method_timeouts` | `["eth_call=60s", "eth_estimateGas=60s", "eth_createAccessList=60s", "eth_estimateGasAfterCalls=5m", "debug_trace*=0"]` | per-method overrides of `default_timeout`, each `"method=duration"`; a name ending in `*` matches every method with that prefix, and the longest prefix wins; `0` applies no deadline, so `debug_trace*` stays bounded by `trace_timeout` alone; `eth_call`, `eth_estimateGas`, `eth_estimateGasAfterCalls` and `eth_createAccessList` must end up with a positive deadline or the node refuses to start |

A subscription refused by a cap returns an error, and its slot frees when
the client unsubscribes, the connection closes, or a `logs` subscription's
stream ends. A connection is identified by
its remote address, so clients behind one proxy connection share its cap.

### Trace transactions with `debug_trace*`

`debug_traceTransaction`, `debug_traceCall`, `debug_traceBlockByNumber`, and
`debug_traceBlockByHash` run go-ethereum's tracing API, so requests and
responses have go-ethereum's shape. Without a `tracer` they return the default
step-by-step struct log; the named tracers are go-ethereum's native ones:
`callTracer`, `flatCallTracer`, `prestateTracer`, `4byteTracer`, `muxTracer`,
and `noopTracer`. JavaScript tracers are refused.

A traced transaction is replayed against the state it executed on: the state
after the previous block, with the block's earlier transactions applied. That
state comes from the EVM state store, so tracing a mined transaction or a block
needs a full node, and fails once the block's parent is pruned, so the oldest
retained block cannot be traced. A validator can still run `debug_traceCall`
against the latest block.

- `debug_traceTransaction` takes a mined transaction's hash; an unknown hash,
  or one its block rejected, returns error `-32602`.
- `debug_traceCall` traces a call against the state after the named block, by
  number, hash, or tag; a tag names the latest committed block, as for
  `eth_call`. `txIndex` traces it before that transaction of the block
  instead. `pending` is refused. `stateOverrides` and `blockOverrides` apply as
  they do for `eth_call`.
- `debug_traceBlockByNumber` and `debug_traceBlockByHash` return one
  `{txHash, result}` entry per transaction that executed, in execution order.
  A transaction the block rejected changed nothing, so it is skipped. Tags
  resolve to the latest block whose receipts are indexed, and a block whose
  receipts are not indexed yet returns an error.

```sh
curl -s -X POST http://127.0.0.1:8545 -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"debug_traceTransaction","params":["0xYOUR_TX_HASH",{"tracer":"callTracer"}]}'
```

### Fetch balances

`eth_getBalance` accepts `latest`, `safe`, `finalized`, and `pending`; all four
read the current committed state because Sei has instant finality. An explicit
height or block hash (`{"blockHash": ...}`, as in EIP-1898) reads
the balance after that block, and `earliest` reads block 0. Every block is
final, so `requireCanonical` changes nothing. A past block is served from the
EVM state store, so it needs a node that keeps one (a full node, not a
validator), and fails once that height is pruned. An unknown hash, or a block
above the current head, returns an error.

An address the genesis alloc does not fund starts with a zero balance:

```sh
curl -s http://127.0.0.1:8545 -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x000000000000000000000000000000000000dEaD","latest"]}'
```

At height 100:

```sh
curl -s http://127.0.0.1:8545 -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x000000000000000000000000000000000000dEaD","0x64"]}'
```

### Fetch receipts with `cast`

`cast receipt` works for a known finalized transaction hash. Contract
scenarios print their deployment hash, which can be queried directly:

```sh
cast receipt \
  --rpc-url http://127.0.0.1:8545 \
  0xYOUR_TRANSACTION_HASH
```

Without `--async`, `cast receipt` polls until the receipt exists, now also
polling `eth_blockNumber` for confirmation counting. Add `--async` for a
one-shot lookup that fails immediately when the hash is not found.

For a repeatable end-to-end check, create a new throwaway key, sign completely
offline, publish the raw transaction, and fetch its receipt:

```sh
RPC_URL=http://127.0.0.1:8545
TEST_KEY=$(cast wallet new --json | jq -r '.data[0].private_key')
RAW_TX=$(cast mktx \
  0x000000000000000000000000000000000000dEaD \
  --private-key "$TEST_KEY" \
  --legacy \
  --nonce 0 \
  --chain 713700 \
  --gas-limit 21000 \
  --gas-price 1gwei \
  --value 1)
TX_HASH=$(cast publish --async --rpc-url "$RPC_URL" "$RAW_TX")

echo "$TX_HASH"
sleep 1
cast receipt --rpc-url "$RPC_URL" "$TX_HASH"
unset TEST_KEY RAW_TX TX_HASH
```

This works because every new address receives the test-only initial balance
and has nonce zero. Use a new key each time so the explicit nonce remains
correct.

### Fetch a transaction with `cast tx`

`cast tx` works for a known finalized transaction hash, decoding it the same
way `eth_sendRawTransaction` decoded it on the way in:

```sh
cast tx \
  --rpc-url http://127.0.0.1:8545 \
  0xYOUR_TRANSACTION_HASH
```

Like `eth_getTransactionReceipt`, a lookup for a pending or unknown hash
returns `null` rather than a pending-shaped result: this RPC tracks no local
mempool to resolve a pending transaction from.

### Fetch the nonce, block height, and chain ID with `cast`

`cast nonce`, `cast block-number`, and `cast chain-id` all work against the
EVM-only RPC:

```sh
cast nonce --rpc-url http://127.0.0.1:8545 0xYOUR_ADDRESS
cast nonce --rpc-url http://127.0.0.1:8545 --block 100 0xYOUR_ADDRESS
cast block-number --rpc-url http://127.0.0.1:8545
cast chain-id --rpc-url http://127.0.0.1:8545
```

`eth_getTransactionCount` accepts the `latest`, `safe`, and `finalized` block
tags, which resolve to the current committed nonce. The `pending` tag returns
the nonce the sender's next transaction is admitted at. A node that forwards the
sender answers from the lane it forwards to, as `eth_sendRawTransaction` does;
a node with its own mempool answers from that mempool. A fullnode with no
connected lane for the sender returns an error rather than a committed nonce.
A client reads `pending` and submits that nonce. A second transaction that
reuses a nonce is rejected. Sends through a different node use that node's
mempool, so they need their own nonce tracking. An explicit height or `earliest` reads the nonce after that block,
the same way as `eth_getBalance`. `eth_blockNumber` and `eth_chainId` take no
block selector and always return the current height and
the network's configured EVM chain ID.

### Make a read-only call with `cast call`

`cast call` executes a message against current committed state without
sending a transaction, so it works for any `view`/`pure` contract function,
such as an ERC20 `balanceOf`:

```sh
cast call \
  --rpc-url http://127.0.0.1:8545 \
  0xYOUR_CONTRACT_ADDRESS \
  "balanceOf(address)(uint256)" \
  0xYOUR_ADDRESS
```

`eth_call` accepts the same block selectors as `eth_getBalance`. A block tag
runs the call against the current committed state; an explicit height
(`--block`), a block hash, or `earliest` runs it against the state after that
block, in that block's context, so it needs a full node. A caller-omitted
gas limit defaults to a fixed cap rather than the block gas limit, and an
explicit limit above that cap is silently lowered to it. A reverted call
returns a JSON-RPC error carrying the ABI-decoded revert reason, matching
go-ethereum's own `eth_call` behavior.

As in go-ethereum, `eth_call` takes a state override (each account's `balance`,
`nonce`, `code`, `state`, `stateDiff`, or `movePrecompileToAddress`) and a
block override (`number`, `time`, `gasLimit`, `feeRecipient`, `prevRandao`,
`baseFeePerGas`, `blobBaseFee`) after the block selector; `eth_estimateGas`
takes both too, but, as in go-ethereum, a precompile move it accepts does not
take effect in the estimate. `eth_estimateGasAfterCalls` takes a state override
after its block selector, as on the regular RPC, and applies it before its
calls; a precompile move takes effect in neither the calls nor the estimate. A
state override naming more accounts, or setting more slots of one account, than
`[giga.rpc]` allows is refused with an invalid-params error (`-32602`).

### Estimate gas with `cast estimate`

```sh
cast estimate \
  --rpc-url http://127.0.0.1:8545 \
  0xYOUR_CONTRACT_ADDRESS \
  "balanceOf(address)(uint256)" \
  0xYOUR_ADDRESS
```

`eth_estimateGas` accepts the same block selectors as `eth_call` and runs
against the same state; it defaults to `latest`. A caller-omitted gas limit uses the block gas
limit as the search ceiling rather than the fixed cap `eth_call` defaults to;
an explicit limit above that cap is silently lowered to it, same as `eth_call`.
A call that still fails at the highest allowed gas returns the same
ABI-decoded revert error `eth_call` would.

### Fetch contract code with `cast code`

```sh
cast code --rpc-url http://127.0.0.1:8545 0xYOUR_CONTRACT_ADDRESS
cast code --rpc-url http://127.0.0.1:8545 --block 100 0xYOUR_CONTRACT_ADDRESS
```

`eth_getCode` accepts the same block selectors as `eth_getBalance`, and an
explicit height reads the code after that block. An address with no code at
that block, including an EOA or an address that was never touched, returns
`0x`, as go-ethereum does.

### Read contract storage with `cast storage`

```sh
cast storage --rpc-url http://127.0.0.1:8545 0xYOUR_CONTRACT_ADDRESS 0
cast storage --rpc-url http://127.0.0.1:8545 --block 100 0xYOUR_CONTRACT_ADDRESS 0
```

`eth_getStorageAt` accepts the same block selectors as `eth_getBalance`, and an
explicit height reads the slot after that block. The slot is a hex number of at
most 32 bytes, as in go-ethereum. An unset slot, including any slot of an
address with no contract, returns 32 zero bytes.

Block context for a call is a mix of real and best-effort values. At a block
tag, `Number` and `GasLimit` are the actual current committed values, and
`blockhash(current-1)` and further back are unavailable (only the current
block's own hash is tracked outside of block execution). At a past block,
`Number` and `Time` are that block's, `GasLimit` is the current limit, and
`blockhash` answers only for its parent. `Coinbase` is always the fee
collector, `0x27F7B8B8B5A4e71E8E9aA671f4e4031E3773303F`, the account every block
pays its fees to. A view function
that depends on an unavailable value reads a placeholder rather than a real
value.

### Fetch a block with `cast block`

`cast block` works by height or by hash. Unlike `eth_getBalance` at a past
height, it does not need the EVM state store: any past height still within the node's block retention window works the
same as `latest`, on validators too:

```sh
cast block --rpc-url http://127.0.0.1:8545 latest
cast block --rpc-url http://127.0.0.1:8545 1
cast block --rpc-url http://127.0.0.1:8545 0xYOUR_BLOCK_HASH
```

A height above the current chain head or `earliest` (this executor's first
committed height is 1, not 0) returns `null`, matching
`eth_getTransactionByHash`'s treatment of an unknown hash. A height the node
has since pruned returns an error. `mixHash` is the PREVRANDAO the block's
transactions read, as after the Merge. `nonce`, `sha3Uncles`, `difficulty`,
`extraData`, `uncles`, and `totalDifficulty` are always their
Ethereum-inapplicable zero value, matching `eth_getBlockByNumber` on the
regular (non-EVM-only) RPC. `logsBloom` is always empty, unlike the regular
RPC, which aggregates it from a receipt per transaction. `gasUsed` and the
transaction list are real, decoded the same way `eth_getTransactionByHash`
decodes a transaction, but `gasUsed` is scoped to the one Autobahn lane this
block belongs to: four lanes execute concurrently, each advancing its own
block sequence, so this total does not cover every lane's activity at this
point in the chain. Revisit once superblocks merge lanes into a single
block; punted for now since a block today is exactly one lane's
transactions.

A block lists every transaction consensus finalized, including ones the
executor rejected without running them, because Autobahn orders transactions
before executing them. Block-based methods (`eth_getBlockBy*`, the block
transaction counts, and the by-block-and-index lookups) all report that full
list. Two kinds of rejected transaction have no receipt at the block that lists
them:

- A transaction rejected for any reason other than an already-used nonce (for
  example nonce too high, insufficient funds, or the block's gas limit
  reached) has no receipt; `eth_getTransactionReceipt` returns `null` unless
  it later executes in another block, and then reports that block.
- A transaction repeated after it already executed keeps its original receipt,
  so `eth_getTransactionReceipt` and `eth_getTransactionByHash` report the
  earlier block and index where it ran.

Indexers that pair each listed transaction with a receipt at the same block
and index should expect these two cases.

`sei-load` does not currently print every submitted hash. `cast` commands
that depend on a method listed above as not supported cannot operate normally.

## Run a software upgrade

`evmonly_upgrade.sh` drives a software upgrade through EVM-only gov on the
local Docker cluster, with each node's own `seid` and its `--evm-rpc` flag. It
needs only `docker` and `jq`. Start the cluster with EVM governance, then run
the script from the repository root:

```sh
AUTOBAHN=true EVM_GOVERNANCE_VOTING_PERIOD=30s DOCKER_DETACH=true make docker-cluster-start
integration_test/autobahn/evmonly_upgrade.sh
```

The script prints `PASS` or `FAIL` for each check, ends with a count of each,
and exits non-zero when any check fails. It builds the test binary inside
`sei-node-0` as `build/seid-test-upgrade` and leaves the cluster running on it.

It checks that:

1. An expedited proposal schedules `vX.Y-test`, a name no release uses.
2. A validator started on the `giga_test_upgrade` build before the plan's
   height halts with `BINARY UPDATED BEFORE TRIGGER`, and rejoins on the old
   binary.
3. Every validator halts at the plan's height, logs
   `UPGRADE "vX.Y-test" NEEDED` and writes `~/.sei/data/upgrade-info.json`
   inside its container.
4. Every validator restarted on the `giga_test_upgrade` build, whose
   `vX.Y-test` handler sets gov's max deposit period to 72h, applies the plan
   at the block it halted at, serves the new period and agrees on that block's
   hash.
5. A validator restarted on the old binary halts with `wrong binary`.
6. A cancel naming another plan fails, a second plan is cancelled by name
   before its height, and the chain runs past it.

Plan heights are EVM block numbers. Like the upgrade module integration tests,
the script samples block production for three seconds and schedules each plan
approximately 60 seconds ahead, leaving time for voting and pre-upgrade checks
while empty blocks continue to advance the chain.

## Run the gov module tests

`TestAutobahnGovModule` runs the gov module's yaml cases on the local Docker
cluster, with each node's own `seid` over its EVM JSON-RPC. The staking case
changes staking's params, so start the cluster with EVM governance and EVM
staking, then run the suite from the repository root:

```sh
AUTOBAHN=true EVM_GOVERNANCE_VOTING_PERIOD=30s EVM_STAKING_SELF_DELEGATION_SEI=100 DOCKER_DETACH=true make docker-cluster-start
go test -tags yaml_integration -v ./integration_test/runner/... -run TestAutobahnGovModule
```

The cases are in `integration_test/gov_module/*_autobahn_test.yaml`, next to
the V2 cases they mirror.

