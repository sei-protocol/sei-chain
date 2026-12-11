//go:build autobahn_integration

// Package autobahn contains integration tests for Autobahn EVM-only consensus.
//
// Requires a running Autobahn Docker cluster. Run via:
//
//	make autobahn-integration-test
//
// Or directly (cluster must already be up):
//
//	go test -tags autobahn_integration -v ./integration_test/autobahn/...
package autobahn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"golang.org/x/sync/errgroup"

	"github.com/sei-protocol/sei-chain/giga/evmonly/cmd/evmonly-loadtest/scenarios"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// clusterEVMChainID is the EVM chain ID docker/localnode passes to gen-autobahn-config.
const clusterEVMChainID uint64 = 713700

const (
	// setupTimeout bounds TestMain's setup, which runs outside the go test timeout.
	setupTimeout = 30 * time.Minute

	// Cluster lifecycle (TestMain).
	clusterBootTimeout  = 5 * time.Minute
	clusterBootPoll     = 5 * time.Second
	autobahnSettleDelay = 30 * time.Second

	// Fullnode sidecar lifecycle (TestMain).
	fullnodeContainer = "sei-rpc-node"
	// fullnodeStartTimeout bounds `make` getting the container running (image
	// build/pull); fullnodeBootTimeout bounds the node's own boot after that.
	fullnodeStartTimeout = 10 * time.Minute
	fullnodeBootTimeout  = 5 * time.Minute
	fullnodeBootPoll     = 5 * time.Second
	// evmRPCURLOnContainerLocalhost is the EVM RPC address inside the
	// rpc-node container — used with `docker exec ... curl` for readiness
	// checks (the rpc-node's 8545 isn't host-published).
	evmRPCURLOnContainerLocalhost = "http://localhost:8545"
	// fullnodeProbeAddress is read for readiness. Any address answers, with a
	// zero balance unless the genesis alloc funds it.
	fullnodeProbeAddress   = "0x0000000000000000000000000000000000000001"
	fullnodeReceiptTimeout = 2 * time.Minute
	fullnodeReceiptPoll    = 1 * time.Second
	// progressTxAccountBase is past the 4_000 deterministic senders EVMOnlyLoad
	// uses, so a later progress tx is a nonce-0 transfer from a funded account.
	progressTxAccountBase = 1_000_000
	// progressTxAccounts is how many progress-tx senders the genesis alloc funds.
	progressTxAccounts = 256
	// evmOnlyAllocFile is the genesis evm_alloc the cluster starts with, outside
	// build/, which the cluster build empties.
	evmOnlyAllocFile = "integration_test/autobahn/evm_alloc.json"
	// prebuiltImagesEnv selects the -ci make targets, which reuse the prebuilt
	// sei-chain/localnode and sei-chain/rpcnode images and build/seid.
	prebuiltImagesEnv = "AUTOBAHN_PREBUILT_IMAGES"

	// Fault-tolerance subtests. Execution height is read from each
	// validator's own metrics endpoint, so a killed validator drops out of
	// the sample rather than stalling the read.
	heightReadTimeout = 10 * time.Second
	heightPoll        = 1 * time.Second
	livenessTimeout   = 2 * time.Minute
	recoveryTimeout   = 3 * time.Minute
	// haltStableWindow is how long height must stand still to count as a
	// halt; the timeout leaves room for in-flight blocks to drain through
	// runExecute on the validators that are still up.
	haltStableWindow  = 20 * time.Second
	haltStableTimeout = 2 * time.Minute
	seidExitTimeout   = 30 * time.Second
	seidExitPoll      = 200 * time.Millisecond

	evmOnlyLoadTxs     = 4_000
	evmOnlyLoadTimeout = 3 * time.Minute
	evmOnlyMetricsURL  = "http://127.0.0.1:26660/metrics"
	evmOnlyNextBlock   = "tendermint_internal_autobahn_data_next_block"
	evmOnlyTxLatency   = "tendermint_internal_autobahn_data_latency_count"

	// RPC query checks that run after EVMOnlyLoad's transfers execute.
	evmOnlyRPCTimeout = 3 * time.Minute
	evmOnlyRPCPoll    = 200 * time.Millisecond
	// evmOnlyContractDeployerAccount is past the load and progress-tx senders,
	// so the contract deploy is the first transaction from its account.
	evmOnlyContractDeployerAccount = 2_000_000
	evmOnlyContractGasLimit        = 200_000
	evmOnlyTransferGas             = 21_000
)

var (
	// evmOnlyContractRuntime returns storage slot 0 as one 32-byte word:
	// PUSH1 0 SLOAD PUSH1 0 MSTORE PUSH1 32 PUSH1 0 RETURN.
	evmOnlyContractRuntime = []byte{0x60, 0x00, 0x54, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3}
	// evmOnlyContractInitCode stores evmOnlyContractSlotValue at slot 0, emits
	// one log with topic evmOnlyContractLogTopic and no data, then deploys
	// evmOnlyContractRuntime.
	evmOnlyContractInitCode = append([]byte{
		0x60, 0x2a, 0x60, 0x00, 0x55, // SSTORE(0, 0x2a)
		0x60, 0x01, 0x60, 0x00, 0x60, 0x00, 0xa1, // LOG1(0, 0, topic 1)
		0x60, 0x0b, 0x60, 0x18, 0x60, 0x00, 0x39, // CODECOPY(0, 24, 11)
		0x60, 0x0b, 0x60, 0x00, 0xf3, // RETURN(0, 11)
	}, evmOnlyContractRuntime...)
	evmOnlyContractSlotValue = common.BigToHash(big.NewInt(0x2a))
	evmOnlyContractLogTopic  = common.BigToHash(big.NewInt(1))
)

// clusterSize is set once at TestAutobahn start from the number of running
// sei-node-* containers. Subtests read it (and maxFaults) from here.
var (
	clusterSize   int
	maxFaults     int
	progressTxSeq atomic.Uint64
)

// listRunningNodes returns the container names of currently-running
// sei-node-* containers.
func listRunningNodes(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("docker", "ps",
		"--filter", "name=sei-node-",
		"--filter", "status=running",
		"--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	return strings.Fields(strings.TrimSpace(string(out)))
}

// assertAutobahnEnabled checks that "GigaRouter initialized" appears in every
// currently-running sei-node-* container's logs. Guards against accidental
// disablement. Scoped to live containers so killed nodes (from earlier tests)
// don't false-positive on stale host-side log files.
func assertAutobahnEnabled(t *testing.T) {
	t.Helper()
	names := listRunningNodes(t)
	if len(names) == 0 {
		t.Fatalf("no running sei-node-* containers")
	}
	for _, name := range names {
		// seid writes logs to a file inside the container (not stdout), so we
		// grep via docker exec rather than `docker logs`. Each container only
		// has its own seid-<id>.log under the repo-relative build/generated/logs.
		cmd := exec.Command("docker", "exec", name, "sh", "-c",
			"grep -q 'GigaRouter initialized' build/generated/logs/seid-*.log")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("autobahn not enabled on %s (no 'GigaRouter initialized' in container log): %v\n%s",
				name, err, out)
		}
	}
}

func assertEVMOnlyEnabled(t *testing.T) {
	t.Helper()
	for _, name := range listRunningNodes(t) {
		cmd := exec.Command("docker", "exec", name, "sh", "-c",
			"grep -q 'Autobahn EVM-only execution enabled with disk-backed Giga storage' build/generated/logs/seid-*.log")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("EVM-only execution not enabled on %s: %v\n%s", name, err, out)
		}
	}
}

// TestMain brings up the autobahn docker cluster and the fullnode sidecar
// before the tests run and tears them down afterward. The working directory
// is changed to the repo root so the `make docker-cluster-*` targets resolve
// their relative paths.
func TestMain(m *testing.M) {
	root, err := findRepoRoot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "find repo root: %v\n", err)
		os.Exit(1)
	}
	if err := os.Chdir(root); err != nil {
		fmt.Fprintf(os.Stderr, "chdir to %s: %v\n", root, err)
		os.Exit(1)
	}
	if err := setup(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		teardownCluster()
		os.Exit(1)
	}
	code := m.Run()
	teardownCluster()
	os.Exit(code)
}

// findRepoRoot walks up from the current working directory looking for the
// first directory containing a go.mod.
func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found above %s", dir)
		}
		dir = parent
	}
}

// setup brings up the validator cluster and the fullnode sidecar, failing
// if they are not both ready within setupTimeout.
func setup() error {
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()
	if err := setupCluster(ctx); err != nil {
		return fmt.Errorf("cluster setup failed: %w", err)
	}
	if err := setupFullnodeNode(ctx); err != nil {
		return fmt.Errorf("fullnode sidecar setup failed: %w", err)
	}
	return nil
}

// runMake runs `make <target>` from the current directory, streaming output.
// The process and its children are killed when ctx ends.
func runMake(ctx context.Context, env []string, target string) error {
	cmd := exec.CommandContext(ctx, "make", target)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	return err
}

// pause waits for d, returning ctx's error if ctx ends first.
func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// setupCluster starts the autobahn docker cluster and waits until all nodes
// have signalled readiness via build/generated/launch.complete.
func setupCluster(ctx context.Context) error {
	fmt.Println("=== Starting Autobahn Integration Tests ===")
	// Best-effort cleanup of any prior cluster, then wipe generated state.
	_ = runMake(ctx, nil, "docker-cluster-stop")
	if err := os.RemoveAll("build/generated"); err != nil {
		return fmt.Errorf("rm -rf build/generated: %w", err)
	}
	if err := writeEVMOnlyGenesisAlloc(evmOnlyAllocFile); err != nil {
		return fmt.Errorf("write %s: %w", evmOnlyAllocFile, err)
	}
	target := "docker-cluster-start"
	if prebuiltImages() {
		target += "-ci"
	}
	if err := runMake(ctx, []string{"AUTOBAHN=true", "DOCKER_DETACH=true", "EVM_ALLOC_FILE=" + evmOnlyAllocFile}, target); err != nil {
		return fmt.Errorf("%s: %w", target, err)
	}
	// Count created containers (they exist immediately post-compose-up) to
	// determine how many launch.complete entries to wait for.
	expected, err := countSeiContainers(ctx)
	if err != nil {
		return fmt.Errorf("count cluster containers: %w", err)
	}
	if expected == 0 {
		return fmt.Errorf("no sei-node-* containers found after %s", target)
	}
	fmt.Printf("Waiting for %d nodes to be ready...\n", expected)
	deadline := time.Now().Add(clusterBootTimeout)
	for time.Now().Before(deadline) {
		if n := countLaunchComplete("build/generated/launch.complete"); n >= expected {
			fmt.Printf("All %d nodes are ready\n", expected)
			fmt.Printf("Waiting %s for autobahn connections to establish...\n", autobahnSettleDelay)
			return pause(ctx, autobahnSettleDelay)
		}
		if err := pause(ctx, clusterBootPoll); err != nil {
			return fmt.Errorf("waiting for nodes to be ready: %w", err)
		}
	}
	return fmt.Errorf("cluster failed to start within %s", clusterBootTimeout)
}

// countSeiContainers returns the number of sei-node-* containers that exist
// (running or not yet started).
func countSeiContainers(ctx context.Context) (int, error) {
	out, err := exec.CommandContext(ctx, "docker", "ps", "-a",
		"--filter", "name=sei-node-",
		"--format", "{{.Names}}").Output()
	if err != nil {
		return 0, err
	}
	return len(strings.Fields(strings.TrimSpace(string(out)))), nil
}

func prebuiltImages() bool {
	return os.Getenv(prebuiltImagesEnv) == "true"
}

