// Package logfilter matches, converts and budgets the logs an eth_getLogs query returns.
package logfilter

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
)

const (
	// DefaultMaxLogBytes is the default total estimated heap bytes a single
	// eth_getLogs query may materialize in its final result before it errors.
	DefaultMaxLogBytes = 64 << 20 // 64 MiB

	// DefaultMaxScannedBytes is the default stored receipt bytes a single eth_getLogs query may
	// decode before it errors. A wide query over ordinary receipts reads tens of megabytes, so it
	// binds only on a range of unusually large receipts.
	DefaultMaxScannedBytes = 256 << 20 // 256 MiB

	// Per-log heap overhead beyond Address/Data/Topics payload bytes: the slice
	// slot pointer, struct fields, and topics slice header. This bounds peak
	// heap for OOM prevention, not JSON-RPC wire size.
	//
	// logHeapStructOverhead covers everything in ethtypes.Log besides Address
	// and the Topics slice header (both counted separately below): Data's own
	// slice header (24) plus BlockNumber/TxHash/TxIndex/BlockHash/BlockTimestamp/
	// Index/Removed and struct padding (108) = 132 on amd64/arm64, where
	// unsafe.Sizeof(Log{}) is 176.
	logHeapPointerOverhead = int64(8)
	logHeapStructOverhead  = int64(132)
	logTopicsSliceHeader   = int64(24)
)

var (
	// ErrTooManyLogs is returned by FilterLogs when a query matches more logs
	// than the caller-supplied limit. It lets callers cap peak memory by
	// aborting a query instead of materializing an unbounded result set.
	ErrTooManyLogs = errors.New("query matches too many logs")
	// ErrTooManyLogBytes is returned when matched logs exceed the byte budget.
	ErrTooManyLogBytes = errors.New("query matches too many log bytes")
	// ErrTooManyScannedBytes is returned when the receipts a query decodes exceed the scan budget.
	ErrTooManyScannedBytes = errors.New("query scans too many receipt bytes")
)

func NewTooManyLogsError(limit int64) error {
	return fmt.Errorf("%w: result exceeds the maximum of %d logs; narrow the block range or filter criteria", ErrTooManyLogs, limit)
}

func NewTooManyLogBytesError(maxBytes int64) error {
	return fmt.Errorf("%w: result exceeds the maximum of %d bytes; narrow the block range or filter criteria", ErrTooManyLogBytes, maxBytes)
}

func NewTooManyScannedBytesError(maxScanBytes int64) error {
	return fmt.Errorf("%w: query reads more than the maximum of %d receipt bytes; narrow the block range or filter criteria", ErrTooManyScannedBytes, maxScanBytes)
}

// LogBudget tracks what one eth_getLogs query may spend: the count and estimated heap bytes of
// the logs it returns, and the stored receipt bytes it decodes to find them. Call Reserve before
// appending each log and ReserveScan before decoding each receipt; both return an error without
// charging the budget when a ceiling would be exceeded (> limit, not >=). A non-positive limit
// disables that dimension. Concurrent calls may overshoot by ~O(workers) before Tripped is
// observed.
type LogBudget struct {
	mu           sync.Mutex
	usedBytes    int64
	usedCount    int64
	scannedBytes int64
	maxBytes     int64
	maxLog       int64
	maxScanBytes int64
	tripped      atomic.Bool
	tripErr      error
}

func NewLogBudget(maxLog, maxBytes, maxScanBytes int64) *LogBudget {
	return &LogBudget{maxLog: maxLog, maxBytes: maxBytes, maxScanBytes: maxScanBytes}
}

// NewLogBudgetBytesOnly caps estimated heap bytes without a matched-log count
// ceiling. Used by the litt store on the range-query path for early OOM abort
// before eth normalization rebuilds canonical logs.
func NewLogBudgetBytesOnly(maxBytes int64) *LogBudget {
	return NewLogBudget(0, maxBytes, 0)
}

// EstimateLogHeapBytes approximates the heap footprint of retaining one log in
// a result slice.
func EstimateLogHeapBytes(log *ethtypes.Log) int64 {
	if log == nil {
		return 0
	}
	return int64(common.AddressLength) +
		int64(len(log.Data)) +
		logTopicsSliceHeader +
		int64(common.HashLength*len(log.Topics)) +
		logHeapPointerOverhead +
		logHeapStructOverhead
}

// Reserve charges the budget for log without mutating caller state. Returns an
// error when maxLog or maxBytes would be exceeded; a non-positive limit disables
// that dimension.
func (b *LogBudget) Reserve(log *ethtypes.Log) error {
	if b == nil {
		return nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.tripErr != nil {
		return b.tripErr
	}

	logBytes := EstimateLogHeapBytes(log)
	newCount := b.usedCount + 1
	newBytes := b.usedBytes + logBytes

	if b.maxLog > 0 && newCount > b.maxLog {
		b.tripErr = NewTooManyLogsError(b.maxLog)
		b.tripped.Store(true)
		return b.tripErr
	}
	if b.maxBytes > 0 && newBytes > b.maxBytes {
		b.tripErr = NewTooManyLogBytesError(b.maxBytes)
		b.tripped.Store(true)
		return b.tripErr
	}

	b.usedCount = newCount
	b.usedBytes = newBytes
	return nil
}

// ReserveScan charges the budget for the n stored receipt bytes a query is about to decode. The
// other dimensions count only the logs a query returns, so a query matching few logs across many
// large receipts never trips them; this is what bounds the work it does to find them.
func (b *LogBudget) ReserveScan(n int64) error {
	if b == nil {
		return nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.tripErr != nil {
		return b.tripErr
	}

	scanned := b.scannedBytes + n
	if b.maxScanBytes > 0 && scanned > b.maxScanBytes {
		b.tripErr = NewTooManyScannedBytesError(b.maxScanBytes)
		b.tripped.Store(true)
		return b.tripErr
	}

	b.scannedBytes = scanned
	return nil
}

func (b *LogBudget) Tripped() bool {
	if b == nil {
		return false
	}
	return b.tripped.Load()
}

func (b *LogBudget) Err() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tripErr
}

func (b *LogBudget) UsedCount() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usedCount
}
