package pebbledb

import (
	"bytes"
	"log"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
)

func TestLoggerWritesInfoAtDebugLevel(t *testing.T) {
	var buf bytes.Buffer
	l := NewLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	l.Infof("Found %d WALs", 2)

	require.Contains(t, buf.String(), "level=DEBUG")
	require.Contains(t, buf.String(), `msg="Found 2 WALs"`)
}

func TestLoggerDropsInfoAtInfoLevel(t *testing.T) {
	var buf bytes.Buffer
	l := NewLogger(slog.New(slog.NewTextHandler(&buf, nil)))

	l.Infof("Found %d WALs", 2)

	require.Empty(t, buf.String())
}

func TestLoggerWritesErrorsAtErrorLevel(t *testing.T) {
	var buf bytes.Buffer
	l := NewLogger(slog.New(slog.NewTextHandler(&buf, nil)))

	l.Errorf("background error: %s", "disk on fire")

	require.Contains(t, buf.String(), "level=ERROR")
	require.Contains(t, buf.String(), `msg="background error: disk on fire"`)
}

func TestOpenWritesNothingToTheStdlibLog(t *testing.T) {
	var stdlib bytes.Buffer
	prevOutput := log.Writer()
	log.SetOutput(&stdlib)
	t.Cleanup(func() { log.SetOutput(prevOutput) })

	cfg := DefaultTestConfig(t)
	db, err := Open(t.Context(), &cfg)
	require.NoError(t, err)
	require.NoError(t, db.Set([]byte("k"), []byte("v"), types.WriteOptions{Sync: true}))
	require.NoError(t, db.Close())

	// The second open replays the WAL that the first one wrote.
	db, err = Open(t.Context(), &cfg)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	require.Empty(t, stdlib.String())
}
