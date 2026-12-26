-- The archive's tables.
--
-- Block-ordered tables use ranges of 10M blocks. Transaction, account and storage
-- locators use 32 hash buckets. Only the history tables collect block statistics.
--
-- A write that fails is retried with the same inserts: the same rows in the same order. Every table
-- the writer retries into remembers its last 1000 inserted parts (non_replicated_deduplication_window),
-- so ClickHouse drops each part of a retried insert that it already stored and stores the others. An
-- insert stores one part per partition, at most 32, and the writer inserts nothing else into a table
-- until its batch is written, so the window covers every part of a retried batch. Two batches never
-- send the same insert: every row but contract_code's holds its block's number, and a repeated
-- contract_code insert holds bytecode already stored.
--
-- The transaction hash locator reads one granule from every part in its bucket. Background
-- merges stop at 150 GB per part, so a bucket gains about one part per 150 GB it grows.
-- If those lookups get slow, raising the cap for that
-- table cuts its part count, at the cost of longer merges and free disk for the largest one.
-- Untested at production size:
--   ALTER TABLE transaction_hash_locator MODIFY SETTING max_bytes_to_merge_at_max_space_in_pool = 1099511627776;

-- Two rows per batch: a pending row written before the batch's rows, and a committed row written
-- after them. Every block from start_block to end_block of a committed row is in every table. A
-- pending row with no committed row is a batch that was interrupted part way, which the writer writes
-- again with the same blocks when it next starts.
CREATE TABLE IF NOT EXISTS archive_commits
(
    start_block             UInt64,
    end_block               UInt64,
    committed               Bool,
    written_at              DateTime64(3, 'UTC')
)
ENGINE = MergeTree
ORDER BY (end_block, committed)
SETTINGS auto_statistics_types = '', non_replicated_deduplication_window = 1000;

-- The archive's metadata: one row, recorded by the first node that opens the empty archive. chain_id
-- is the EVM chain whose blocks the archive holds. A node of another chain refuses the archive.
CREATE TABLE IF NOT EXISTS archive_meta
(
    chain_id                UInt64
)
ENGINE = MergeTree
ORDER BY tuple()
SETTINGS auto_statistics_types = '';

CREATE TABLE IF NOT EXISTS blocks
(
    block_number            UInt64 CODEC(Delta, ZSTD(1)),
    block_hash              FixedString(32) CODEC(NONE),
    parent_hash             FixedString(32) CODEC(NONE),
    block_time              DateTime64(9, 'UTC') CODEC(Delta, ZSTD(1)),
    transaction_count       UInt32 CODEC(ZSTD(1)),
    gas_used                UInt64 CODEC(ZSTD(1)),
    gas_limit               UInt64 CODEC(ZSTD(1)),
    base_fee_per_gas        UInt256 CODEC(ZSTD(1))
)
ENGINE = MergeTree
PARTITION BY intDiv(block_number, 10000000)
ORDER BY block_number
SETTINGS index_granularity = 1024, auto_statistics_types = '', non_replicated_deduplication_window = 1000;

CREATE TABLE IF NOT EXISTS transactions_receipts
(
    block_number            UInt64 CODEC(Delta, ZSTD(1)),
    transaction_index       UInt32 CODEC(Delta, ZSTD(1)),
    transaction_hash        FixedString(32) CODEC(NONE),
    sender                  FixedString(20) CODEC(ZSTD(1)),
    transaction_type        UInt8,
    transaction_payload     String CODEC(ZSTD(1)),
    receipt_status          UInt8,
    cumulative_gas_used     UInt64 CODEC(Delta, ZSTD(1)),
    gas_used                UInt64 CODEC(ZSTD(1)),
    effective_gas_price     UInt256 CODEC(ZSTD(1)),
    has_contract_address    UInt8,
    contract_address        FixedString(20) CODEC(ZSTD(1))
)
ENGINE = MergeTree
PARTITION BY intDiv(block_number, 10000000)
ORDER BY (block_number, transaction_index)
SETTINGS auto_statistics_types = '', non_replicated_deduplication_window = 1000;

-- Finds a block by hash: hash_prefix is the hash's big-endian first eight bytes. A prefix can
-- match more than one block, so a reader checks the full hash in blocks. The prefixes are random
-- but sorted, so their deltas are small.
CREATE TABLE IF NOT EXISTS block_hash_locator
(
    hash_prefix             UInt64 CODEC(Delta, ZSTD(1)),
    block_number            UInt64 CODEC(ZSTD(1))
)
ENGINE = MergeTree
ORDER BY (hash_prefix, block_number)
SETTINGS index_granularity = 4096, auto_statistics_types = '', non_replicated_deduplication_window = 1000;

-- Finds a transaction by hash: hash_prefix is the hash's big-endian first eight bytes, and
-- location the block number << 24 | transaction index, read back through the block_number and
-- transaction_index alias columns. A hash with several locations resolves to the earliest. A
-- prefix can match more than one transaction, so a reader checks the full hash in
-- transactions_receipts.
CREATE TABLE IF NOT EXISTS transaction_hash_locator
(
    hash_prefix             UInt64 CODEC(Delta, ZSTD(1)),
    location                UInt64 CODEC(ZSTD(1)),
    block_number            UInt64 ALIAS bitShiftRight(location, 24),
    transaction_index       UInt32 ALIAS toUInt32(bitAnd(location, 16777215))
)
ENGINE = MergeTree
PARTITION BY modulo(hash_prefix, 32)
ORDER BY (hash_prefix, location)
SETTINGS index_granularity = 4096, auto_statistics_types = '', non_replicated_deduplication_window = 1000;