// setupFullnodeNode boots an autobahn fullnode sidecar alongside the validator
// cluster. Backgrounded via cmd.Start() because `make run-rpc-node-skipbuild`
// uses `docker run --rm` (foreground until the container exits); the actual
// container detaches from this process once it starts.
//
// Uses run-rpc-node-skipbuild so the rpc-node reuses the seid binary the
// validator containers already compiled — skips a second multi-minute
// `go install` cycle. The autobahn role itself comes from mode = "full"
// in docker/rpcnode/config/config.toml — setup.go picks the fullnode
// constructor when there's no local validator key.
func setupFullnodeNode(ctx context.Context) error {
	fmt.Println("=== Starting fullnode sidecar ===")
	_ = runMake(ctx, nil, "kill-rpc-node") // best-effort cleanup

	// Discover the cluster size from docker so the rpc-node's autobahn config
	// covers exactly the validators that came up — non-four-node test runs
	// would otherwise produce a mismatched committee.
	clusterSize, err := countSeiContainers(ctx)
	if err != nil {
		return fmt.Errorf("count cluster containers: %w", err)
	}
	if clusterSize == 0 {
		return fmt.Errorf("no sei-node-* containers found; setupCluster must run first")
	}
	target := "run-rpc-node-skipbuild"
	if prebuiltImages() {
		target += "-ci"
	}
	cmd := exec.Command("make", target)
	cmd.Env = append(os.Environ(), "AUTOBAHN=true", "EVM_ALLOC_FILE="+evmOnlyAllocFile, fmt.Sprintf("CLUSTER_SIZE=%d", clusterSize))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start make %s: %w", target, err)
	}
	// Reap the process when it eventually exits (e.g. on container kill);
	// not blocking on Wait here since the container runs for the duration
	// of the test suite.
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	// Phase 1: wait for the container to exist and run. Anything `make` does
	// before `docker run` (image build, pull) lands here, not in the boot budget.
	startDeadline := time.Now().Add(fullnodeStartTimeout)
	for !fullnodeRunning(ctx) {
		select {
		case err := <-exited:
			return fmt.Errorf("make %s exited before %s was running: %v", target, fullnodeContainer, err)
		default:
		}
		if !time.Now().Before(startDeadline) {
			return fmt.Errorf("fullnode sidecar container didn't start within %s", fullnodeStartTimeout)
		}
		if err := pause(ctx, fullnodeBootPoll); err != nil {
			return fmt.Errorf("waiting for %s to start: %w", fullnodeContainer, err)
		}
	}

	// Phase 2: the node's own boot.
	deadline := time.Now().Add(fullnodeBootTimeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			return fmt.Errorf("make %s exited while %s was booting: %v", target, fullnodeContainer, err)
		default:
		}
		if fullnodeRunning(ctx) && fullnodeEVMReady() {
			fmt.Println("fullnode sidecar is ready")
			return nil
		}
		if err := pause(ctx, fullnodeBootPoll); err != nil {
			return fmt.Errorf("waiting for %s to boot: %w", fullnodeContainer, err)
		}
	}
	return fmt.Errorf("fullnode sidecar didn't come up within %s of the container starting", fullnodeBootTimeout)
}

func fullnodeRunning(ctx context.Context) bool {
	out, err := exec.CommandContext(ctx, "docker", "ps",
		"--filter", "name="+fullnodeContainer,
		"--filter", "status=running",
		"--format", "{{.Names}}").Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == fullnodeContainer
}

// fullnodeEVMReady reports whether the sidecar answers eth_getBalance on the
// EVM-only RPC.
func fullnodeEVMReady() bool {
	r, err := evmRPCInContainer(fullnodeContainer, "eth_getBalance", []any{fullnodeProbeAddress, "latest"})
	return err == nil && r.Error == nil && len(r.Result) > 0
}

type evmRPCResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *evmRPCError    `json:"error,omitempty"`
}

type evmRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// evmRPCInContainer POSTs a JSON-RPC call to the given container's
// localhost:8545. The fullnode container's 8545 isn't host-published; this
// is the only way to talk to it without changing the run target.
func evmRPCInContainer(container, method string, params any) (*evmRPCResponse, error) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": method, "params": params,
	})
	if err != nil {
		return nil, err
	}
	out, err := exec.Command("docker", "exec", container,
		"curl", "-sf", "--max-time", "10", "-X", "POST",
		"-H", "content-type: application/json",
		"--data", string(body),
		evmRPCURLOnContainerLocalhost).Output()
	if err != nil {
		return nil, fmt.Errorf("docker exec curl: %v", err)
	}
	var r evmRPCResponse
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, fmt.Errorf("decode (body=%s): %w", out, err)
	}
	return &r, nil
}

// teardownCluster tears down every container TestMain brought up: first
// the fullnode sidecar (so its run-rpc-node `docker run --rm` process
// exits cleanly), then the validator cluster. Best-effort — errors are
// ignored so a partially-failed setupCluster can still clean up. Adding
// new sidecars later goes here too.
func teardownCluster() {
	fmt.Println("=== Stopping fullnode sidecar ===")
	_ = runMake(context.Background(), nil, "kill-rpc-node")
	fmt.Println("=== Stopping cluster ===")
	_ = runMake(context.Background(), nil, "docker-cluster-stop")
}

// countLaunchComplete returns the number of non-empty lines in the launch
// marker file (one per node). Returns 0 if the file does not exist.
func countLaunchComplete(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	n := 0
	s := bufio.NewScanner(f)
	for s.Scan() {
		if strings.TrimSpace(s.Text()) != "" {
			n++
		}
	}
	return n
}

func TestAutobahn(t *testing.T) {
	names := listRunningNodes(t)
	if len(names) == 0 {
		t.Fatalf("no running sei-node-* containers")
	}
	clusterSize = len(names)
	// BFT tolerates f faults in a cluster of n = 3f + 1 assuming equal
	// validator weights.
	// TODO: derive from stake weights once autobahn supports non-uniform
	// validator sets.
	maxFaults = (clusterSize - 1) / 3
	t.Logf("cluster size = %d, max tolerated faults = %d (assuming equal weights)", clusterSize, maxFaults)

	// EVMOnlyLoad needs every validator, so it runs first. The fault
	// subtests leave validators dead behind them and run in order:
	// HaltsBeyondMaxFaults kills one node past the set LivenessUnderMaxFaults
	// already killed.
	t.Run("EVMOnlyLoad", testEVMOnlyLoad)
	t.Run("LivenessUnderMaxFaults", testLivenessUnderMaxFaults)
	t.Run("HaltsBeyondMaxFaults", testHaltsBeyondMaxFaults)
	t.Run("Recovery", testRecovery)
}

// clusterHeight returns the highest execution height any running validator
// reports. A validator whose seid was killed stops serving metrics and drops
// out of the sample; the read fails only when no validator answers at all.
func clusterHeight(t *testing.T) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), heightReadTimeout)
	defer cancel()
	height := int64(-1)
	for _, container := range listRunningNodes(t) {
		executed, _, err := evmOnlyExecutionProgress(ctx, container)
		if err != nil {
			continue
		}
		height = max(height, executed)
	}
	if height < 0 {
		t.Fatalf("no validator reported an execution height")
	}
	return height
}

// waitForStableHeight returns the height once it has stayed constant for at
// least window. Used after killing validators: the cluster stops accepting new
// blocks immediately, but blocks already in flight keep draining through
// runExecute for a bounded but per-run variable time, so a halt is only
// observable as height standing still.
func waitForStableHeight(t *testing.T, window, timeout time.Duration) int64 {
	t.Helper()
	deadline := time.Now().Add(timeout)
	h := clusterHeight(t)
	stableSince := time.Now()
	for time.Now().Before(deadline) {
		if time.Since(stableSince) >= window {
			return h
		}
		time.Sleep(heightPoll)
		nh := clusterHeight(t)
		if nh != h {
			h = nh
			stableSince = time.Now()
		}
	}
	t.Fatalf("height did not stabilize within %s (last seen %d)", timeout, h)
	return 0
}

// killNode kills seid inside sei-node-<i> via pkill and waits until the
// process is gone. Tolerates pkill non-zero (already dead). Restarting
// before that wait would spawn a second seid in the same container.
func killNode(t *testing.T, i int) {
	t.Helper()
	name := fmt.Sprintf("sei-node-%d", i)
	t.Logf("killing seid on node %d...", i)
	_ = exec.Command("docker", "exec", name, "sh", "-c", "pkill seid").Run()
	deadline := time.Now().Add(seidExitTimeout)
	for time.Now().Before(deadline) {
		out, err := exec.Command("docker", "exec", name, "sh", "-c", "pgrep seid").Output()
		if err != nil || strings.TrimSpace(string(out)) == "" {
			return
		}
		time.Sleep(seidExitPoll)
	}
	t.Fatalf("seid still running on %s after pkill (%s)", name, seidExitTimeout)
}

// restartNode re-invokes the container's seid-start script inside sei-node-<i>.
// The script backgrounds seid and exits, so `docker exec -d` is the right mode:
// it returns immediately while seid keeps running.
//
// Precondition: seid must NOT already be running on the target. start_sei.sh
// unconditionally spawns a new seid process; calling this while one is alive
// produces two seid instances in the same container (port/CMS-lock conflict).
// Callers should killNode first.
func restartNode(t *testing.T, i int) {
	t.Helper()
	t.Logf("restarting seid on node %d...", i)
	name := fmt.Sprintf("sei-node-%d", i)
	cmd := exec.Command("docker", "exec", "-d",
		"-e", fmt.Sprintf("ID=%d", i),
		name, "/usr/bin/start_sei.sh")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restartNode %d: %v\n%s", i, err, out)
	}
}

// evmOnlyGenesisBalance is the genesis balance of each sender the tests sign
// for, 1,000,000 SEI.
var evmOnlyGenesisBalance = new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(params.Ether))

// writeEVMOnlyGenesisAlloc writes to path an evm_alloc funding the
// DeterministicPrivateKey senders the tests sign for: EVMOnlyLoad's, from 1,
// the progress txs' and the contract deployers.
func writeEVMOnlyGenesisAlloc(path string) error {
	accounts := []uint64{evmOnlyContractDeployerAccount, evmOnlyFailingDeployerAccount}
	for i := uint64(1); i <= evmOnlyLoadTxs; i++ {
		accounts = append(accounts, i)
	}
	for i := uint64(1); i <= progressTxAccounts; i++ {
		accounts = append(accounts, progressTxAccountBase+i)
	}
	alloc := make(map[common.Address]*hexutil.Big, len(accounts))
	for _, account := range accounts {
		key, err := scenarios.DeterministicPrivateKey(account)
		if err != nil {
			return fmt.Errorf("sender %d key: %w", account, err)
		}
		alloc[crypto.PubkeyToAddress(key.PublicKey)] = (*hexutil.Big)(evmOnlyGenesisBalance)
	}
	data, err := json.Marshal(alloc)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func evmOnlyTransferConfig(txs int) scenarios.Config {
	return scenarios.Config{
		TxsPerBlock: txs,
		ChainID:     new(big.Int).SetUint64(clusterEVMChainID),
		// Twice the 1 gwei minimum, since blocks the load fills past half raise the base fee above it.
		GasPrice:      big.NewInt(2_000_000_000),
		SenderBalance: evmOnlyGenesisBalance,
		TransferValue: big.NewInt(1),
		TxGasLimit:    21_000,
	}
}

// buildProgressTx returns one raw transfer from a sender that EVMOnlyLoad
// never used. SameSender plus a high block number picks DeterministicPrivateKey
// at progressTxAccountBase+seq, nonce 0.
func buildProgressTx(t *testing.T) []byte {
	t.Helper()
	cfg := evmOnlyTransferConfig(1)
	cfg.SameSender = true
	workload, err := scenarios.NewTransferWorkload(cfg, evmOnlyLoadState{})
	if err != nil {
		t.Fatalf("create progress-tx workload: %v", err)
	}
	seq := progressTxSeq.Add(1)
	if seq > progressTxAccounts {
		t.Fatalf("progress tx %d is past the %d funded progress-tx senders", seq, progressTxAccounts)
	}
	block, err := workload.BuildBlock(t.Context(), progressTxAccountBase+seq)
	if err != nil {
		t.Fatalf("build progress tx: %v", err)
	}
	if len(block.Txs) != 1 {
		t.Fatalf("progress tx workload returned %d txs, want 1", len(block.Txs))
	}
	return block.Txs[0]
}

func sendEvmTx(t *testing.T, container string) (common.Hash, []byte) {
	t.Helper()
	raw := buildProgressTx(t)
	tx := new(ethtypes.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		t.Fatalf("decode progress tx: %v", err)
	}
	response, err := evmRPCInContainer(container, "eth_sendRawTransaction", []any{hexutil.Encode(raw)})
	if err != nil {
		t.Fatalf("send progress tx to %s: %v", container, err)
	}
	if response.Error != nil {
		t.Fatalf("send progress tx to %s: rpc %d %s", container, response.Error.Code, response.Error.Message)
	}
	return tx.Hash(), raw
}

// sendEvmTxAndWait submits a raw EVM-only transfer through container and waits
// until the fullnode has a receipt, proving that transactions are included.
func sendEvmTxAndWait(t *testing.T, container string, timeout time.Duration) int64 {
	t.Helper()
	base := clusterHeight(t)
	hash, raw := sendEvmTx(t, container)
	waitForEVMReceipt(t, container, hash, timeout)
	assertFullnodeExecutedTx(t, raw)
	height := clusterHeight(t)
	if height <= base {
		t.Fatalf("expected tx %s to land after height %d, last height %d", hash, base, height)
	}
	return height
}

// sendEvmTxExpectNoInclusion submits a tx after quorum loss. Height must stay
// at baseHeight and neither the validator nor the fullnode may serve a receipt.
func sendEvmTxExpectNoInclusion(t *testing.T, container string, baseHeight int64) {
	t.Helper()
	hash, _ := sendEvmTx(t, container)
	hAfter := waitForStableHeight(t, haltStableWindow, haltStableTimeout)
	if hAfter != baseHeight {
		t.Fatalf("expected no inclusion after quorum loss, but height advanced from %d to %d", baseHeight, hAfter)
	}
	if evmReceiptPresent(container, hash) {
		t.Fatalf("expected no inclusion after quorum loss, but %s has a receipt for %s", container, hash)
	}
	if evmReceiptPresent(fullnodeContainer, hash) {
		t.Fatalf("expected no inclusion after quorum loss, but fullnode has a receipt for %s", hash)
	}
	t.Logf("height stayed at %d after submitted tx %s", hAfter, hash)
}

func evmReceiptPresent(container string, hash common.Hash) bool {
	response, err := evmRPCInContainer(container, "eth_getTransactionReceipt", []any{hash})
	return err == nil && response.Error == nil && len(response.Result) > 0 && string(response.Result) != "null"
}

func waitForEVMReceipt(t *testing.T, container string, hash common.Hash, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if evmReceiptPresent(container, hash) {
			return
		}
		time.Sleep(fullnodeReceiptPoll)
	}
	t.Fatalf("%s served no receipt for %s within %s", container, hash, timeout)
}

