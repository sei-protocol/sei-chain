package clickhouse

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
)

const (
	// testServerEnvAddr names a running server for tests to use instead of starting one: its native-protocol
	// address, host:port.
	testServerEnvAddr = "SEI_ARCHIVE_TEST_CLICKHOUSE"
	// testServerEnvPassword holds the password of that server's default user.
	testServerEnvPassword = "SEI_ARCHIVE_TEST_PASSWORD"
)

// testServerVersion is the ClickHouse version the tests run against, the one production runs.
const testServerVersion = "26.8.44.3"

// testServerConfig is a test server's configuration: its data in a directory, its native protocol alone on a
// port of the loopback interface, and the default profile and user, without a password.
const testServerConfig = `<clickhouse>
    <logger><level>information</level><console>true</console></logger>
    <listen_host>127.0.0.1</listen_host>
    <tcp_port>%d</tcp_port>
    <path>%s/</path>
    <profiles><default/></profiles>
    <users><default><password/></default></users>
</clickhouse>
`

// testServerTimeout bounds how long a test server takes to answer once started, and to exit once stopped.
const testServerTimeout = time.Minute

// A failure prints at most testServerLogHead bytes from the start of a test server's log, which tell how its
// startup went, and testServerLogTail from the end.
const (
	testServerLogHead = 16 << 10
	testServerLogTail = 48 << 10
)

// testServer is the server of the package under test, set by RunTests.
var testServer struct {
	addr, password string
	// err is why there is no server.
	err error
}

// RunTests runs a package's tests against a ClickHouse server of testServerVersion and returns their exit code:
// the server SEI_ARCHIVE_TEST_CLICKHOUSE names or, when it is unset, one started from the clickhouse binary and
// stopped after the tests. A package calls it from its TestMain, as os.Exit(clickhouse.RunTests(m)).
func RunTests(m *testing.M) int {
	addr, password := os.Getenv(testServerEnvAddr), os.Getenv(testServerEnvPassword)
	var logPath string
	if addr == "" {
		var stop func()
		var err error
		if addr, logPath, stop, err = startTestServer(); err != nil {
			testServer.err = err
			return m.Run()
		}
		defer stop()
	}
	if err := checkTestServerVersion(addr, password); err != nil {
		testServer.err = err
		return m.Run()
	}
	testServer.addr, testServer.password = addr, password
	code := m.Run()
	if code != 0 && logPath != "" {
		// Printed with the failed package's output: the server's side of the failure.
		fmt.Fprintf(os.Stderr, "clickhouse server log:\n%s\n", logExcerpt(logPath))
	}
	return code
}

// TestServer returns the address and password of the ClickHouse server RunTests provides. Without one it skips
// the test, or fails it on CI.
func TestServer(t testing.TB) (addr, password string) {
	t.Helper()
	switch {
	case testServer.err != nil && os.Getenv("CI") != "":
		t.Fatalf("no usable ClickHouse server: %v", testServer.err)
	case testServer.err != nil:
		t.Skipf("no usable ClickHouse server: %v", testServer.err)
	case testServer.addr == "":
		t.Fatal("no ClickHouse server: the package's TestMain must call clickhouse.RunTests")
	}
	return testServer.addr, testServer.password
}

