package node

import (
	"fmt"
	"os"
	"strconv"

	"github.com/shirou/gopsutil/v3/mem"

	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
)

// SHORT-TERM HACK: delete this file when the config framework is overhauled.
//
// The receipt DB and block DB write caches belong in per-node config, but today's config can't give validators
// and RPC nodes different values. Until it can, the sizes are picked here from the node's mode, overridable by
// environment variable, and neither app.toml nor autobahn.json can set them.

const (
	// Overrides the receipt DB's write cache size, in bytes, in every node mode. Part of the short-term hack.
	receiptDBWriteCacheEnv = "SEI_RECEIPT_DB_WRITE_CACHE_BYTES"
	// Overrides the block DB's write cache size, in bytes, in every node mode. Part of the short-term hack.
	blockDBWriteCacheEnv = "SEI_BLOCK_DB_WRITE_CACHE_BYTES"
	// The percentage of total memory each write cache gets on a non-validator node, before clamping.
	writeCacheMemoryPercent = 5
	// The smallest write cache, in bytes, a non-validator node gets.
	minWriteCacheBytes = 64 << 20 // 64 MiB
	// The largest write cache, in bytes, a non-validator node gets.
	maxWriteCacheBytes = 2 << 30 // 2 GiB
)

// applyWriteCacheSizeHack sets the receipt DB and block DB write cache sizes in storageConfig for a node in nodeMode,
// and logs the sizes chosen. storageConfig.BlockDBConfig must be set.
//
// SHORT-TERM HACK until the config framework is overhauled; see the top of this file.
func applyWriteCacheSizeHack(nodeMode string, storageConfig *seidbconfig.GigaStorageConfig) error {
	receiptSize, receiptSource, err := hackWriteCacheSize(receiptDBWriteCacheEnv, nodeMode)
	if err != nil {
		return fmt.Errorf("receipt DB write cache size: %w", err)
	}
	blockSize, blockSource, err := hackWriteCacheSize(blockDBWriteCacheEnv, nodeMode)
	if err != nil {
		return fmt.Errorf("block DB write cache size: %w", err)
	}
	storageConfig.ReceiptDBConfig.LittWriteCacheSize = receiptSize
	storageConfig.BlockDBConfig.WriteCacheSize = blockSize
	logger.Info("set the store write cache sizes (short-term hack until the config overhaul)",
		"receipt_db_write_cache_bytes", receiptSize,
		"receipt_db_write_cache_source", receiptSource,
		"block_db_write_cache_bytes", blockSize,
		"block_db_write_cache_source", blockSource)
	return nil
}

// hackWriteCacheSize returns the write cache size, in bytes, of the store that envVar overrides on a node in
// nodeMode, and a description of where the size came from. In order: envVar when set, 0 on a validator, otherwise
// writeCacheMemoryPercent of total memory clamped to [minWriteCacheBytes, maxWriteCacheBytes].
//
// SHORT-TERM HACK until the config framework is overhauled; see the top of this file.
func hackWriteCacheSize(envVar string, nodeMode string) (uint64, string, error) {
	if raw := os.Getenv(envVar); raw != "" {
		size, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return 0, "", fmt.Errorf("parse %s=%q: %w", envVar, raw, err)
		}
		return size, "environment variable " + envVar, nil
	}
	if nodeMode == config.ModeValidator {
		return 0, "validator mode", nil
	}

	// Total memory is the container's limit when it has one, since the machine's RAM overstates what this
	// process may use.
	totalMemory := uint64(containerMemoryLimit()) //nolint:gosec // never negative
	if totalMemory == 0 {
		virtualMemory, err := mem.VirtualMemory()
		if err != nil {
			return 0, "", fmt.Errorf("read physical memory: %w", err)
		}
		totalMemory = virtualMemory.Total
	}
	size := min(max(totalMemory/100*writeCacheMemoryPercent, minWriteCacheBytes), maxWriteCacheBytes)
	source := fmt.Sprintf("%d%% of %d bytes of memory, clamped to [%d, %d]",
		writeCacheMemoryPercent, totalMemory, minWriteCacheBytes, maxWriteCacheBytes)
	return size, source, nil
}
