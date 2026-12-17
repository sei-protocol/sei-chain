# receiptsim

A benchmark of giga's receipt store (`littidx`) and nothing else. One writer appends blocks of synthetic ERC20
receipts at a set rate while clients read them back. Each kind of client calls exactly one receipt store method, so
a run can measure one read in isolation, or several at once.

## Running

```bash
./run.sh config/eth_getLogs.json
```

`run.sh` builds the binary into `bin/` and runs it with the config file. Fields the file leaves out keep the
defaults in `DefaultReceiptsimConfig()`, and `ReceiptsimConfig` documents every field. Ctrl-C stops the run and
prints the summary; a second Ctrl-C exits without closing the store.

Every config sets `CleanDataOnStart` and `CleanDataOnExit`: a run starts from an empty store and deletes it once
Ctrl-C has stopped the run. A second Ctrl-C skips the delete, and the next run's start does it instead. The
benchmark only empties a directory it created, which a `.receiptsim` file marks, and refuses one that held other
files first. With both off, a run over a data directory that already holds a store resumes after its newest block.

## Experiments

Each config gives one kind of client a count and leaves the others at 0, and has a `-write-cache` twin that gives
LittDB an 8 GiB write cache (`LittWriteCacheSize`). `debug.json` is a short local smoke run with two clients of
every kind, to edit as needed.

| Config                           | Store method         | Each read                                                                  |
|----------------------------------|----------------------|----------------------------------------------------------------------------|
| `eth_getBlockReceipts.json`      | `GetBlockReceipts()` | the next block, from the head the client started at                        |
| `eth_getLogs.json`               | `FilterLogs()`       | every log of the next block, with empty criteria                           |
| `eth_getTransactionReceipt.json` | `GetReceipt()`       | a random transaction in the last `TransactionReceiptLookbackBlocks` blocks |

- **Block clients** start at the head. A client that has caught up waits for the next block, so every client
  wakes together when one lands, as clients chasing the tip of a chain do. `SkipToHead` picks what one slower than
  the chain does:
  - **true, tip following:** after each read it reads the newest block, skipping those written in the meantime.
  - **false, catch-up:** it reads every block in order, falling further behind.
- **`GetReceipt()` clients** issue reads back to back, with no wait between them.
- **`FilterLogs()`** is called as giga's `eth_getLogs` handler calls it, with a single-block range, a 64 MiB budget
  and strict topic counting, but without the handler's cap of 10,000 logs, which a larger block exceeds. The 64 MiB
  budget fits blocks of up to about 215,000 transactions.
- **`GetBlockHeaderWithTxHashes()`** has a client kind, `BlockTxHashesClients`, but no config of its own.

A run with every client count at 0 measures the writer alone.

## Console

Every `ConsoleUpdateIntervalSeconds` the benchmark prints the figures for that interval, and at exit a summary of
the whole run after setup:

```
[    10s] head 1,523 | 10.0 blocks/s | 20,000.0 receipts/s | SetReceipts() p50 2.1µs ... max 33.5µs
  FilterLogs       x10 | 100.0 queries/s | p50 125.2µs p90 287.1µs p99 467.6µs p99.9 596.8µs max 690.8µs | lag max 0 | skipped 0.0% | errors 0
```

- **Percentiles** come from log-scaled buckets about 5% wide, so each overstates the true value by at most that.
- **lag max** is the furthest any client of the kind trailed the head when it issued a read. With `SkipToHead` on,
  that is the most blocks a client skipped at once.
- **skipped** is the share of blocks the kind's clients skipped rather than read: 80% means each read every 5th
  block. It is always 0% with `SkipToHead` off.
- **errors** counts reads whose result did not match what was written: a missing block or receipt, or the wrong
  number of receipts, logs or hashes. The summary prints the first of each kind. Any error means the figures do
  not measure the reads they claim to. A store failure stops the run instead.

## Prometheus and Grafana

Served on `MetricsAddr` (`:9699` by default) once setup is done. `docker/monitornode` scrapes it as the
`receiptsim` job, and its Receiptsim dashboard (`dashboards/receiptsim-dashboard.json`) graphs every query kind,
the writer, and the store's LittDB and log index internals. Its percentiles come from coarser buckets than the
console's, whose lowest is 10µs.

- `receiptsim_query_seconds{query}`
- `receiptsim_query_errors_total{query}`
- `receiptsim_client_lag_blocks{query}`
- `receiptsim_blocks_skipped_total{query}`
- `receiptsim_blocks_written_total`
- `receiptsim_receipts_written_total`
- `receiptsim_write_call_seconds`
- `receiptsim_head`
- the store's own `litt_*` instruments (`table="receipts"`), when `LittMetricsEnabled` is set
- the log index pebble's `pebble_*` instruments (`db="log-index"`)
- the data directory's size and free space, every `BackgroundMetricsScrapeInterval` seconds

## Things to know

- **Changing `TransactionsPerBlock` or `Seed`** over an existing data directory makes reads of the older blocks
  count as errors. Start from an empty directory instead.
- **Disk use is not bounded by `RetentionBlocks` alone.** LittDB keeps a receipt body for at least an hour after
  it is written, so the store holds the larger of `RetentionBlocks` and an hour of blocks.
- **Retention** is driven by the store's own pruner, every `PruneIntervalSeconds`. It runs the same prune that
  giga's storage garbage collector calls.
