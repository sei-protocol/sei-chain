package pebbledb

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/cockroachdb/pebble/v2"
)

// Logger is a pebble.Logger that writes to an slog.Logger.
type Logger struct {
	logger *slog.Logger
}

var _ pebble.Logger = Logger{}

// NewLogger returns a Logger that writes the informational messages of Pebble to logger at debug
// level and its errors at error level. A fatal message is written to logger at error level and then
// handled by pebble.DefaultLogger, which exits the process.
func NewLogger(logger *slog.Logger) Logger {
	return Logger{logger: logger}
}

// Infof writes a message at debug level.
func (l Logger) Infof(format string, args ...any) {
	// Pebble reports routine work through Infof, such as each WAL that an open replays.
	if l.logger.Enabled(context.Background(), slog.LevelDebug) {
		l.logger.Debug(fmt.Sprintf(format, args...))
	}
}

// Errorf writes a message at error level.
func (l Logger) Errorf(format string, args ...any) {
	l.logger.Error(fmt.Sprintf(format, args...))
}

// Fatalf writes a message at error level and then passes it to pebble.DefaultLogger.
func (l Logger) Fatalf(format string, args ...any) {
	l.logger.Error(fmt.Sprintf(format, args...))
	// Pebble requires that Fatalf does not return.
	pebble.DefaultLogger.Fatalf(format, args...)
}