// testLivenessUnderMaxFaults kills f = maxFaults validators (from the highest
// index downward). With clusterSize - f = 2f + 1 honest validators left, a
// submitted transaction must still finalize.
func testLivenessUnderMaxFaults(t *testing.T) {
	assertAutobahnEnabled(t)
	before := clusterHeight(t)
	t.Logf("height before: %d (killing %d validator(s), expecting a committed tx)", before, maxFaults)
	for i := 0; i < maxFaults; i++ {
		killNode(t, clusterSize-1-i)
	}
	t.Logf("height after: %d", sendEvmTxAndWait(t, "sei-node-0", livenessTimeout))
}

// testHaltsBeyondMaxFaults kills one validator beyond maxFaults, relying on
// LivenessUnderMaxFaults having killed the first maxFaults. Quorum is lost, so
// a submitted transaction must not finalize.
func testHaltsBeyondMaxFaults(t *testing.T) {
	assertAutobahnEnabled(t)
	killNode(t, clusterSize-1-maxFaults)
	halted := waitForStableHeight(t, haltStableWindow, haltStableTimeout)
	t.Logf("height: %d (expecting halt)", halted)
	sendEvmTxExpectNoInclusion(t, "sei-node-0", halted)
}

// testRecovery establishes its own halted precondition, then restarts one
// validator — the fault count returns to maxFaults, quorum is restored, and
// the chain must resume. Exercises the autobahn restart path (handshaker
// skipped, runExecute resumes from app.Info().LastBlockHeight).
//
// Self-contained: killNode is idempotent, so this works whether run in
// isolation or after LivenessUnderMaxFaults / HaltsBeyondMaxFaults.
func testRecovery(t *testing.T) {
	assertAutobahnEnabled(t)
	for i := 0; i <= maxFaults; i++ {
		killNode(t, clusterSize-1-i)
	}
	halted := waitForStableHeight(t, haltStableWindow, haltStableTimeout)
	t.Logf("chain halted at height %d; restarting one validator", halted)

	restartNode(t, clusterSize-1-maxFaults)
	t.Logf("height after restart: %d", sendEvmTxAndWait(t, "sei-node-0", recoveryTimeout))

	// assertAutobahnEnabled greps every running container's log. The restarted
	// node is among them, and start_sei.sh truncates its log on restart (`>`
	// not `>>`), so the match on that one container necessarily comes from a
	// post-restart GigaRouter init — i.e., the restart reached giga setup.
	assertAutobahnEnabled(t)
}

type evmOnlyLoadState struct{}

func (evmOnlyLoadState) SetBalance(common.Address, *big.Int)               {}
func (evmOnlyLoadState) SetCode(common.Address, []byte)                    {}
func (evmOnlyLoadState) SetState(common.Address, common.Hash, common.Hash) {}

