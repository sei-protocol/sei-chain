package pebbledb

import (
	"bytes"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"strings"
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

// fatalfChildEnv makes the test binary call Fatalf on a Logger that writes to stderr, in place of
// running TestLoggerFatalfExits.
const fatalfChildEnv = "PEBBLEDB_LOGGER_FATALF_CHILD"

func TestLoggerFatalfExits(t *testing.T) {
	if os.Getenv(fatalfChildEnv) == "1" {
		NewLogger(slog.New(slog.NewTextHandler(os.Stderr, nil))).Fatalf("corrupt %s", "manifest")
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestLoggerFatalfExits$")
	cmd.Env = append(os.Environ(), fatalfChildEnv+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, 1, exitErr.ExitCode())
	require.Equal(t, 1, strings.Count(stderr.String(), "corrupt manifest"), stderr.String())
	require.Contains(t, stderr.String(), "level=ERROR")
}

// Not parallel: it replaces the output of the process-wide log.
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
