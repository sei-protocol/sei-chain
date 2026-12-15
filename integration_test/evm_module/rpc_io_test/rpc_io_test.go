// Package rpc_io_test runs ethereum/execution-apis .io/.iox tests against a local Sei EVM RPC.
// Env: SEI_EVM_IO_RUN_INTEGRATION=1 to run (set by integration script/CI). If unset, tests skip.
// SEI_EVM_RPC_URL (default http://127.0.0.1:8545). Debug: SEI_EVM_IO_DEBUG_FILES="file1.iox,file2.io".
package rpc_io_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

var evmRPCSpecResults struct{ passed, failed, skipped int }

// evmOnlyChainID is the EVM chain ID docker/localnode gives the Autobahn EVM-only chain (the
// --evm-chain-id of gen-autobahn-config), as contracts/test/lib.js detects it.
const evmOnlyChainID = 713700

// evmOnlySkips maps a fixture directory, or one fixture file, to the reason the EVM-only chain
// does not run it.
var evmOnlySkips = map[string]string{
	"debug_traceStateAccess":        "EVM-only does not serve this Sei-specific debug method (CON-466)",
	"echo_echo":                     "the echo namespace is not ported to EVM-only (CON-454)",
	"eth_accounts":                  "EVM-only holds no server-side keys (CON-454)",
	"eth_coinbase":                  "EVM-only has no fee-collector module account (CON-454)",
	"eth_getTransactionErrorByHash": "only V2 serves this transaction error method",
	"eth_getVMError":                "only V2 serves this transaction error method",
	"sei_getCosmosTx":               "EVM-only has no Cosmos transactions (CON-454)",
	"sei_legacy_deprecation":        "EVM-only serves no legacy sei_* methods to deprecate (CON-454)",
	"txpool_content":                "EVM-only keeps no local mempool to list (CON-454)",
	// The blockHash names a block from another chain: v2 returns [] for it, EVM-only returns
	// go-ethereum's "unknown block" error (CON-604).
	"eth_getLogs/filter-with-blockHash.io":            "the blockHash names a block this chain does not have (CON-604)",
	"eth_getLogs/filter-with-blockHash-and-topics.io": "the blockHash names a block this chain does not have (CON-604)",
	// v2 returns a not-supported error, EVM-only returns false or its sync progress (CON-659).
	"eth_syncing/not-supported.iox": "EVM-only reports its sync progress (CON-659)",
}