-- The text index holds, per log, 'a' plus the raw address and the topic position digit
-- ('0'..'3') plus each raw topic.
CREATE TABLE IF NOT EXISTS logs
(
    block_number            UInt64 CODEC(Delta, ZSTD(1)),
    transaction_index       UInt32 CODEC(Delta, ZSTD(1)),
    log_index               UInt32 CODEC(Delta, ZSTD(1)),
    block_hash              FixedString(32) CODEC(ZSTD(1)),
    transaction_hash        FixedString(32) CODEC(ZSTD(1)),
    address                 FixedString(20) CODEC(ZSTD(1)),
    topics                  Array(FixedString(32)) CODEC(ZSTD(1)),
    data                    String CODEC(ZSTD(1)),
    INDEX getlogs_idx arrayConcat([concat('a', toString(address))],
        arrayMap((t, i) -> concat(char(47 + i), toString(t)), topics, arrayEnumerate(topics)))
        TYPE text(tokenizer = array)
)
ENGINE = MergeTree
PARTITION BY intDiv(block_number, 10000000)
ORDER BY (block_number, transaction_index, log_index)
SETTINGS index_granularity = 2048, auto_statistics_types = '', non_replicated_deduplication_window = 1000;

-- Undo rows contain the state before each block. The first change in (H, committed
-- head] identifies the row holding the value after H. Without a change the reader
-- uses a local snapshot covered by the search.
CREATE TABLE IF NOT EXISTS account_undo
(
    block_number            UInt64 CODEC(Delta, ZSTD(1)),
    address                 FixedString(20) CODEC(ZSTD(3)),
    nonce                   UInt64 CODEC(ZSTD(1)),
    balance                 UInt256 CODEC(ZSTD(3)),
    code_hash               FixedString(32) CODEC(ZSTD(3))
)
ENGINE = MergeTree
PARTITION BY intDiv(block_number, 10000000)
ORDER BY (block_number, address)
SETTINGS auto_statistics_types = '', non_replicated_deduplication_window = 1000;

-- The key is the first 128 bits of BLAKE3(address), split into big-endian halves.
-- Keep both halves and height in the sparse index for long runs of a single key.
-- Height statistics let bounded reads skip parts outside the requested range.
CREATE TABLE IF NOT EXISTS account_history
(
    address                 FixedString(20) EPHEMERAL,
    k_hi                    UInt64 MATERIALIZED reinterpretAsUInt64(reverse(substring(BLAKE3(address), 1, 8))) CODEC(Delta, ZSTD(1)),
    k_lo                    UInt64 MATERIALIZED reinterpretAsUInt64(reverse(substring(BLAKE3(address), 9, 8))) CODEC(ZSTD(1)),
    block_number            UInt64 CODEC(Delta, ZSTD(1)) STATISTICS(basic)
)
ENGINE = MergeTree
PARTITION BY modulo(k_hi, 32)
ORDER BY (k_hi, k_lo, block_number)
SETTINGS primary_key_ratio_of_unique_prefix_values_to_skip_suffix_columns = 1, auto_statistics_types = '', non_replicated_deduplication_window = 1000;

-- The value each slot held before each block that wrote it; a slot that was never set held zero.
CREATE TABLE IF NOT EXISTS storage_undo
(
    block_number            UInt64 CODEC(Delta, ZSTD(1)),
    address                 FixedString(20) CODEC(ZSTD(3)),
    slot                    FixedString(32) CODEC(ZSTD(3)),
    value                   FixedString(32) CODEC(ZSTD(3))
)
ENGINE = MergeTree
PARTITION BY intDiv(block_number, 10000000)
ORDER BY (block_number, address, slot)
SETTINGS auto_statistics_types = '', non_replicated_deduplication_window = 1000;

-- The blocks in which each slot changed, laid out and read as account_history is, keyed by the
-- first 16 bytes of BLAKE3(address || slot) and read back through storage_undo.
CREATE TABLE IF NOT EXISTS storage_history
(
    address                 FixedString(20) EPHEMERAL,
    slot                    FixedString(32) EPHEMERAL,
    k_hi                    UInt64 MATERIALIZED reinterpretAsUInt64(reverse(substring(BLAKE3(concat(address, slot)), 1, 8))) CODEC(Delta, ZSTD(1)),
    k_lo                    UInt64 MATERIALIZED reinterpretAsUInt64(reverse(substring(BLAKE3(concat(address, slot)), 9, 8))) CODEC(ZSTD(1)),
    block_number            UInt64 CODEC(Delta, ZSTD(1)) STATISTICS(basic),
    INDEX has_key k_hi TYPE bloom_filter(0.01) GRANULARITY 1
)
ENGINE = MergeTree
PARTITION BY modulo(k_hi, 32)
ORDER BY (k_hi, k_lo, block_number)
SETTINGS primary_key_ratio_of_unique_prefix_values_to_skip_suffix_columns = 1, auto_statistics_types = '', non_replicated_deduplication_window = 1000;

-- Deployments and removals preserve bytecode by hash. Merges keep one copy.
CREATE TABLE IF NOT EXISTS contract_code
(
    code_hash               FixedString(32) CODEC(NONE),
    code                    String CODEC(ZSTD(3))
)
ENGINE = ReplacingMergeTree
ORDER BY code_hash
SETTINGS index_granularity = 2048, auto_statistics_types = '', non_replicated_deduplication_window = 1000;