func testEVMOnlyLoad(t *testing.T) {
	assertAutobahnEnabled(t)
	assertEVMOnlyEnabled(t)
	assertTendermintRPCDisabled(t)
	if clusterSize != 4 {
		t.Fatalf("EVM-only Docker load test requires four validators, got %d", clusterSize)
	}

	workload, err := scenarios.NewTransferWorkload(evmOnlyTransferConfig(evmOnlyLoadTxs), evmOnlyLoadState{})
	if err != nil {
		t.Fatalf("create EVM-only transfer workload: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), evmOnlyLoadTimeout)
	defer cancel()
	block, err := workload.BuildBlock(ctx, 1)
	if err != nil {
		t.Fatalf("build EVM-only transfer workload: %v", err)
	}

	clients := make([]*ethrpc.Client, clusterSize)
	for i := range clients {
		client, err := ethrpc.DialContext(ctx, fmt.Sprintf("http://localhost:%d", 8545+2*i))
		if err != nil {
			t.Fatalf("create node %d EVM RPC client: %v", i, err)
		}
		clients[i] = client
		t.Cleanup(client.Close)
	}
	started := time.Now()
	group, groupCtx := errgroup.WithContext(ctx)
	for nodeIndex, client := range clients {
		nodeIndex, client := nodeIndex, client
		group.Go(func() error {
			for txIndex := nodeIndex; txIndex < len(block.Txs); txIndex += len(clients) {
				var hash common.Hash
				if err := client.CallContext(groupCtx, &hash, "eth_sendRawTransaction", hexutil.Bytes(block.Txs[txIndex])); err != nil {
					return fmt.Errorf("send raw transaction %d through node %d: %w", txIndex, nodeIndex, err)
				}
				if want := crypto.Keccak256Hash(block.Txs[txIndex]); hash != want {
					return fmt.Errorf("send raw transaction %d through node %d: hash %s, want %s", txIndex, nodeIndex, hash, want)
				}
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}

	lastHeight, included := waitForEVMOnlyTxs(t, ctx, listRunningNodes(t), len(block.Txs))
	assertEVMOnlyReceipts(t, ctx, clients, block.Txs)
	assertEVMOnlyBalances(t, ctx, clients, block.Txs)
	assertEVMOnlyTransactionCount(t, ctx, clients, block.Txs)
	assertEVMOnlyChainID(t, ctx, clients)
	assertEVMOnlyBlockNumber(t, ctx, clients, lastHeight)
	assertFullnodeExecutedTx(t, block.Txs[0])
	elapsed := time.Since(started)
	t.Logf("Autobahn finalized %d raw EVM transfers through %d validators in %s (%.0f tx/s)",
		included, clusterSize, elapsed.Round(time.Millisecond), float64(included)/elapsed.Seconds())
	t.Logf("all validators executed through at least height %d", lastHeight)

	rpcCtx, rpcCancel := context.WithTimeout(t.Context(), evmOnlyRPCTimeout)
	defer rpcCancel()
	assertEVMOnlyBlockQueries(t, rpcCtx, clients, block.Txs[0])
	assertEVMOnlyNodeInfo(t, rpcCtx, clients)
	contract, deploy := assertEVMOnlyContractQueries(t, rpcCtx, clients)
	assertEVMOnlyTraces(t, rpcCtx, clients, contract, deploy)
	assertEVMOnlyPastState(t, rpcCtx, clients, contract, deploy)
	assertEVMOnlyCallOverrides(t, rpcCtx, clients, contract, deploy)
	assertEVMOnlyNewHeads(t, rpcCtx, clients)
	assertEVMOnlySimulations(t, rpcCtx, clients)
	assertEVMOnlyFilters(t, rpcCtx, clients)
	assertEVMOnlyTransactionErrors(t, rpcCtx, clients, block.Txs[0])
}

func assertEVMOnlyBalances(t *testing.T, ctx context.Context, clients []*ethrpc.Client, txs []abevm.RawTx) {
	t.Helper()
	want := big.NewInt(1)
	for nodeIndex, client := range clients {
		tx := new(ethtypes.Transaction)
		if err := tx.UnmarshalBinary(txs[nodeIndex]); err != nil {
			t.Fatalf("decode EVM-only transaction %d: %v", nodeIndex, err)
		}
		var got hexutil.Big
		if err := client.CallContext(ctx, &got, "eth_getBalance", tx.To(), "latest"); err != nil {
			t.Fatalf("read EVM-only balance %s from node %d: %v", tx.To(), nodeIndex, err)
		}
		if got.ToInt().Cmp(want) != 0 {
			t.Fatalf("node %d returned balance %s for %s, want %s", nodeIndex, got.ToInt(), tx.To(), want)
		}
	}
}

// assertEVMOnlyTransactionCount checks eth_getTransactionCount against every
// node: each transfer's sender starts at nonce 0 and sends exactly one
// transaction, so its committed nonce should now be 1.
func assertEVMOnlyTransactionCount(t *testing.T, ctx context.Context, clients []*ethrpc.Client, txs []abevm.RawTx) {
	t.Helper()
	signer := ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(clusterEVMChainID))
	for nodeIndex, client := range clients {
		tx := new(ethtypes.Transaction)
		if err := tx.UnmarshalBinary(txs[nodeIndex]); err != nil {
			t.Fatalf("decode EVM-only transaction %d: %v", nodeIndex, err)
		}
		sender, err := ethtypes.Sender(signer, tx)
		if err != nil {
			t.Fatalf("recover EVM-only sender for transaction %d: %v", nodeIndex, err)
		}
		var got hexutil.Uint64
		if err := client.CallContext(ctx, &got, "eth_getTransactionCount", sender, "latest"); err != nil {
			t.Fatalf("read EVM-only transaction count %s from node %d: %v", sender, nodeIndex, err)
		}
		if got != 1 {
			t.Fatalf("node %d returned transaction count %d for %s, want 1", nodeIndex, got, sender)
		}
	}
}

// assertEVMOnlyChainID checks eth_chainId against every node.
func assertEVMOnlyChainID(t *testing.T, ctx context.Context, clients []*ethrpc.Client) {
	t.Helper()
	wantChainID := new(big.Int).SetUint64(clusterEVMChainID)
	for nodeIndex, client := range clients {
		var chainID hexutil.Big
		if err := client.CallContext(ctx, &chainID, "eth_chainId"); err != nil {
			t.Fatalf("read EVM-only chain ID from node %d: %v", nodeIndex, err)
		}
		if (*big.Int)(&chainID).Cmp(wantChainID) != 0 {
			t.Fatalf("node %d returned chain ID %s, want %s", nodeIndex, (*big.Int)(&chainID), wantChainID)
		}
	}
}

// assertEVMOnlyBlockNumber checks eth_blockNumber against every node once the
// load run has finalized through minHeight.
func assertEVMOnlyBlockNumber(t *testing.T, ctx context.Context, clients []*ethrpc.Client, minHeight int64) {
	t.Helper()
	for nodeIndex, client := range clients {
		var height hexutil.Uint64
		if err := client.CallContext(ctx, &height, "eth_blockNumber"); err != nil {
			t.Fatalf("read EVM-only block number from node %d: %v", nodeIndex, err)
		}
		if int64(height) < minHeight {
			t.Fatalf("node %d returned block number %d, want at least %d", nodeIndex, height, minHeight)
		}
	}
}

func assertEVMOnlyReceipts(t *testing.T, ctx context.Context, clients []*ethrpc.Client, txs []abevm.RawTx) {
	t.Helper()
	for nodeIndex, client := range clients {
		tx := new(ethtypes.Transaction)
		if err := tx.UnmarshalBinary(txs[nodeIndex]); err != nil {
			t.Fatalf("decode EVM-only transaction %d: %v", nodeIndex, err)
		}
		txHash := tx.Hash()
		var got *struct {
			BlockHash        common.Hash     `json:"blockHash"`
			BlockNumber      hexutil.Uint64  `json:"blockNumber"`
			GasUsed          hexutil.Uint64  `json:"gasUsed"`
			Status           hexutil.Uint64  `json:"status"`
			To               *common.Address `json:"to"`
			TransactionHash  common.Hash     `json:"transactionHash"`
			TransactionIndex hexutil.Uint64  `json:"transactionIndex"`
		}
		raw := waitForEVMOnlyNodeResult(t, ctx, client, nodeIndex, "eth_getTransactionReceipt", txHash)
		decodeEVMOnlyResult(t, nodeIndex, "eth_getTransactionReceipt", raw, &got)
		if got.BlockHash == (common.Hash{}) {
			t.Fatalf("node %d returned an empty block hash for receipt %s", nodeIndex, txHash)
		}
		if got.BlockNumber == 0 {
			t.Fatalf("node %d returned block zero for receipt %s", nodeIndex, txHash)
		}
		if got.GasUsed != hexutil.Uint64(21_000) {
			t.Fatalf("node %d returned gasUsed %d for receipt %s", nodeIndex, got.GasUsed, txHash)
		}
		if got.Status != hexutil.Uint64(ethtypes.ReceiptStatusSuccessful) {
			t.Fatalf("node %d returned status %d for receipt %s", nodeIndex, got.Status, txHash)
		}
		if got.To == nil || tx.To() == nil || *got.To != *tx.To() {
			t.Fatalf("node %d returned to %v for receipt %s", nodeIndex, got.To, txHash)
		}
		if got.TransactionHash != txHash {
			t.Fatalf("node %d returned transaction hash %s, want %s", nodeIndex, got.TransactionHash, txHash)
		}
	}
}

// assertFullnodeExecutedTx requires the fullnode sidecar to serve a receipt for
// raw. The sidecar proposes nothing, so a receipt there is the observable proof
// that Autobahn's fullnode role pulled the committee's blocks and executed
// them. It trails the validators, hence the poll.
func assertFullnodeExecutedTx(t *testing.T, raw []byte) {
	t.Helper()
	tx := new(ethtypes.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		t.Fatalf("decode EVM-only transaction: %v", err)
	}
	waitForEVMReceipt(t, fullnodeContainer, tx.Hash(), fullnodeReceiptTimeout)
	t.Logf("fullnode %s executed %s", fullnodeContainer, tx.Hash())
}

// assertTendermintRPCDisabled checks that no validator serves Tendermint RPC:
// Autobahn serves the EVM JSON-RPC only.
func assertTendermintRPCDisabled(t *testing.T) {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	for i := range clusterSize {
		response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/status", 26657+3*i))
		if err != nil {
			continue
		}
		_ = response.Body.Close()
		t.Fatalf("node %d unexpectedly serves Tendermint RPC with HTTP status %s", i, response.Status)
	}
}

func waitForEVMOnlyTxs(t *testing.T, ctx context.Context, containers []string, target int) (int64, int) {
	t.Helper()
	for {
		if err := ctx.Err(); err != nil {
			t.Fatalf("waiting for %d EVM-only transactions on every validator: %v", target, err)
		}
		minHeight := int64(^uint64(0) >> 1)
		minExecuted := target
		allExecuted := true
		for _, container := range containers {
			height, executed, err := evmOnlyExecutionProgress(ctx, container)
			if err != nil || executed < target {
				allExecuted = false
				break
			}
			minHeight = min(minHeight, height)
			minExecuted = min(minExecuted, executed)
		}
		if allExecuted {
			return minHeight, minExecuted
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func evmOnlyExecutionProgress(ctx context.Context, container string) (int64, int, error) {
	out, err := exec.CommandContext(ctx, "docker", "exec", container, "curl", "-fsS", evmOnlyMetricsURL).Output()
	if err != nil {
		return 0, 0, err
	}
	nextBlock, ok := prometheusSample(out, evmOnlyNextBlock, `stage="execute"`)
	if !ok || nextBlock < 1 {
		return 0, 0, fmt.Errorf("missing EVM-only execution height metric")
	}
	executed, ok := prometheusSample(out, evmOnlyTxLatency, `resource="txs"`, `stage="execute"`)
	if !ok {
		return 0, 0, fmt.Errorf("missing EVM-only executed transaction metric")
	}
	return int64(nextBlock) - 1, int(executed), nil
}

func prometheusSample(metrics []byte, name string, labels ...string) (float64, bool) {
	scanner := bufio.NewScanner(strings.NewReader(string(metrics)))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, name+"{") {
			continue
		}
		matches := true
		for _, label := range labels {
			if !strings.Contains(line, label) {
				matches = false
				break
			}
		}
		if !matches {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, false
		}
		value, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			return 0, false
		}
		return value, true
	}
	return 0, false
}

// evmOnlyBlockSummary is the part of an eth_getBlockBy* response, with
// transaction hashes only, that the RPC query checks compare.
type evmOnlyBlockSummary struct {
	Hash         common.Hash    `json:"hash"`
	Number       hexutil.Uint64 `json:"number"`
	GasLimit     hexutil.Uint64 `json:"gasLimit"`
	GasUsed      hexutil.Uint64 `json:"gasUsed"`
	BaseFee      *hexutil.Big   `json:"baseFeePerGas"`
	Transactions []common.Hash  `json:"transactions"`
}

// evmOnlyReceiptSummary is the part of a receipt that the RPC query checks
// compare.
type evmOnlyReceiptSummary struct {
	BlockHash        common.Hash       `json:"blockHash"`
	BlockNumber      hexutil.Uint64    `json:"blockNumber"`
	ContractAddress  *common.Address   `json:"contractAddress"`
	GasUsed          hexutil.Uint64    `json:"gasUsed"`
	Logs             []json.RawMessage `json:"logs"`
	Status           hexutil.Uint64    `json:"status"`
	TransactionHash  common.Hash       `json:"transactionHash"`
	TransactionIndex hexutil.Uint64    `json:"transactionIndex"`
}

// evmOnlyCall calls method on node nodeIndex and returns its raw JSON result.
func evmOnlyCall(t *testing.T, ctx context.Context, client *ethrpc.Client, nodeIndex int, method string, args ...any) json.RawMessage {
	t.Helper()
	var result json.RawMessage
	if err := client.CallContext(ctx, &result, method, args...); err != nil {
		t.Fatalf("node %d %s: %v", nodeIndex, method, err)
	}
	return result
}

// decodeEVMOnlyResult decodes method's raw result from node nodeIndex into v.
func decodeEVMOnlyResult(t *testing.T, nodeIndex int, method string, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("node %d %s: decode %s: %v", nodeIndex, method, raw, err)
	}
}

// requireSameJSON fails unless a and b encode the same JSON value.
func requireSameJSON(t *testing.T, what string, a, b json.RawMessage) {
	t.Helper()
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		t.Fatalf("%s: decode %s: %v", what, a, err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		t.Fatalf("%s: decode %s: %v", what, b, err)
	}
	if !reflect.DeepEqual(av, bv) {
		t.Fatalf("%s differ:\n%s\n%s", what, a, b)
	}
}

// waitForEVMOnlyResult polls method on every node until it answers non-null,
// returning node 0's answer.
func waitForEVMOnlyResult(t *testing.T, ctx context.Context, clients []*ethrpc.Client, method string, args ...any) json.RawMessage {
	t.Helper()
	var first json.RawMessage
	for nodeIndex, client := range clients {
		raw := waitForEVMOnlyNodeResult(t, ctx, client, nodeIndex, method, args...)
		if nodeIndex == 0 {
			first = raw
		}
	}
	return first
}

// waitForEVMOnlyNodeResult polls method on node nodeIndex until it answers
// non-null, and returns that answer.
func waitForEVMOnlyNodeResult(t *testing.T, ctx context.Context, client *ethrpc.Client, nodeIndex int, method string, args ...any) json.RawMessage {
	t.Helper()
	for ctx.Err() == nil {
		raw := evmOnlyCall(t, ctx, client, nodeIndex, method, args...)
		if string(raw) != "null" {
			return raw
		}
		time.Sleep(evmOnlyRPCPoll)
	}
	t.Fatalf("node %d %s%v stayed null: %v", nodeIndex, method, args, ctx.Err())
	return nil
}

// assertEVMOnlyBlockQueries checks every block-scoped method against the block
// that executed raw, on every node: the block lists raw at its receipt's index,
// lookups by number, by hash, and by index agree with each other and with
// eth_getTransactionByHash and eth_getTransactionReceipt, the block's receipts
// account for its gasUsed, eth_feeHistory reports that same block, and every
// node returns the identical block and receipts.
func assertEVMOnlyBlockQueries(t *testing.T, ctx context.Context, clients []*ethrpc.Client, raw []byte) {
	t.Helper()
	tx := new(ethtypes.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		t.Fatalf("decode EVM-only transaction: %v", err)
	}
	txHash := tx.Hash()
	sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(clusterEVMChainID)), tx)
	if err != nil {
		t.Fatalf("recover EVM-only sender: %v", err)
	}
	var receipt evmOnlyReceiptSummary
	decodeEVMOnlyResult(t, 0, "eth_getTransactionReceipt", evmOnlyCall(t, ctx, clients[0], 0, "eth_getTransactionReceipt", txHash), &receipt)
	height, blockHash, index := receipt.BlockNumber, receipt.BlockHash, int(receipt.TransactionIndex)
	// A block's receipts, and the gasUsed derived from them, are served once
	// they are indexed, which can trail the receipt lookup by hash.
	waitForEVMOnlyResult(t, ctx, clients, "eth_getBlockReceipts", height)
	gasPrice := evmOnlyTransferConfig(1).GasPrice

	var firstBlock, firstReceipts json.RawMessage
	for nodeIndex, client := range clients {
		call := func(method string, args ...any) json.RawMessage {
			return evmOnlyCall(t, ctx, client, nodeIndex, method, args...)
		}

		hashOnly := call("eth_getBlockByNumber", height, false)
		var block evmOnlyBlockSummary
		decodeEVMOnlyResult(t, nodeIndex, "eth_getBlockByNumber", hashOnly, &block)
		if block.Hash != blockHash || block.Number != height {
			t.Fatalf("node %d block %d has hash %s number %d, want %s %d", nodeIndex, height, block.Hash, block.Number, blockHash, height)
		}
		if index >= len(block.Transactions) || block.Transactions[index] != txHash {
			t.Fatalf("node %d block %d does not list %s at receipt index %d: %v", nodeIndex, height, txHash, index, block.Transactions)
		}
		requireSameJSON(t, fmt.Sprintf("node %d eth_getBlockByNumber and eth_getBlockByHash", nodeIndex),
			hashOnly, call("eth_getBlockByHash", blockHash, false))

		full := call("eth_getBlockByNumber", height, true)
		requireSameJSON(t, fmt.Sprintf("node %d full eth_getBlockByNumber and eth_getBlockByHash", nodeIndex),
			full, call("eth_getBlockByHash", blockHash, true))
		var fullTxs struct {
			Transactions []json.RawMessage `json:"transactions"`
		}
		decodeEVMOnlyResult(t, nodeIndex, "eth_getBlockByNumber", full, &fullTxs)
		if len(fullTxs.Transactions) != len(block.Transactions) {
			t.Fatalf("node %d block %d lists %d full transactions and %d hashes", nodeIndex, height, len(fullTxs.Transactions), len(block.Transactions))
		}
		for i, rawTx := range fullTxs.Transactions {
			var fullTx struct {
				Hash common.Hash `json:"hash"`
			}
			decodeEVMOnlyResult(t, nodeIndex, "eth_getBlockByNumber", rawTx, &fullTx)
			if fullTx.Hash != block.Transactions[i] {
				t.Fatalf("node %d block %d full transaction %d is %s, hash list has %s", nodeIndex, height, i, fullTx.Hash, block.Transactions[i])
			}
		}

		byHash := call("eth_getTransactionByHash", txHash)
		var located struct {
			BlockHash        common.Hash    `json:"blockHash"`
			BlockNumber      hexutil.Uint64 `json:"blockNumber"`
			From             common.Address `json:"from"`
			Hash             common.Hash    `json:"hash"`
			TransactionIndex hexutil.Uint64 `json:"transactionIndex"`
		}
		decodeEVMOnlyResult(t, nodeIndex, "eth_getTransactionByHash", byHash, &located)
		if located.Hash != txHash || located.From != sender || located.BlockHash != blockHash ||
			located.BlockNumber != height || int(located.TransactionIndex) != index {
			t.Fatalf("node %d eth_getTransactionByHash(%s) = %s, want block %s/%d index %d from %s",
				nodeIndex, txHash, byHash, blockHash, height, index, sender)
		}
		requireSameJSON(t, fmt.Sprintf("node %d full block transaction and eth_getTransactionByHash", nodeIndex),
			fullTxs.Transactions[index], byHash)
		requireSameJSON(t, fmt.Sprintf("node %d eth_getTransactionByBlockNumberAndIndex and eth_getTransactionByHash", nodeIndex),
			call("eth_getTransactionByBlockNumberAndIndex", height, hexutil.Uint(index)), byHash)
		requireSameJSON(t, fmt.Sprintf("node %d eth_getTransactionByBlockHashAndIndex and eth_getTransactionByHash", nodeIndex),
			call("eth_getTransactionByBlockHashAndIndex", blockHash, hexutil.Uint(index)), byHash)
		if past := call("eth_getTransactionByBlockNumberAndIndex", height, hexutil.Uint(len(block.Transactions))); string(past) != "null" {
			t.Fatalf("node %d returned %s for the index past block %d's last transaction, want null", nodeIndex, past, height)
		}

		for _, count := range []struct {
			method string
			block  any
		}{
			{"eth_getBlockTransactionCountByNumber", height},
			{"eth_getBlockTransactionCountByHash", blockHash},
		} {
			var got hexutil.Uint
			decodeEVMOnlyResult(t, nodeIndex, count.method, call(count.method, count.block), &got)
			if int(got) != len(block.Transactions) {
				t.Fatalf("node %d %s(%v) = %d, block lists %d transactions", nodeIndex, count.method, count.block, got, len(block.Transactions))
			}
		}

		receiptsRaw := call("eth_getBlockReceipts", height)
		requireSameJSON(t, fmt.Sprintf("node %d eth_getBlockReceipts by number and by hash", nodeIndex),
			receiptsRaw, call("eth_getBlockReceipts", blockHash))
		var receipts []evmOnlyReceiptSummary
		var receiptsJSON []json.RawMessage
		decodeEVMOnlyResult(t, nodeIndex, "eth_getBlockReceipts", receiptsRaw, &receipts)
		decodeEVMOnlyResult(t, nodeIndex, "eth_getBlockReceipts", receiptsRaw, &receiptsJSON)
		var gasUsed uint64
		previous, found := -1, false
		for i, r := range receipts {
			ri := int(r.TransactionIndex)
			if r.BlockHash != blockHash || r.BlockNumber != height || ri <= previous || ri >= len(block.Transactions) ||
				block.Transactions[ri] != r.TransactionHash {
				t.Fatalf("node %d block %d receipt %d (%s at index %d) does not match the block's transaction list", nodeIndex, height, i, r.TransactionHash, ri)
			}
			if r.Status != hexutil.Uint64(ethtypes.ReceiptStatusSuccessful) || r.GasUsed != evmOnlyTransferGas {
				t.Fatalf("node %d block %d receipt for %s has status %d gasUsed %d, want a successful transfer", nodeIndex, height, r.TransactionHash, r.Status, r.GasUsed)
			}
			previous = ri
			gasUsed += uint64(r.GasUsed)
			if r.TransactionHash == txHash {
				found = true
				requireSameJSON(t, fmt.Sprintf("node %d eth_getBlockReceipts entry and eth_getTransactionReceipt", nodeIndex),
					receiptsJSON[i], call("eth_getTransactionReceipt", txHash))
			}
		}
		if !found {
			t.Fatalf("node %d eth_getBlockReceipts(%d) omits %s", nodeIndex, height, txHash)
		}
		if uint64(block.GasUsed) != gasUsed {
			t.Fatalf("node %d block %d reports gasUsed %d, its receipts sum to %d", nodeIndex, height, block.GasUsed, gasUsed)
		}

		// EIP-7708: each value transfer logs one Transfer from the system address.
		var logs []struct {
			Address         common.Address `json:"address"`
			Topics          []common.Hash  `json:"topics"`
			TransactionHash common.Hash    `json:"transactionHash"`
		}
		logsRaw := call("eth_getLogs", map[string]any{"fromBlock": height, "toBlock": height})
		decodeEVMOnlyResult(t, nodeIndex, "eth_getLogs", logsRaw, &logs)
		if len(logs) != len(block.Transactions) {
			t.Fatalf("node %d eth_getLogs over transfer block %d returned %d logs, want one per transaction (%d)", nodeIndex, height, len(logs), len(block.Transactions))
		}
		for i, l := range logs {
			if l.Address != params.SystemAddress || len(l.Topics) != 3 || l.Topics[0] != params.EthTransferLogEvent || l.TransactionHash != block.Transactions[i] {
				t.Fatalf("node %d eth_getLogs over transfer block %d log %d = %+v, want the EIP-7708 transfer log of %s", nodeIndex, height, i, l, block.Transactions[i])
			}
		}

		var history struct {
			OldestBlock  hexutil.Uint64   `json:"oldestBlock"`
			BaseFee      []*hexutil.Big   `json:"baseFeePerGas"`
			GasUsedRatio []float64        `json:"gasUsedRatio"`
			Reward       [][]*hexutil.Big `json:"reward"`
		}
		decodeEVMOnlyResult(t, nodeIndex, "eth_feeHistory", call("eth_feeHistory", hexutil.Uint64(1), height, []float64{50}), &history)
		// gasUsedRatio is truncated to four decimal places, and zero without a gas limit.
		wantRatio := 0.0
		if block.GasLimit > 0 {
			wantRatio = float64(uint64(block.GasUsed)*10000/uint64(block.GasLimit)) / 10000
		}
		if history.OldestBlock != height || len(history.GasUsedRatio) != 1 || history.GasUsedRatio[0] != wantRatio {
			t.Fatalf("node %d eth_feeHistory(1, %d) = oldest %d ratios %v, want oldest %d ratio %v", nodeIndex, height, history.OldestBlock, history.GasUsedRatio, height, wantRatio)
		}
		// Every transfer in the block paid gasPrice: the block's base fee, as its header reports it,
		// plus the reward. baseFeePerGas also carries the next block's base fee.
		if len(history.BaseFee) != 2 || len(history.Reward) != 1 || len(history.Reward[0]) != 1 ||
			block.BaseFee == nil || history.BaseFee[0].ToInt().Cmp(block.BaseFee.ToInt()) != 0 || history.BaseFee[1].ToInt().Sign() <= 0 ||
			new(big.Int).Add(history.BaseFee[0].ToInt(), history.Reward[0][0].ToInt()).Cmp(gasPrice) != 0 {
			t.Fatalf("node %d eth_feeHistory(1, %d) base fees %v rewards %v, want the block's base fee %v and a reward adding up to %s",
				nodeIndex, height, history.BaseFee, history.Reward, block.BaseFee, gasPrice)
		}

		if nodeIndex == 0 {
			firstBlock, firstReceipts = full, receiptsRaw
			continue
		}
		requireSameJSON(t, fmt.Sprintf("block %d on node 0 and node %d", height, nodeIndex), firstBlock, full)
		requireSameJSON(t, fmt.Sprintf("block %d receipts on node 0 and node %d", height, nodeIndex), firstReceipts, receiptsRaw)
	}
}

// assertEVMOnlyNodeInfo checks the node-level methods on every node: the
// network version is the chain ID, the node has Giga peers, eth_syncing is
// false or reports a head below the highest block, the
// suggested gas price clears the next block's base fee, and the suggested tip
// is positive.
func assertEVMOnlyNodeInfo(t *testing.T, ctx context.Context, clients []*ethrpc.Client) {
	t.Helper()
	wantVersion := strconv.FormatUint(clusterEVMChainID, 10)
	for nodeIndex, client := range clients {
		var version string
		decodeEVMOnlyResult(t, nodeIndex, "net_version", evmOnlyCall(t, ctx, client, nodeIndex, "net_version"), &version)
		if version != wantVersion {
			t.Fatalf("node %d net_version = %q, want %q", nodeIndex, version, wantVersion)
		}

		var peers hexutil.Uint
		decodeEVMOnlyResult(t, nodeIndex, "net_peerCount", evmOnlyCall(t, ctx, client, nodeIndex, "net_peerCount"), &peers)
		if peers == 0 {
			t.Fatalf("node %d net_peerCount = 0, want the Giga peers it exchanges blocks with", nodeIndex)
		}

		// A node usually trails the highest finalized block it holds while it executes and indexes it.
		if syncing := evmOnlyCall(t, ctx, client, nodeIndex, "eth_syncing"); string(syncing) != "false" {
			var progress struct{ CurrentBlock, HighestBlock hexutil.Uint64 }
			decodeEVMOnlyResult(t, nodeIndex, "eth_syncing", syncing, &progress)
			if progress.CurrentBlock >= progress.HighestBlock {
				t.Fatalf("node %d eth_syncing = %s, want false or a current block below the highest", nodeIndex, syncing)
			}
		}

		var history struct {
			BaseFee []*hexutil.Big `json:"baseFeePerGas"`
		}
		decodeEVMOnlyResult(t, nodeIndex, "eth_feeHistory",
			evmOnlyCall(t, ctx, client, nodeIndex, "eth_feeHistory", hexutil.Uint64(1), "latest", []float64{}), &history)
		if len(history.BaseFee) != 2 {
			t.Fatalf("node %d eth_feeHistory(1, latest) base fees %v, want the latest and next block's", nodeIndex, history.BaseFee)
		}
		nextBaseFee := history.BaseFee[1].ToInt()
		var suggested hexutil.Big
		decodeEVMOnlyResult(t, nodeIndex, "eth_gasPrice", evmOnlyCall(t, ctx, client, nodeIndex, "eth_gasPrice"), &suggested)
		if suggested.ToInt().Cmp(nextBaseFee) < 0 {
			t.Fatalf("node %d eth_gasPrice = %s, below the next block's base fee %s", nodeIndex, suggested.ToInt(), nextBaseFee)
		}
		var tip hexutil.Big
		decodeEVMOnlyResult(t, nodeIndex, "eth_maxPriorityFeePerGas", evmOnlyCall(t, ctx, client, nodeIndex, "eth_maxPriorityFeePerGas"), &tip)
		if tip.ToInt().Sign() <= 0 {
			t.Fatalf("node %d eth_maxPriorityFeePerGas = %s, want a positive tip", nodeIndex, tip.ToInt())
		}
	}
}

// assertEVMOnlyContractQueries deploys evmOnlyContractInitCode and checks the
// state and log methods against what its constructor did, on every node: the
// deployed code, the stored slot, a call that reads it back, gas estimates
// that cover the deploy and the call, and the constructor's log through both
// the receipt and eth_getLogs.
func assertEVMOnlyContractQueries(t *testing.T, ctx context.Context, clients []*ethrpc.Client) (common.Address, evmOnlyReceiptSummary) {
	t.Helper()
	key, err := scenarios.DeterministicPrivateKey(evmOnlyContractDeployerAccount)
	if err != nil {
		t.Fatalf("derive contract deployer key: %v", err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	var nonce hexutil.Uint64
	decodeEVMOnlyResult(t, 0, "eth_getTransactionCount",
		evmOnlyCall(t, ctx, clients[0], 0, "eth_getTransactionCount", sender, "latest"), &nonce)
	contract := crypto.CreateAddress(sender, uint64(nonce))

	var deployEstimate hexutil.Uint64
	decodeEVMOnlyResult(t, 0, "eth_estimateGas", evmOnlyCall(t, ctx, clients[0], 0, "eth_estimateGas",
		map[string]any{"from": sender, "data": hexutil.Bytes(evmOnlyContractInitCode)}), &deployEstimate)
	if deployEstimate <= 53_000 || deployEstimate > evmOnlyContractGasLimit {
		t.Fatalf("eth_estimateGas for the contract deploy = %d, want above the 53000 creation floor and at most %d", deployEstimate, evmOnlyContractGasLimit)
	}

	signed, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    uint64(nonce),
		GasPrice: evmOnlyTransferConfig(1).GasPrice,
		Gas:      evmOnlyContractGasLimit,
		Data:     evmOnlyContractInitCode,
	}), ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(clusterEVMChainID)), key)
	if err != nil {
		t.Fatalf("sign contract deploy: %v", err)
	}
	raw, err := signed.MarshalBinary()
	if err != nil {
		t.Fatalf("encode contract deploy: %v", err)
	}
	var sent common.Hash
	if err := clients[0].CallContext(ctx, &sent, "eth_sendRawTransaction", hexutil.Bytes(raw)); err != nil {
		t.Fatalf("send contract deploy: %v", err)
	}
	if sent != signed.Hash() {
		t.Fatalf("send contract deploy: hash %s, want %s", sent, signed.Hash())
	}

	receiptRaw := waitForEVMOnlyResult(t, ctx, clients, "eth_getTransactionReceipt", signed.Hash())
	var receipt evmOnlyReceiptSummary
	decodeEVMOnlyResult(t, 0, "eth_getTransactionReceipt", receiptRaw, &receipt)
	if receipt.Status != hexutil.Uint64(ethtypes.ReceiptStatusSuccessful) || receipt.ContractAddress == nil ||
		*receipt.ContractAddress != contract || uint64(receipt.GasUsed) > uint64(deployEstimate) || len(receipt.Logs) != 1 {
		t.Fatalf("contract deploy receipt %s, want a successful deploy of %s using at most the %d estimate with one log", receiptRaw, contract, deployEstimate)
	}
	var log struct {
		Address         common.Address `json:"address"`
		Topics          []common.Hash  `json:"topics"`
		Data            hexutil.Bytes  `json:"data"`
		BlockHash       common.Hash    `json:"blockHash"`
		TransactionHash common.Hash    `json:"transactionHash"`
	}
	decodeEVMOnlyResult(t, 0, "eth_getTransactionReceipt", receipt.Logs[0], &log)
	if log.Address != contract || len(log.Topics) != 1 || log.Topics[0] != evmOnlyContractLogTopic ||
		len(log.Data) != 0 || log.BlockHash != receipt.BlockHash || log.TransactionHash != signed.Hash() {
		t.Fatalf("contract deploy log %s, want the constructor's log from %s", receipt.Logs[0], contract)
	}
	wantLogs, err := json.Marshal(receipt.Logs)
	if err != nil {
		t.Fatalf("encode contract deploy logs: %v", err)
	}
	waitForEVMOnlyResult(t, ctx, clients, "eth_getBlockReceipts", receipt.BlockNumber)

	for nodeIndex, client := range clients {
		call := func(method string, args ...any) json.RawMessage {
			return evmOnlyCall(t, ctx, client, nodeIndex, method, args...)
		}
		requireSameJSON(t, fmt.Sprintf("contract deploy receipt on node 0 and node %d", nodeIndex),
			receiptRaw, call("eth_getTransactionReceipt", signed.Hash()))

		var code hexutil.Bytes
		decodeEVMOnlyResult(t, nodeIndex, "eth_getCode", call("eth_getCode", contract, "latest"), &code)
		if !bytes.Equal(code, evmOnlyContractRuntime) {
			t.Fatalf("node %d eth_getCode(%s) = %s, want %s", nodeIndex, contract, code, hexutil.Bytes(evmOnlyContractRuntime))
		}
		decodeEVMOnlyResult(t, nodeIndex, "eth_getCode", call("eth_getCode", sender, "latest"), &code)
		if len(code) != 0 {
			t.Fatalf("node %d eth_getCode(%s) = %s for an account without code, want 0x", nodeIndex, sender, code)
		}

		for _, slot := range []struct {
			key  string
			want common.Hash
		}{
			{"0x0", evmOnlyContractSlotValue},
			{"0x1", common.Hash{}},
		} {
			var value hexutil.Bytes
			decodeEVMOnlyResult(t, nodeIndex, "eth_getStorageAt", call("eth_getStorageAt", contract, slot.key, "latest"), &value)
			if !bytes.Equal(value, slot.want[:]) {
				t.Fatalf("node %d eth_getStorageAt(%s, %s) = %s, want %s", nodeIndex, contract, slot.key, value, slot.want)
			}
		}

		var result hexutil.Bytes
		decodeEVMOnlyResult(t, nodeIndex, "eth_call", call("eth_call", map[string]any{"to": contract}, "latest"), &result)
		if !bytes.Equal(result, evmOnlyContractSlotValue[:]) {
			t.Fatalf("node %d eth_call(%s) = %s, want slot 0's %s", nodeIndex, contract, result, evmOnlyContractSlotValue)
		}

		var transferEstimate, callEstimate hexutil.Uint64
		decodeEVMOnlyResult(t, nodeIndex, "eth_estimateGas", call("eth_estimateGas",
			map[string]any{"from": sender, "to": common.Address{0x01}, "value": (*hexutil.Big)(big.NewInt(1))}), &transferEstimate)
		if transferEstimate != evmOnlyTransferGas {
			t.Fatalf("node %d eth_estimateGas for a transfer = %d, want %d", nodeIndex, transferEstimate, evmOnlyTransferGas)
		}
		decodeEVMOnlyResult(t, nodeIndex, "eth_estimateGas", call("eth_estimateGas",
			map[string]any{"from": sender, "to": contract}), &callEstimate)
		if callEstimate <= evmOnlyTransferGas {
			t.Fatalf("node %d eth_estimateGas for a call reading storage = %d, want more than %d", nodeIndex, callEstimate, evmOnlyTransferGas)
		}

		requireSameJSON(t, fmt.Sprintf("node %d eth_getLogs over the deploy block and the deploy receipt's logs", nodeIndex),
			call("eth_getLogs", map[string]any{"fromBlock": receipt.BlockNumber, "toBlock": receipt.BlockNumber}), wantLogs)
		requireSameJSON(t, fmt.Sprintf("node %d eth_getLogs by block hash and the deploy receipt's logs", nodeIndex),
			call("eth_getLogs", map[string]any{"blockHash": receipt.BlockHash, "address": contract}), wantLogs)
		var unmatched []json.RawMessage
		decodeEVMOnlyResult(t, nodeIndex, "eth_getLogs", call("eth_getLogs", map[string]any{
			"blockHash": receipt.BlockHash, "topics": []common.Hash{common.BigToHash(big.NewInt(2))},
		}), &unmatched)
		if len(unmatched) != 0 {
			t.Fatalf("node %d eth_getLogs with a topic no log carries returned %d logs", nodeIndex, len(unmatched))
		}
	}
	return contract, receipt
}