// startTestServer starts a ClickHouse server on a free loopback port, with its data and log in a temporary
// directory, and returns its address, the log's path and a function that stops it and removes the directory.
func startTestServer() (addr, logPath string, stop func(), err error) {
	bin, err := exec.LookPath("clickhouse")
	if err != nil {
		return "", "", nil, fmt.Errorf("the clickhouse binary is not installed: %w", err)
	}
	port, err := freeTestPort()
	if err != nil {
		return "", "", nil, err
	}
	dir, err := os.MkdirTemp("", "clickhouse-test-")
	if err != nil {
		return "", "", nil, err
	}
	cfg := filepath.Join(dir, "config.xml")
	logPath = filepath.Join(dir, "server.log")
	if err := os.WriteFile(cfg, fmt.Appendf(nil, testServerConfig, port, dir), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", nil, err
	}
	log, err := os.Create(logPath) //nolint:gosec // a path in the directory created above
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", nil, err
	}
	cmd := exec.Command(bin, "server", "--config-file="+cfg) //nolint:gosec // the clickhouse binary on PATH
	// Without its watchdog the process is the server itself, so killing it stops the server.
	cmd.Env = append(os.Environ(), "CLICKHOUSE_WATCHDOG_ENABLE=0")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		_ = log.Close()
		_ = os.RemoveAll(dir)
		return "", "", nil, fmt.Errorf("start clickhouse: %w", err)
	}
	// exited closes when the server exits, after waitErr holds why.
	exited := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(exited)
	}()
	stop = func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(testServerTimeout):
			_ = cmd.Process.Kill()
			<-exited
		}
		_ = log.Close()
		_ = os.RemoveAll(dir)
	}
	addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if err := waitTestServer(addr, exited); err != nil {
		out := logExcerpt(logPath)
		stop()
		if waitErr != nil {
			err = fmt.Errorf("%w (%w)", err, waitErr)
		}
		return "", "", nil, fmt.Errorf("%w; server log:\n%s", err, out)
	}
	return addr, logPath, stop, nil
}

// logExcerpt returns the log at path, cut to its first testServerLogHead and last testServerLogTail bytes.
func logExcerpt(path string) string {
	out, err := os.ReadFile(path) //nolint:gosec // a test server's log
	if err != nil {
		return fmt.Sprintf("(unreadable: %v)", err)
	}
	if len(out) <= testServerLogHead+testServerLogTail {
		return string(out)
	}
	return fmt.Sprintf("%s\n[... %d bytes ...]\n%s", out[:testServerLogHead],
		len(out)-testServerLogHead-testServerLogTail, out[len(out)-testServerLogTail:])
}

// freeTestPort returns a loopback port that nothing listens on.
func freeTestPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("find a free port: %w", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// waitTestServer waits until the server at addr answers a ping, failing when exited closes or testServerTimeout
// passes first. Its error holds the last attempt's.
func waitTestServer(addr string, exited <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), testServerTimeout)
	defer cancel()
	for {
		err := ping(ctx, addr)
		if err == nil {
			return nil
		}
		select {
		case <-exited:
			return fmt.Errorf("clickhouse exited before answering: %w", err)
		case <-ctx.Done():
			return fmt.Errorf("clickhouse did not answer within %s: %w", testServerTimeout, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// checkTestServerVersion returns an error unless the server at addr is testServerVersion.
func checkTestServerVersion(addr, password string) error {
	ctx, cancel := context.WithTimeout(context.Background(), testServerTimeout)
	defer cancel()
	c, err := ch.Dial(ctx, ch.Options{Address: addr, Password: password})
	if err != nil {
		return fmt.Errorf("connect to clickhouse at %s: %w", addr, err)
	}
	defer func() { _ = c.Close() }()
	var (
		v       proto.ColStr
		version string
	)
	err = c.Do(ctx, ch.Query{
		Body:   "SELECT version() AS v",
		Result: proto.Results{{Name: "v", Data: &v}},
		OnResult: func(context.Context, proto.Block) error {
			// A block can hold no rows.
			if v.Rows() > 0 {
				version = v.Row(0)
			}
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("read the version of clickhouse at %s: %w", addr, err)
	}
	if version != testServerVersion {
		return fmt.Errorf("clickhouse at %s is version %s, but the tests run against %s", addr, version,
			testServerVersion)
	}
	return nil
}

// ping connects to the server at addr and pings it.
func ping(ctx context.Context, addr string) error {
	c, err := ch.Dial(ctx, ch.Options{Address: addr})
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	return c.Ping(ctx)
}