func TestEVMRPCSpec(t *testing.T) {
	if os.Getenv("SEI_EVM_IO_RUN_INTEGRATION") != "1" {
		t.Skip("EVM RPC integration tests skipped (set SEI_EVM_IO_RUN_INTEGRATION=1 to run)")
	}

	abs, err := ioTestsDir()
	if err != nil {
		t.Fatalf("resolve io tests dir: %v", err)
	}
	if _, err := os.Stat(abs); os.IsNotExist(err) {
		t.Skipf("io tests dir not found: %s", abs)
	}
	files, err := collectIOFiles(abs)
	if err != nil {
		t.Fatalf("collect .io files: %v", err)
	}
	if len(files) == 0 {
		t.Skipf("no .io files in %s", abs)
	}
	if list := os.Getenv("SEI_EVM_IO_DEBUG_FILES"); list != "" {
		allowed := make(map[string]bool)
		for _, s := range strings.Split(list, ",") {
			allowed[strings.TrimSpace(s)] = true
		}
		filtered := files[:0]
		for _, f := range files {
			if allowed[f] {
				filtered = append(filtered, f)
			}
		}
		if len(filtered) > 0 {
			files = filtered
		}
	}

	url := rpcURL()
	client := &rpcClient{URL: url}
	if !nodeReachable(client) {
		t.Fatalf("EVM RPC node not reachable at %s (integration mode requires a running node)", url)
	}

	evmOnly := isEVMOnlyChain(t, client)
	debug := os.Getenv("SEI_EVM_IO_DEBUG_FILES") != ""
	seedBlock := os.Getenv("SEI_EVM_IO_SEED_BLOCK")
	reverterAddr := os.Getenv("SEI_EVM_IO_REVERTER_ADDRESS")
	var passed, failed, skipped int

	for _, rel := range files {
		rel := rel
		t.Run(rel, func(t *testing.T) {
			defer func() {
				switch {
				case t.Skipped():
					skipped++
				case t.Failed():
					failed++
				default:
					passed++
				}
			}()

			reason, ok := evmOnlySkips[rel]
			if !ok {
				reason, ok = evmOnlySkips[strings.Split(rel, "/")[0]]
			}
			if evmOnly && ok {
				t.Skip(reason)
			}
			if debug {
				t.Logf("[DEBUG] SEI_EVM_IO_SEED_BLOCK=%q", seedBlock)
			}
			path := filepath.Join(abs, filepath.FromSlash(rel))
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read file: %v", err)
			}
			pairs, err := parseIOFile(string(content))
			if err != nil {
				t.Fatalf("parse .io: %v", err)
			}
			if len(pairs) == 0 {
				t.Skip("no request/response pairs in file")
			}
			needReverter := false
			for _, p := range pairs {
				if bytes.Contains(p.Request, []byte("__REVERTER__")) {
					needReverter = true
					break
				}
			}
			if needReverter && reverterAddr == "" {
				t.Skip("__REVERTER__ used but SEI_EVM_IO_REVERTER_ADDRESS not set (run evm_rpc_tests.sh to deploy reverter)")
			}

			bindings := make(map[string]any)
			if deployTx := os.Getenv("SEI_EVM_IO_DEPLOY_TX_HASH"); deployTx != "" {
				bindings["deployTxHash"] = deployTx
				bindings["txHash"] = deployTx
			}
			responses := make([][]byte, len(pairs))

			for i, pair := range pairs {
				placeholders := requestPlaceholders(pair.Request)
				if debug {
					t.Logf("[DEBUG] pair %d: placeholders=%v bindings=%v", i+1, placeholders, bindings)
				}
				var missing []string
				for _, name := range placeholders {
					if _, ok := bindings[name]; !ok {
						missing = append(missing, name)
					}
				}
				if len(missing) > 0 {
					t.Logf("[SKIP] pair %d needs %v; missing %v", i+1, placeholders, missing)
					t.Skipf("pair %d: missing binding ${%s}", i+1, missing[0])
				}

				req := substituteSeedTag(substituteRequest(substituteReverterTag(pair.Request, reverterAddr), bindings), seedBlock)
				if debug {
					t.Logf("[DEBUG] pair %d: request %s", i+1, req)
				}
				body, status, respHdr, err := client.call(req)
				if err != nil {
					t.Fatalf("pair %d: call: %v", i+1, err)
				}
				if status != http.StatusOK {
					t.Fatalf("pair %d: status %d body %s", i+1, status, body)
				}
				responses[i] = body
				if debug {
					logDebugResponse(t, body, i+1)
				}
				applyBindings(bindings, body, pair)
				if debug {
					t.Logf("[DEBUG] pair %d: bindings after apply: %v", i+1, bindings)
				}

				if pair.RefPair != 0 {
					refIdx := pair.RefPair - 1
					if refIdx < 0 || refIdx >= len(responses) || refIdx == i {
						t.Fatalf("pair %d: invalid ref_pair %d", i+1, pair.RefPair)
					}
					if !sameBlockResult(t, body, responses[refIdx]) {
						t.Fatalf("pair %d: ref_pair %d check failed", i+1, pair.RefPair)
					}
					assertPairBodyDirectives(t, pair, body)
					assertPairHeaderDirectives(t, pair, respHdr)
					continue
				}
				if len(pair.Expected) > 0 {
					if !specOnly(t, body, pair.Expected) {
						logActualResponse(t, body)
						t.Fatalf("pair %d: spec-only check failed", i+1)
					}
					assertPairBodyDirectives(t, pair, body)
					assertPairHeaderDirectives(t, pair, respHdr)
					continue
				}
				var m map[string]json.RawMessage
				if err := json.Unmarshal(body, &m); err != nil {
					// JSON-RPC batch responses are a top-level JSON array; require @ directives to assert them.
					var batch []json.RawMessage
					if err2 := json.Unmarshal(body, &batch); err2 == nil && len(batch) > 0 {
						if len(pair.ExpectBodyContains) == 0 && len(pair.ExpectResponseHeaders) == 0 {
							t.Fatalf("pair %d: batch response needs @ expect_body_contains or @ expect_response_header (got %d elements)", i+1, len(batch))
						}
						assertPairBodyDirectives(t, pair, body)
						assertPairHeaderDirectives(t, pair, respHdr)
						continue
					}
					t.Fatalf("pair %d: invalid JSON response: %v", i+1, err)
				}
				if _, hasResult := m["result"]; !hasResult {
					if _, hasErr := m["error"]; !hasErr {
						t.Fatalf("pair %d: response has neither result nor error", i+1)
					}
				}
				assertPairBodyDirectives(t, pair, body)
				assertPairHeaderDirectives(t, pair, respHdr)
			}
		})
	}

	if passed+failed+skipped > 0 {
		evmRPCSpecResults.passed = passed
		evmRPCSpecResults.failed = failed
		evmRPCSpecResults.skipped = skipped
	}
}