// evmOnlyTraceFrame is the part of a callTracer frame the trace checks compare.
type evmOnlyTraceFrame struct {
	Type    string         `json:"type"`
	To      common.Address `json:"to"`
	GasUsed hexutil.Uint64 `json:"gasUsed"`
	Output  hexutil.Bytes  `json:"output"`
	Error   string         `json:"error"`
	Logs    []struct {
		Address common.Address `json:"address"`
		Topics  []common.Hash  `json:"topics"`
	} `json:"logs"`
}

// evmOnlyBlockTrace is one transaction's entry in a debug_traceBlockBy* result.
type evmOnlyBlockTrace struct {
	TxHash common.Hash     `json:"txHash"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

// assertEVMOnlyTraces traces the contract deploy, its block, and a call to the contract. Tracing a
// past transaction replays the state history only the fullnode keeps, so the deploy and its block are
// traced there, and a validator refuses to trace the deploy. The replayed deploy must use the gas its
// receipt records, emit its log, and leave the contract's code and slot; the call is traced on every
// node and must read the slot the deploy stored.
func assertEVMOnlyTraces(t *testing.T, ctx context.Context, clients []*ethrpc.Client, contract common.Address, deploy evmOnlyReceiptSummary) {
	t.Helper()
	waitForEVMReceipt(t, fullnodeContainer, deploy.TransactionHash, fullnodeReceiptTimeout)
	callTracer := map[string]any{"tracer": "callTracer", "tracerConfig": map[string]any{"withLog": true}}

	var frame evmOnlyTraceFrame
	decodeFullnodeResult(t, "debug_traceTransaction",
		fullnodeResult(t, "debug_traceTransaction", deploy.TransactionHash, callTracer), &frame)
	if frame.Type != "CREATE" || frame.To != contract || frame.GasUsed != deploy.GasUsed || frame.Error != "" ||
		!bytes.Equal(frame.Output, evmOnlyContractRuntime) || len(frame.Logs) != 1 ||
		frame.Logs[0].Address != contract || len(frame.Logs[0].Topics) != 1 || frame.Logs[0].Topics[0] != evmOnlyContractLogTopic {
		t.Fatalf("%s callTracer trace of the deploy %+v, want a CREATE of %s using its receipt's %d gas, returning the runtime and emitting its log",
			fullnodeContainer, frame, contract, deploy.GasUsed)
	}

	var structLog struct {
		Gas        uint64            `json:"gas"`
		Failed     bool              `json:"failed"`
		StructLogs []json.RawMessage `json:"structLogs"`
	}
	decodeFullnodeResult(t, "debug_traceTransaction", fullnodeResult(t, "debug_traceTransaction", deploy.TransactionHash), &structLog)
	if structLog.Failed || structLog.Gas != uint64(deploy.GasUsed) || len(structLog.StructLogs) == 0 {
		t.Fatalf("%s struct log of the deploy: failed %t, gas %d, %d steps; want a successful run of %d gas with steps",
			fullnodeContainer, structLog.Failed, structLog.Gas, len(structLog.StructLogs), deploy.GasUsed)
	}

	var byNumber []evmOnlyBlockTrace
	decodeFullnodeResult(t, "debug_traceBlockByNumber",
		fullnodeResult(t, "debug_traceBlockByNumber", deploy.BlockNumber, callTracer), &byNumber)
	var blockFrame evmOnlyTraceFrame
	decodeFullnodeResult(t, "debug_traceBlockByNumber", deployBlockTrace(t, "debug_traceBlockByNumber", byNumber, deploy.TransactionHash), &blockFrame)
	if blockFrame.Type != "CREATE" || blockFrame.To != contract || blockFrame.GasUsed != deploy.GasUsed {
		t.Fatalf("%s debug_traceBlockByNumber traced the deploy as %+v, want a CREATE of %s using %d gas", fullnodeContainer, blockFrame, contract, deploy.GasUsed)
	}

	var byHash []evmOnlyBlockTrace
	decodeFullnodeResult(t, "debug_traceBlockByHash", fullnodeResult(t, "debug_traceBlockByHash", deploy.BlockHash,
		map[string]any{"tracer": "prestateTracer", "tracerConfig": map[string]any{"diffMode": true}}), &byHash)
	var diff struct {
		Post map[common.Address]struct {
			Code    hexutil.Bytes               `json:"code"`
			Storage map[common.Hash]common.Hash `json:"storage"`
		} `json:"post"`
	}
	decodeFullnodeResult(t, "debug_traceBlockByHash", deployBlockTrace(t, "debug_traceBlockByHash", byHash, deploy.TransactionHash), &diff)
	if post := diff.Post[contract]; !bytes.Equal(post.Code, evmOnlyContractRuntime) || post.Storage[common.Hash{}] != evmOnlyContractSlotValue {
		t.Fatalf("%s debug_traceBlockByHash diff of the deploy leaves %s with code %s and slot 0 %s, want %s and %s", fullnodeContainer,
			contract, post.Code, post.Storage[common.Hash{}], hexutil.Bytes(evmOnlyContractRuntime), evmOnlyContractSlotValue)
	}

	call := map[string]any{"to": contract}
	var callFrame evmOnlyTraceFrame
	decodeFullnodeResult(t, "debug_traceCall", fullnodeResult(t, "debug_traceCall", call, "latest", callTracer), &callFrame)
	if callFrame.Type != "CALL" || callFrame.Error != "" || !bytes.Equal(callFrame.Output, evmOnlyContractSlotValue[:]) {
		t.Fatalf("%s debug_traceCall(%s) traced %+v, want a CALL returning slot 0's %s", fullnodeContainer, contract, callFrame, evmOnlyContractSlotValue)
	}
	for nodeIndex, client := range clients {
		var nodeFrame evmOnlyTraceFrame
		decodeEVMOnlyResult(t, nodeIndex, "debug_traceCall",
			evmOnlyCall(t, ctx, client, nodeIndex, "debug_traceCall", call, "latest", callTracer), &nodeFrame)
		if nodeFrame.Type != "CALL" || nodeFrame.Error != "" || !bytes.Equal(nodeFrame.Output, evmOnlyContractSlotValue[:]) {
			t.Fatalf("node %d debug_traceCall(%s) traced %+v, want a CALL returning slot 0's %s", nodeIndex, contract, nodeFrame, evmOnlyContractSlotValue)
		}
	}

	var refused json.RawMessage
	if err := clients[0].CallContext(ctx, &refused, "debug_traceTransaction", deploy.TransactionHash, callTracer); err == nil {
		t.Fatalf("node 0 traced the deploy without the state history validators do not keep: %s", refused)
	}
}

// assertEVMOnlyPastState reads the contract's code and slot, calls it, estimates a call to it alone and
// after a first call to it, and builds the call's access list on the fullnode, which keeps the state
// history, at the block before the deploy and at the deploy block named by number and by hash. Before
// the deploy the contract has no code, so the call returns nothing, costs a plain transfer and touches
// no storage. A validator, which keeps no history, refuses the call before the deploy.
func assertEVMOnlyPastState(t *testing.T, ctx context.Context, clients []*ethrpc.Client, contract common.Address, deploy evmOnlyReceiptSummary) {
	t.Helper()
	before := hexutil.Uint64(deploy.BlockNumber - 1)
	byHash := map[string]any{"blockHash": deploy.BlockHash, "requireCanonical": true}
	call := map[string]any{"to": contract}
	for _, tc := range []struct {
		name     string
		block    any
		code     []byte
		slot     common.Hash
		estimate func(hexutil.Uint64) bool
	}{
		{name: "before the deploy", block: before, estimate: func(gas hexutil.Uint64) bool { return gas == evmOnlyTransferGas }},
		{name: "the deploy block by number", block: deploy.BlockNumber, code: evmOnlyContractRuntime, slot: evmOnlyContractSlotValue,
			estimate: func(gas hexutil.Uint64) bool { return gas > evmOnlyTransferGas }},
		{name: "the deploy block by hash", block: byHash, code: evmOnlyContractRuntime, slot: evmOnlyContractSlotValue,
			estimate: func(gas hexutil.Uint64) bool { return gas > evmOnlyTransferGas }},
	} {
		var code, value, result hexutil.Bytes
		decodeFullnodeResult(t, "eth_getCode", fullnodeResult(t, "eth_getCode", contract, tc.block), &code)
		decodeFullnodeResult(t, "eth_getStorageAt", fullnodeResult(t, "eth_getStorageAt", contract, "0x0", tc.block), &value)
		decodeFullnodeResult(t, "eth_call", fullnodeResult(t, "eth_call", call, tc.block), &result)
		var estimate, afterCall hexutil.Uint64
		decodeFullnodeResult(t, "eth_estimateGas", fullnodeResult(t, "eth_estimateGas", call, tc.block), &estimate)
		// The call only reads, so running it first leaves the estimate unchanged.
		decodeFullnodeResult(t, "eth_estimateGasAfterCalls", fullnodeResult(t, "eth_estimateGasAfterCalls", call, []any{call}, tc.block), &afterCall)
		var accessList struct {
			AccessList ethtypes.AccessList `json:"accessList"`
			Error      string              `json:"error"`
		}
		decodeFullnodeResult(t, "eth_createAccessList", fullnodeResult(t, "eth_createAccessList", call, tc.block), &accessList)
		wantResult := tc.slot[:]
		wantAccessList := ethtypes.AccessList{{Address: contract, StorageKeys: []common.Hash{{}}}}
		if tc.code == nil {
			wantResult = nil
			wantAccessList = ethtypes.AccessList{}
		}
		if !bytes.Equal(code, tc.code) || common.BytesToHash(value) != tc.slot || !bytes.Equal(result, wantResult) || !tc.estimate(estimate) ||
			afterCall != estimate || !reflect.DeepEqual(accessList.AccessList, wantAccessList) || accessList.Error != "" {
			t.Fatalf("%s at %s: code %s, slot 0 %s, eth_call %s, eth_estimateGas %d, eth_estimateGasAfterCalls %d, eth_createAccessList %+v; "+
				"want code %s, slot 0 %s and access list %v",
				fullnodeContainer, tc.name, code, value, result, estimate, afterCall, accessList, hexutil.Bytes(tc.code), tc.slot, wantAccessList)
		}
	}

	var refused json.RawMessage
	if err := clients[0].CallContext(ctx, &refused, "eth_call", call, before); err == nil {
		t.Fatalf("node 0 ran eth_call at block %d without the state history validators do not keep: %s", before, refused)
	}
}

// assertEVMOnlyCallOverrides calls, estimates, and traces calls with state and block overrides. On
// every node a stateDiff replaces the contract's slot 0, and code returning NUMBER runs at an address
// without code under an overridden block number. On the fullnode, the block before the deploy runs the
// contract's code and slot from the override alone.
func assertEVMOnlyCallOverrides(t *testing.T, ctx context.Context, clients []*ethrpc.Client, contract common.Address, deploy evmOnlyReceiptSummary) {
	t.Helper()
	replaced := common.HexToHash("0x0b")
	slotDiff := map[string]any{contract.Hex(): map[string]any{"stateDiff": map[string]any{common.Hash{}.Hex(): replaced}}}
	numberCode := hexutil.Bytes{0x43, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3} // return NUMBER
	empty := common.HexToAddress("0x00000000000000000000000000000000000c0de0")
	codeAt := map[string]any{empty.Hex(): map[string]any{"code": numberCode}}
	number := big.NewInt(0x1234)
	blockOverride := map[string]any{"number": (*hexutil.Big)(number)}
	callTracer := map[string]any{"tracer": "callTracer", "stateOverrides": slotDiff}

	for nodeIndex, client := range clients {
		call := func(method string, args ...any) json.RawMessage {
			return evmOnlyCall(t, ctx, client, nodeIndex, method, args...)
		}
		var slot, numbered hexutil.Bytes
		decodeEVMOnlyResult(t, nodeIndex, "eth_call", call("eth_call", map[string]any{"to": contract}, "latest", slotDiff), &slot)
		decodeEVMOnlyResult(t, nodeIndex, "eth_call", call("eth_call", map[string]any{"to": empty}, "latest", codeAt, blockOverride), &numbered)
		var estimate hexutil.Uint64
		decodeEVMOnlyResult(t, nodeIndex, "eth_estimateGas", call("eth_estimateGas", map[string]any{"to": empty}, "latest", codeAt), &estimate)
		var frame evmOnlyTraceFrame
		decodeEVMOnlyResult(t, nodeIndex, "debug_traceCall", call("debug_traceCall", map[string]any{"to": contract}, "latest", callTracer), &frame)
		if common.BytesToHash(slot) != replaced || common.BytesToHash(numbered) != common.BigToHash(number) ||
			estimate <= evmOnlyTransferGas || common.BytesToHash(frame.Output) != replaced {
			t.Fatalf("node %d with overrides: eth_call of slot 0 %s, of NUMBER %s, eth_estimateGas %d, debug_traceCall output %s; want %s, %s, above %d, and %s",
				nodeIndex, slot, numbered, estimate, frame.Output, replaced, common.BigToHash(number), evmOnlyTransferGas, replaced)
		}
	}

	runtime := hexutil.Bytes(evmOnlyContractRuntime)
	before := hexutil.Uint64(deploy.BlockNumber - 1)
	deployed := map[string]any{contract.Hex(): map[string]any{"code": runtime, "state": map[string]any{common.Hash{}.Hex(): replaced}}}
	var result hexutil.Bytes
	decodeFullnodeResult(t, "eth_call", fullnodeResult(t, "eth_call", map[string]any{"to": contract}, before, deployed), &result)
	if common.BytesToHash(result) != replaced {
		t.Fatalf("%s eth_call at block %d with the contract overridden in = %s, want %s", fullnodeContainer, before, result, replaced)
	}
}

// fullnodeResult calls method on the fullnode until it succeeds and returns its result. The fullnode
// trails the validators, and a call waits for the state and receipts it reads to catch up.
func fullnodeResult(t *testing.T, method string, params ...any) json.RawMessage {
	t.Helper()
	deadline := time.Now().Add(fullnodeReceiptTimeout)
	for {
		response, err := evmRPCInContainer(fullnodeContainer, method, params)
		if err == nil && response.Error == nil {
			return response.Result
		}
		if !time.Now().Before(deadline) {
			if err == nil {
				err = fmt.Errorf("error %d: %s", response.Error.Code, response.Error.Message)
			}
			t.Fatalf("%s %s%v failed for %s: %v", fullnodeContainer, method, params, fullnodeReceiptTimeout, err)
		}
		time.Sleep(fullnodeReceiptPoll)
	}
}

// decodeFullnodeResult decodes method's raw result from the fullnode into v.
func decodeFullnodeResult(t *testing.T, method string, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s %s: decode %s: %v", fullnodeContainer, method, raw, err)
	}
}

// deployBlockTrace returns the deploy's result from a block trace, requiring every transaction in the
// block to have traced without error.
func deployBlockTrace(t *testing.T, method string, traces []evmOnlyBlockTrace, deploy common.Hash) json.RawMessage {
	t.Helper()
	var result json.RawMessage
	for _, trace := range traces {
		if trace.Error != "" {
			t.Fatalf("%s %s failed to trace %s: %s", fullnodeContainer, method, trace.TxHash, trace.Error)
		}
		if trace.TxHash == deploy {
			result = trace.Result
		}
	}
	if result == nil {
		t.Fatalf("%s %s traced %d transactions without the deploy %s", fullnodeContainer, method, len(traces), deploy)
	}
	return result
}

// assertEVMOnlyNewHeads subscribes to newHeads over every node's WebSocket
// listener and checks that each node pushes a head without submitting a transfer.
// The head must match the block the node serves at that height.
func assertEVMOnlyNewHeads(t *testing.T, ctx context.Context, clients []*ethrpc.Client) {
	t.Helper()
	type head struct {
		Hash   common.Hash    `json:"hash"`
		Number hexutil.Uint64 `json:"number"`
	}
	heads := make([]chan head, len(clients))
	subs := make([]*ethrpc.ClientSubscription, len(clients))
	for nodeIndex := range clients {
		ws, err := ethrpc.DialContext(ctx, fmt.Sprintf("ws://localhost:%d", 8546+2*nodeIndex))
		if err != nil {
			t.Fatalf("create node %d EVM WebSocket client: %v", nodeIndex, err)
		}
		t.Cleanup(ws.Close)
		heads[nodeIndex] = make(chan head, 16)
		subs[nodeIndex], err = ws.EthSubscribe(ctx, heads[nodeIndex], "newHeads")
		if err != nil {
			t.Fatalf("node %d eth_subscribe(newHeads): %v", nodeIndex, err)
		}
		t.Cleanup(subs[nodeIndex].Unsubscribe)
	}
	for nodeIndex, client := range clients {
		select {
		case got := <-heads[nodeIndex]:
			var block evmOnlyBlockSummary
			decodeEVMOnlyResult(t, nodeIndex, "eth_getBlockByNumber",
				evmOnlyCall(t, ctx, client, nodeIndex, "eth_getBlockByNumber", got.Number, false), &block)
			if got.Number == 0 || got.Hash != block.Hash {
				t.Fatalf("node %d pushed head %d %s, it serves block %d as %s", nodeIndex, got.Number, got.Hash, got.Number, block.Hash)
			}
		case err := <-subs[nodeIndex].Err():
			t.Fatalf("node %d newHeads subscription ended: %v", nodeIndex, err)
		case <-ctx.Done():
			t.Fatalf("node %d pushed no head: %v", nodeIndex, ctx.Err())
		}
	}
}

// assertEVMOnlySimulations checks, on every node, eth_createAccessList against
// the contract assertEVMOnlyContractQueries deployed, which reads its slot 0,
// and against a plain transfer, and that eth_estimateGasAfterCalls with a
// transfer applied first estimates the contract call as eth_estimateGas does
// and refuses more calls than the cap.
func assertEVMOnlySimulations(t *testing.T, ctx context.Context, clients []*ethrpc.Client) {
	t.Helper()
	key, err := scenarios.DeterministicPrivateKey(evmOnlyContractDeployerAccount)
	if err != nil {
		t.Fatalf("derive contract deployer key: %v", err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	contract := crypto.CreateAddress(sender, 0)
	contractCall := map[string]any{"from": sender, "to": contract}
	transfer := map[string]any{"from": sender, "to": common.Address{0x01}, "value": (*hexutil.Big)(big.NewInt(1))}
	type accessListResult struct {
		AccessList ethtypes.AccessList `json:"accessList"`
		GasUsed    hexutil.Uint64      `json:"gasUsed"`
		Error      string              `json:"error"`
	}
	for nodeIndex, client := range clients {
		var got accessListResult
		decodeEVMOnlyResult(t, nodeIndex, "eth_createAccessList", evmOnlyCall(t, ctx, client, nodeIndex, "eth_createAccessList", contractCall, "latest"), &got)
		want := ethtypes.AccessList{{Address: contract, StorageKeys: []common.Hash{{}}}}
		if !reflect.DeepEqual(got.AccessList, want) || got.GasUsed <= evmOnlyTransferGas || got.Error != "" {
			t.Fatalf("node %d eth_createAccessList for the contract call = %+v, want %v with gas above %d and no error", nodeIndex, got, want, evmOnlyTransferGas)
		}
		decodeEVMOnlyResult(t, nodeIndex, "eth_createAccessList", evmOnlyCall(t, ctx, client, nodeIndex, "eth_createAccessList", transfer), &got)
		if len(got.AccessList) != 0 || got.GasUsed != evmOnlyTransferGas || got.Error != "" {
			t.Fatalf("node %d eth_createAccessList for a transfer = %+v, want an empty list using %d gas", nodeIndex, got, evmOnlyTransferGas)
		}

		var alone, afterTransfer hexutil.Uint64
		decodeEVMOnlyResult(t, nodeIndex, "eth_estimateGas", evmOnlyCall(t, ctx, client, nodeIndex, "eth_estimateGas", contractCall), &alone)
		decodeEVMOnlyResult(t, nodeIndex, "eth_estimateGasAfterCalls",
			evmOnlyCall(t, ctx, client, nodeIndex, "eth_estimateGasAfterCalls", contractCall, []any{transfer}, "latest"), &afterTransfer)
		if afterTransfer != alone {
			t.Fatalf("node %d eth_estimateGasAfterCalls after a transfer = %d, eth_estimateGas = %d; want them equal", nodeIndex, afterTransfer, alone)
		}
		tooMany := make([]any, 101)
		for i := range tooMany {
			tooMany[i] = transfer
		}
		if err := client.CallContext(ctx, &afterTransfer, "eth_estimateGasAfterCalls", contractCall, tooMany); err == nil ||
			!strings.Contains(err.Error(), "too many calls") {
			t.Fatalf("node %d eth_estimateGasAfterCalls with %d calls = %d, %v; want the too-many-calls error", nodeIndex, len(tooMany), afterTransfer, err)
		}
	}
}

// assertEVMOnlyLogsSubscription subscribes to logs matching topics from the
// earliest block over node nodeIndex's WebSocket listener and checks that the
// first log pushed is want.
func assertEVMOnlyLogsSubscription(t *testing.T, ctx context.Context, nodeIndex int, topics [][]common.Hash, want json.RawMessage) {
	t.Helper()
	ws, err := ethrpc.DialContext(ctx, fmt.Sprintf("ws://localhost:%d", 8546+2*nodeIndex))
	if err != nil {
		t.Fatalf("create node %d EVM WebSocket client: %v", nodeIndex, err)
	}
	defer ws.Close()
	logs := make(chan json.RawMessage, 1)
	sub, err := ws.EthSubscribe(ctx, logs, "logs", map[string]any{"fromBlock": "earliest", "topics": topics})
	if err != nil {
		t.Fatalf("node %d eth_subscribe(logs): %v", nodeIndex, err)
	}
	defer sub.Unsubscribe()
	select {
	case got := <-logs:
		requireSameJSON(t, fmt.Sprintf("node %d logs subscription and the polled deploy log", nodeIndex), got, want)
	case err := <-sub.Err():
		t.Fatalf("node %d logs subscription ended: %v", nodeIndex, err)
	case <-ctx.Done():
		t.Fatalf("node %d pushed no log: %v", nodeIndex, ctx.Err())
	}
}

// assertEVMOnlyFilters installs a block filter and a log filter for the
// contract deploy's log topic from the earliest block on every node, seals a block with one
// transfer, and checks that polling the log filter finds the deploy's log once,
// that a log filter bounded to its block returns the same log from
// eth_getFilterLogs and a logs subscription pushes it, that polling the block filter returns blocks the node
// serves, that an uninstalled filter is gone, and that
// eth_newPendingTransactionFilter is unsupported as on the regular RPC.
func assertEVMOnlyFilters(t *testing.T, ctx context.Context, clients []*ethrpc.Client) {
	t.Helper()
	topics := [][]common.Hash{{evmOnlyContractLogTopic}}
	blockFilters := make([]string, len(clients))
	logFilters := make([]string, len(clients))
	for nodeIndex, client := range clients {
		decodeEVMOnlyResult(t, nodeIndex, "eth_newBlockFilter", evmOnlyCall(t, ctx, client, nodeIndex, "eth_newBlockFilter"), &blockFilters[nodeIndex])
		decodeEVMOnlyResult(t, nodeIndex, "eth_newFilter", evmOnlyCall(t, ctx, client, nodeIndex, "eth_newFilter",
			map[string]any{"fromBlock": "earliest", "topics": topics}), &logFilters[nodeIndex])
	}
	// Empty blocks are not produced, so a transfer is what seals the next block.
	sendEvmTx(t, "sei-node-0")

	for nodeIndex, client := range clients {
		// Each poll covers at most the log range cap, so the filter is polled until it reaches the deploy.
		var found []json.RawMessage
		for len(found) == 0 {
			decodeEVMOnlyResult(t, nodeIndex, "eth_getFilterChanges",
				evmOnlyCall(t, ctx, client, nodeIndex, "eth_getFilterChanges", logFilters[nodeIndex]), &found)
			if ctx.Err() != nil {
				t.Fatalf("node %d log filter never returned the deploy's log: %v", nodeIndex, ctx.Err())
			}
		}
		var again []json.RawMessage
		decodeEVMOnlyResult(t, nodeIndex, "eth_getFilterChanges",
			evmOnlyCall(t, ctx, client, nodeIndex, "eth_getFilterChanges", logFilters[nodeIndex]), &again)
		if len(found) != 1 || len(again) != 0 {
			t.Fatalf("node %d log filter for the deploy's topic returned %s then %s, want the deploy's one log once", nodeIndex, found, again)
		}
		var log struct {
			BlockNumber hexutil.Uint64 `json:"blockNumber"`
		}
		decodeEVMOnlyResult(t, nodeIndex, "eth_getFilterChanges", found[0], &log)
		var bounded string
		decodeEVMOnlyResult(t, nodeIndex, "eth_newFilter", evmOnlyCall(t, ctx, client, nodeIndex, "eth_newFilter",
			map[string]any{"fromBlock": log.BlockNumber, "toBlock": log.BlockNumber, "topics": topics}), &bounded)
		requireSameJSON(t, fmt.Sprintf("node %d eth_getFilterLogs and the polled deploy log", nodeIndex),
			evmOnlyCall(t, ctx, client, nodeIndex, "eth_getFilterLogs", bounded), json.RawMessage(fmt.Sprintf("[%s]", found[0])))
		assertEVMOnlyLogsSubscription(t, ctx, nodeIndex, topics, found[0])

		var hashes []common.Hash
		for len(hashes) == 0 {
			decodeEVMOnlyResult(t, nodeIndex, "eth_getFilterChanges",
				evmOnlyCall(t, ctx, client, nodeIndex, "eth_getFilterChanges", blockFilters[nodeIndex]), &hashes)
			select {
			case <-ctx.Done():
				t.Fatalf("node %d block filter returned no block: %v", nodeIndex, ctx.Err())
			case <-time.After(evmOnlyRPCPoll):
			}
		}
		var previous hexutil.Uint64
		for i, hash := range hashes {
			var block evmOnlyBlockSummary
			decodeEVMOnlyResult(t, nodeIndex, "eth_getBlockByHash", evmOnlyCall(t, ctx, client, nodeIndex, "eth_getBlockByHash", hash, false), &block)
			if block.Hash != hash || (i > 0 && block.Number != previous+1) {
				t.Fatalf("node %d block filter returned %s at position %d, it serves %s at height %d after %d",
					nodeIndex, hash, i, block.Hash, block.Number, previous)
			}
			previous = block.Number
		}

		for _, id := range []string{blockFilters[nodeIndex], logFilters[nodeIndex], bounded} {
			var removed bool
			decodeEVMOnlyResult(t, nodeIndex, "eth_uninstallFilter", evmOnlyCall(t, ctx, client, nodeIndex, "eth_uninstallFilter", id), &removed)
			if !removed {
				t.Fatalf("node %d eth_uninstallFilter(%s) = false for an installed filter", nodeIndex, id)
			}
			var changes json.RawMessage
			if err := client.CallContext(ctx, &changes, "eth_getFilterChanges", id); err == nil || !strings.Contains(err.Error(), "filter does not exist") {
				t.Fatalf("node %d eth_getFilterChanges(%s) after uninstall = %s, %v; want the filter-does-not-exist error", nodeIndex, id, changes, err)
			}
		}

		var pending string
		if err := client.CallContext(ctx, &pending, "eth_newPendingTransactionFilter"); err == nil ||
			!strings.Contains(err.Error(), "eth_newPendingTransactionFilter is not supported") {
			t.Fatalf("node %d eth_newPendingTransactionFilter = %q, %v; want the not-supported error", nodeIndex, pending, err)
		}
	}
}

// evmOnlyFailingDeployerAccount is past the contract deployer, so the failing
// deploy is the first transaction from its account.
const evmOnlyFailingDeployerAccount = 2_000_001

// assertEVMOnlyTransactionErrors sends a deploy whose init code is the INVALID
// opcode and checks, on every node, that eth_getVMError and
// eth_getTransactionErrorByHash report its error and report "" for the
// successful transfer succeeded, that an unknown hash is "" for
// eth_getTransactionErrorByHash and an error for eth_getVMError, and that
// web3_clientVersion answers in the Sei/<seid version>/ format.
func assertEVMOnlyTransactionErrors(t *testing.T, ctx context.Context, clients []*ethrpc.Client, succeeded []byte) {
	t.Helper()
	key, err := scenarios.DeterministicPrivateKey(evmOnlyFailingDeployerAccount)
	if err != nil {
		t.Fatalf("derive failing deployer key: %v", err)
	}
	signed, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
		GasPrice: evmOnlyTransferConfig(1).GasPrice,
		Gas:      evmOnlyContractGasLimit,
		Data:     []byte{0xfe},
	}), ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(clusterEVMChainID)), key)
	if err != nil {
		t.Fatalf("sign failing deploy: %v", err)
	}
	raw, err := signed.MarshalBinary()
	if err != nil {
		t.Fatalf("encode failing deploy: %v", err)
	}
	if err := clients[0].CallContext(ctx, nil, "eth_sendRawTransaction", hexutil.Bytes(raw)); err != nil {
		t.Fatalf("send failing deploy: %v", err)
	}
	var receipt evmOnlyReceiptSummary
	decodeEVMOnlyResult(t, 0, "eth_getTransactionReceipt",
		waitForEVMOnlyResult(t, ctx, clients, "eth_getTransactionReceipt", signed.Hash()), &receipt)
	if receipt.Status != hexutil.Uint64(ethtypes.ReceiptStatusFailed) {
		t.Fatalf("failing deploy %s has status %d, want failed", signed.Hash(), receipt.Status)
	}
	successful := new(ethtypes.Transaction)
	if err := successful.UnmarshalBinary(succeeded); err != nil {
		t.Fatalf("decode successful transfer: %v", err)
	}

	var wantVMError string
	for nodeIndex, client := range clients {
		var vmError, errorByHash string
		decodeEVMOnlyResult(t, nodeIndex, "eth_getVMError", evmOnlyCall(t, ctx, client, nodeIndex, "eth_getVMError", signed.Hash()), &vmError)
		decodeEVMOnlyResult(t, nodeIndex, "eth_getTransactionErrorByHash",
			evmOnlyCall(t, ctx, client, nodeIndex, "eth_getTransactionErrorByHash", signed.Hash()), &errorByHash)
		if nodeIndex == 0 {
			wantVMError = vmError
		}
		if vmError == "" || vmError != wantVMError || errorByHash != vmError {
			t.Fatalf("node %d failing deploy: eth_getVMError = %q, eth_getTransactionErrorByHash = %q, want node 0's non-empty %q from both",
				nodeIndex, vmError, errorByHash, wantVMError)
		}

		for _, method := range []string{"eth_getVMError", "eth_getTransactionErrorByHash"} {
			var got string
			decodeEVMOnlyResult(t, nodeIndex, method, evmOnlyCall(t, ctx, client, nodeIndex, method, successful.Hash()), &got)
			if got != "" {
				t.Fatalf("node %d %s(%s) = %q for a successful transfer, want \"\"", nodeIndex, method, successful.Hash(), got)
			}
		}

		var unknown string
		decodeEVMOnlyResult(t, nodeIndex, "eth_getTransactionErrorByHash",
			evmOnlyCall(t, ctx, client, nodeIndex, "eth_getTransactionErrorByHash", common.Hash{}), &unknown)
		if unknown != "" {
			t.Fatalf("node %d eth_getTransactionErrorByHash for an unknown hash = %q, want \"\"", nodeIndex, unknown)
		}
		if err := client.CallContext(ctx, &unknown, "eth_getVMError", common.Hash{}); err == nil || !strings.Contains(err.Error(), "receipt not found") {
			t.Fatalf("node %d eth_getVMError for an unknown hash = %q, %v; want the receipt-not-found error", nodeIndex, unknown, err)
		}

		var version string
		decodeEVMOnlyResult(t, nodeIndex, "web3_clientVersion", evmOnlyCall(t, ctx, client, nodeIndex, "web3_clientVersion"), &version)
		if !strings.HasPrefix(version, "Sei/") {
			t.Fatalf("node %d web3_clientVersion = %q, want the Sei/<seid version>/ form", nodeIndex, version)
		}
	}
}
