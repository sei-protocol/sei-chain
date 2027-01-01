-- The base fees set for the blocks after each block, in height order, starting with the next block.
ALTER TABLE blocks ADD COLUMN IF NOT EXISTS scheduled_base_fees Array(UInt256) CODEC(ZSTD(1));