func TestEVMRPCSpecSummary(t *testing.T) {
	p, f, s := evmRPCSpecResults.passed, evmRPCSpecResults.failed, evmRPCSpecResults.skipped
	if p+f+s == 0 {
		return
	}
	rate := 0.0
	if p+f > 0 {
		rate = 100 * float64(p) / float64(p+f)
	}
	t.Logf("")
	t.Logf("========== Sei EVM RPC .io/.iox test report ==========")
	t.Logf("  Total:  %d", p+f+s)
	t.Logf("  Passed: %d", p)
	t.Logf("  Failed: %d", f)
	t.Logf("  Skipped: %d", s)
	t.Logf("  Pass rate: %.1f%%", rate)
	t.Logf("=======================================================")
}

func rpcURL() string {
	if u := os.Getenv("SEI_EVM_RPC_URL"); u != "" {
		return u
	}
	return "http://127.0.0.1:8545"
}

func nodeReachable(c *rpcClient) bool {
	body, status, _, err := c.call([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`))
	if err != nil || status != http.StatusOK {
		return false
	}
	var m map[string]any
	return json.Unmarshal(body, &m) == nil && (m["result"] != nil || m["error"] != nil)
}

// isEVMOnlyChain reports whether the node c talks to serves the Autobahn EVM-only chain.
func isEVMOnlyChain(t *testing.T, c *rpcClient) bool {
	t.Helper()
	body, status, _, err := c.call([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`))
	if err != nil || status != http.StatusOK {
		t.Fatalf("eth_chainId: status %d: %v", status, err)
	}
	var resp struct {
		Result hexutil.Uint64 `json:"result"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("eth_chainId: decode %s: %v", body, err)
	}
	return resp.Result == evmOnlyChainID
}

func logActualResponse(t *testing.T, body []byte) {
	t.Helper()
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return
	}
	if e, ok := m["error"]; ok {
		var errObj struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(e, &errObj)
		t.Logf("actual response: error code=%d message=%q", errObj.Code, errObj.Message)
		return
	}
	if r, ok := m["result"]; ok {
		s := string(r)
		if len(s) > 120 {
			s = s[:120] + "..."
		}
		t.Logf("actual response: result=%s", s)
	}
}

func logDebugResponse(t *testing.T, body []byte, pairIdx int) {
	t.Helper()
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return
	}
	if e, ok := m["error"]; ok {
		t.Logf("[DEBUG] pair %d: response error: %s", pairIdx, e)
		return
	}
	r, ok := m["result"]
	if !ok {
		return
	}
	var res any
	if json.Unmarshal(r, &res) != nil {
		return
	}
	resM, ok := res.(map[string]any)
	if !ok {
		return
	}
	if txs, ok := resM["transactions"]; ok {
		n := -1
		if arr, ok := txs.([]any); ok {
			n = len(arr)
		}
		t.Logf("[DEBUG] pair %d: result.transactions len=%d", pairIdx, n)
	}
}
