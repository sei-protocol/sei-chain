package evmrpc_test

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

// Two programs that differ only in sixty-four JUMPDESTs: the gate must see
// gasA − gasB == 64 × 1, and every requested round must come back.
func TestBenchProgramDiff(t *testing.T) {
	a := make([]byte, 0, 65)
	for i := 0; i < 64; i++ {
		a = append(a, 0x5b) // JUMPDEST, 1 gas
	}
	a = append(a, 0x00) // STOP
	req := map[string]interface{}{
		"name":    "jumpdest/n64",
		"a":       map[string]interface{}{"code": "0x" + hex.EncodeToString(a), "calldata": "0x", "gas": 64},
		"b":       map[string]interface{}{"code": "0x00", "calldata": "0x", "gas": 0},
		"n":       64,
		"opGas":   1,
		"gate":    "diff",
		"rounds":  4,
		"batchNs": 200000,
		"pinCpu":  -1,
	}
	res := sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	require.Nil(t, res["error"], "%v", res)
	r := res["result"].(map[string]interface{})
	require.Equal(t, true, r["gateOk"], "%v", r["gateNote"])
	require.EqualValues(t, 64, r["gasA"])
	require.EqualValues(t, 0, r["gasB"])
	require.Len(t, r["rounds"].([]interface{}), 4)
	require.Greater(t, r["itersA"].(float64), 0.0)
	require.Greater(t, r["itersB"].(float64), 0.0)
	first := r["rounds"].([]interface{})[0].(map[string]interface{})
	require.Greater(t, first["nsA"].(float64), 0.0)
	require.Greater(t, first["nsB"].(float64), 0.0)
}

// A wrong analytic gas must fail the gate, not be measured.
func TestBenchProgramGateFails(t *testing.T) {
	req := map[string]interface{}{
		"name":    "bad-gas",
		"a":       map[string]interface{}{"code": "0x5b00", "calldata": "0x", "gas": 7},
		"b":       map[string]interface{}{"code": "0x00", "calldata": "0x", "gas": 0},
		"n":       1,
		"opGas":   1,
		"gate":    "diff",
		"rounds":  2,
		"batchNs": 100000,
		"pinCpu":  -1,
	}
	res := sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	r := res["result"].(map[string]interface{})
	require.Equal(t, false, r["gateOk"])
	require.Contains(t, r["gateNote"].(string), "FAIL arm A gas")
	require.Nil(t, r["rounds"])
}

// The identity precompile: output must equal the input and RequiredGas
// must match the client's expectation (15 + 3 per word).
func TestBenchProgramPrecompile(t *testing.T) {
	in := make([]byte, 32)
	for i := range in {
		in[i] = byte(i)
	}
	req := map[string]interface{}{
		"name":       "identity/32",
		"precompile": map[string]interface{}{"addr": "0x0000000000000000000000000000000000000004", "input": "0x" + hex.EncodeToString(in), "wantOut": "0x" + hex.EncodeToString(in), "wantGas": 18},
		"n":          1,
		"opGas":      18,
		"gate":       "abs",
		"rounds":     3,
		"batchNs":    100000,
		"pinCpu":     -1,
	}
	res := sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	r := res["result"].(map[string]interface{})
	require.Equal(t, true, r["gateOk"], "%v", r["gateNote"])
	require.EqualValues(t, 18, r["gasA"])
	require.Len(t, r["rounds"].([]interface{}), 3)
}

// Timed mode: the arm stamps the timer precompile twice around 100
// JUMPDESTs and returns 7. The gate must see the return data and the
// stamped gas (128 per stamp sequence + 100 of section + a cold timer
// address, or 2500 less if the node pre-warms it) and every round's nsA/nsB
// must be the stamped interval, one call per round.
func TestBenchProgramTimed(t *testing.T) {
	const k = 100
	stamp := []byte{
		0x5a,             // GAS
		0x60, 0x20, 0x52, // PUSH1 32 MSTORE  (mem[32..64] = gas)
		0x60, 0x00, 0x60, 0x00, 0x60, 0x20, 0x60, 0x20, // retLen retOff argsLen argsOff
		0x61, 0xc1, 0x0c, // PUSH2 timer address
		0x62, 0x01, 0x86, 0xa0, // PUSH3 100000 gas
		0xfa, 0x50, // STATICCALL POP
	}
	var code []byte
	code = append(code, 0x60, 0x00, 0x60, 0x3f, 0x53) // PUSH1 0 PUSH1 63 MSTORE8: expand to 64 B outside the stamps
	code = append(code, stamp...)
	for i := 0; i < k; i++ {
		code = append(code, 0x5b)
	}
	code = append(code, stamp...)
	code = append(code, 0x60, 0x07, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3) // return 7
	want := make([]byte, 32)
	want[31] = 7
	arm := map[string]interface{}{"code": "0x" + hex.EncodeToString(code), "calldata": "0x", "gas": 0,
		"wantOut": "0x" + hex.EncodeToString(want), "wantTimedGas": 128 + 2500 + k}
	req := map[string]interface{}{
		"name":       "timed/jumpdest100",
		"a":          arm,
		"b":          arm,
		"n":          k,
		"opGas":      1,
		"gate":       "equal",
		"rounds":     4,
		"batchNs":    100000,
		"pinCpu":     -1,
		"timed":      true,
		"roundGapNs": 1e6,
	}
	res := sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	require.Nil(t, res["error"], "%v", res)
	r := res["result"].(map[string]interface{})
	require.Equal(t, true, r["gateOk"], "%v", r["gateNote"])
	require.Equal(t, r["gasA"], r["gasB"])
	tg := r["timedGasA"].(float64)
	require.Contains(t, []float64{128 + 2500 + k, 128 + k}, tg, "timed gas %v (note %v)", tg, r["gateNote"])
	require.EqualValues(t, 1, r["itersA"])
	require.EqualValues(t, 1, r["itersB"])
	require.Len(t, r["rounds"].([]interface{}), 4)
	first := r["rounds"].([]interface{})[0].(map[string]interface{})
	require.Greater(t, first["nsA"].(float64), 0.0)
	require.Greater(t, first["nsB"].(float64), 0.0)
	require.Less(t, first["nsA"].(float64), 1e7) // the stamped section, not the whole call
}

// Timed mode with a wrong expectation must fail the gate.
func TestBenchProgramTimedGateFails(t *testing.T) {
	arm := map[string]interface{}{"code": "0x00", "calldata": "0x", "gas": 0, "wantOut": "0x", "wantTimedGas": 1}
	req := map[string]interface{}{"name": "timed/bad", "a": arm, "b": arm, "n": 1, "opGas": 1, "gate": "equal",
		"rounds": 2, "batchNs": 100000, "pinCpu": -1, "timed": true}
	res := sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	r := res["result"].(map[string]interface{})
	require.Equal(t, false, r["gateOk"])
	require.Contains(t, r["gateNote"].(string), "timer stamped 0 times")
}

// ---------- state mode (bench_state.go; the SLOAD pilot) ----------

// benchStateProg assembles the pilot's program shape: PUSH32 of every key
// (reverse order, so key 0 is on top), stamp, section, stamp, STOP. The
// section is [SLOAD POP] x N for the opcode arm and [POP] x N for the
// control; the control is padded with STOP bytes to the same length.
func benchStateProg(keys [][32]byte, sload bool, prologue []byte) []byte {
	stamp := []byte{
		0x5a,             // GAS
		0x60, 0x20, 0x52, // PUSH1 32 MSTORE
		0x60, 0x00, 0x60, 0x00, 0x60, 0x20, 0x60, 0x20, // retLen retOff argsLen argsOff
		0x61, 0xc1, 0x0c, // PUSH2 timer
		0x62, 0x01, 0x86, 0xa0, // PUSH3 100000
		0xfa, 0x50, // STATICCALL POP
	}
	var code []byte
	code = append(code, 0x60, 0x00, 0x60, 0x3f, 0x53) // expand memory to 64 B
	code = append(code, prologue...)
	for i := len(keys) - 1; i >= 0; i-- {
		code = append(code, 0x7f)
		code = append(code, keys[i][:]...)
	}
	code = append(code, stamp...)
	for range keys {
		if sload {
			code = append(code, 0x54)
		}
		code = append(code, 0x50)
	}
	code = append(code, stamp...)
	code = append(code, 0x00)
	if !sload {
		for range keys {
			code = append(code, 0x00) // pad to the opcode arm's length
		}
	}
	return code
}

func TestBenchProgramState(t *testing.T) {
	const n = 4
	contract := "0x00000000000000000000000000000000c0de0002"
	var keys [][32]byte
	var keyHex []interface{}
	for i := 0; i < n; i++ {
		var k [32]byte
		k[31] = byte(0x10 + i)
		keys = append(keys, k)
		keyHex = append(keyHex, "0x"+hex.EncodeToString(k[:]))
	}
	sectionCold := n * (2100 + 2)
	sectionWarm := n * (100 + 2)
	control := n * 2
	armA := map[string]interface{}{"code": "0x" + hex.EncodeToString(benchStateProg(keys, true, nil)), "calldata": "0x", "wantOut": "0x", "wantTimedGas": 128 + 2500 + sectionCold}
	armB := map[string]interface{}{"code": "0x" + hex.EncodeToString(benchStateProg(keys, false, nil)), "calldata": "0x", "wantOut": "0x", "wantTimedGas": 128 + 2500 + control}
	// verify program: SLOAD every key into memory and return the buffer
	var vcode []byte
	vcode = append(vcode, 0x60, 0x00, 0x61, 0x00, byte(n*32+31), 0x53)
	for i := range keys {
		vcode = append(vcode, 0x7f)
		vcode = append(vcode, keys[i][:]...)
		vcode = append(vcode, 0x54, 0x60, byte(i*32), 0x52)
	}
	vcode = append(vcode, 0x60, byte(n*32), 0x60, 0x00, 0xf3)
	wantOut := make([]byte, n*32) // the address has no storage: every read is zero
	req := map[string]interface{}{
		"name": "state/cold", "a": armA, "b": armB, "n": n, "opGas": 2100, "gate": "diff",
		"rounds": 3, "batchNs": 100000, "pinCpu": -1, "timed": true,
		"contract": contract, "prepare": true, "diag": true,
		"pretouch": []interface{}{map[string]interface{}{"address": contract, "storageKeys": keyHex}},
		"verify":   map[string]interface{}{"code": "0x" + hex.EncodeToString(vcode), "calldata": "0x", "wantOut": "0x" + hex.EncodeToString(wantOut)},
	}
	res := sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	require.Nil(t, res["error"], "%v", res)
	r := res["result"].(map[string]interface{})
	require.Equal(t, true, r["gateOk"], "%v", r["gateNote"])
	require.EqualValues(t, n*2100, r["timedGasA"].(float64)-r["timedGasB"].(float64))
	require.EqualValues(t, n, r["pretouched"])
	require.Equal(t, "check", r["view"])
	require.NotNil(t, r["store"])
	v := r["verify"].(map[string]interface{})
	require.Equal(t, true, v["ok"], "%v", v)
	dA := r["diagA"].(map[string]interface{})["counts"].(map[string]interface{})
	dB := r["diagB"].(map[string]interface{})["counts"].(map[string]interface{})
	require.EqualValues(t, n, dA["getState"])
	require.EqualValues(t, n, dA["slotInAccessList"])
	require.EqualValues(t, n, dA["addSlotToAccessList"])
	require.EqualValues(t, 0, dB["getState"])
	require.Len(t, r["rounds"].([]interface{}), 3)

	// warm: the same slots through the access-list interface; the section is 100 per read
	prewarm := []interface{}{map[string]interface{}{"address": contract, "storageKeys": keyHex}}
	armA["wantTimedGas"], armA["prewarm"] = 128+2500+sectionWarm, prewarm
	armB["prewarm"] = prewarm
	req["name"], req["opGas"], req["diag"], req["pretouch"] = "state/warm", 100, true, nil
	res = sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	r = res["result"].(map[string]interface{})
	require.Equal(t, true, r["gateOk"], "%v", r["gateNote"])
	require.EqualValues(t, n*100, r["timedGasA"].(float64)-r["timedGasB"].(float64))
	dA = r["diagA"].(map[string]interface{})["counts"].(map[string]interface{})
	require.EqualValues(t, 0, dA["addSlotToAccessList"], "prewarmed slots must not be added again")

	// read after write: an SSTORE prologue (outside the stamps) in both arms;
	// the verify program must return the written values
	var pro []byte
	want := make([]byte, 0, n*32)
	for i := range keys {
		var val [32]byte
		val[0], val[31] = 0xaa, byte(i+1)
		pro = append(pro, 0x7f)
		pro = append(pro, val[:]...)
		pro = append(pro, 0x7f)
		pro = append(pro, keys[i][:]...)
		pro = append(pro, 0x55) // SSTORE
		want = append(want, val[:]...)
	}
	vcode2 := append([]byte{}, vcode[:6]...)
	vcode2 = append(vcode2, pro...)
	vcode2 = append(vcode2, vcode[6:]...)
	armA = map[string]interface{}{"code": "0x" + hex.EncodeToString(benchStateProg(keys, true, pro)), "calldata": "0x", "wantOut": "0x", "wantTimedGas": 128 + 2500 + sectionWarm}
	armB = map[string]interface{}{"code": "0x" + hex.EncodeToString(benchStateProg(keys, false, pro)), "calldata": "0x", "wantOut": "0x", "wantTimedGas": 128 + 2500 + control}
	req["name"], req["a"], req["b"], req["diag"] = "state/after-write", armA, armB, false
	req["verify"] = map[string]interface{}{"code": "0x" + hex.EncodeToString(vcode2), "calldata": "0x", "wantOut": "0x" + hex.EncodeToString(want)}
	req["verifyAfter"] = true
	res = sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	r = res["result"].(map[string]interface{})
	require.Equal(t, true, r["gateOk"], "%v", r["gateNote"])
	v = r["verify"].(map[string]interface{})
	require.Equal(t, true, v["ok"], "%v", v)

	// a wrong expectation fails verification with the first differing word
	req["verify"] = map[string]interface{}{"code": "0x" + hex.EncodeToString(vcode2), "calldata": "0x", "wantOut": "0x" + hex.EncodeToString(make([]byte, n*32))}
	req["verifyAfter"] = false
	res = sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	r = res["result"].(map[string]interface{})
	require.Equal(t, false, r["gateOk"])
	require.EqualValues(t, 0, r["verify"].(map[string]interface{})["firstMismatch"])

	// the snapshot view is reported, available or not
	req["verify"], req["view"] = nil, "snapshot"
	res = sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	if res["error"] == nil {
		r = res["result"].(map[string]interface{})
		require.Contains(t, r["view"].(string), "snapshot@")
	} else {
		require.Contains(t, res["error"].(map[string]interface{})["message"].(string), "snapshot view")
	}
}

// ---------- first-access mode (bench_access.go; the SLOAD cache-miss pilot) ----------

func TestBenchFirstAccess(t *testing.T) {
	const n = 4
	contract := "0x00000000000000000000000000000000c0de0003"
	var keyHex, valHex []interface{}
	for i := 0; i < n; i++ {
		var k, v [32]byte
		k[31] = byte(0x20 + i)
		v[0], v[31] = 0xbb, byte(i+1)
		keyHex = append(keyHex, "0x"+hex.EncodeToString(k[:]))
		valHex = append(valHex, "0x"+hex.EncodeToString(v[:]))
	}
	req := map[string]interface{}{
		"name": "access/cold", "contract": contract, "keys": keyHex,
		"runs": []interface{}{"B", "F", "B", "R", "B", "W"}, "wValues": valHex,
		"warm": false, "prepare": true, "view": "check", "traceLevel": 1, "diag": true, "pinCpu": -1,
	}
	res := sendRequestGoodWithNamespace(t, "debug", "benchFirstAccess", req)
	require.Nil(t, res["error"], "%v", res)
	r := res["result"].(map[string]interface{})
	require.Nil(t, r["gateNote"], "%v", r["gateNote"])
	require.Contains(t, r["view"].(string), "check@")
	require.NotNil(t, r["store"])
	runs := r["runs"].([]interface{})
	require.Len(t, runs, 6)
	zero := "0x" + hex.EncodeToString(make([]byte, 32))
	for i, want := range []string{"B", "F", "B", "R", "B", "W"} {
		run := runs[i].(map[string]interface{})
		require.Equal(t, want, run["run"])
		require.Nil(t, run["note"], "run %d: %v", i, run["note"])
		require.Greater(t, run["ns"].(float64), 0.0)
		counts := run["counts"].(map[string]interface{})
		switch want {
		case "B":
			require.Nil(t, run["values"])
			require.EqualValues(t, 0, counts["getState"])
			require.EqualValues(t, 128+2500+n*9, run["timedGas"], "control section")
		case "F", "R":
			require.EqualValues(t, n, counts["getState"])
			require.EqualValues(t, n, counts["addSlotToAccessList"], "protocol-cold: every slot enters the access list")
			require.EqualValues(t, 128+2500+n*(9+2100), run["timedGas"])
			vals := run["values"].([]interface{})
			require.Len(t, vals, n)
			for _, v := range vals {
				require.Equal(t, zero, v, "the address has no storage")
			}
			tr := run["trace"].(map[string]interface{})
			require.EqualValues(t, 1, tr["level"])
			require.EqualValues(t, n, tr["keysNone"].(float64)+tr["keysOne"].(float64)+tr["keysMore"].(float64))
		case "W":
			require.EqualValues(t, 2*n, counts["getState"], "SSTORE reads the old value, then the SLOAD")
			require.EqualValues(t, 128+2500+n*(9+100), run["timedGas"], "written slots are warm")
			vals := run["values"].([]interface{})
			for i, v := range vals {
				require.Equal(t, valHex[i], v)
			}
		}
	}

	// protocol-warm: the slots enter the access list through the interface, no read
	req["name"], req["warm"], req["runs"] = "access/warm", true, []interface{}{"F", "B"}
	res = sendRequestGoodWithNamespace(t, "debug", "benchFirstAccess", req)
	require.Nil(t, res["error"], "%v", res)
	r = res["result"].(map[string]interface{})
	require.Nil(t, r["gateNote"], "%v", r["gateNote"])
	f := r["runs"].([]interface{})[0].(map[string]interface{})
	require.EqualValues(t, 128+2500+n*(9+100), f["timedGas"])
	require.EqualValues(t, 0, f["counts"].(map[string]interface{})["addSlotToAccessList"])

	// a sealed view is reported, available or not
	req["view"] = "sealed"
	res = sendRequestGoodWithNamespace(t, "debug", "benchFirstAccess", req)
	if res["error"] == nil {
		require.Contains(t, res["result"].(map[string]interface{})["view"].(string), "sealed@")
	} else {
		require.Contains(t, res["error"].(map[string]interface{})["message"].(string), "sealed view")
	}

	// bad input
	req["view"], req["runs"] = "check", []interface{}{"X"}
	res = sendRequestGoodWithNamespace(t, "debug", "benchFirstAccess", req)
	require.NotNil(t, res["error"])
}

// txMode builds the deliver-transaction DBImpl variant: the response reports
// mode "tx" and an enabled code memo; the default stays the simulation variant.
func TestBenchProgramTxMode(t *testing.T) {
	const k = 16
	stamp := []byte{
		0x5a, 0x60, 0x20, 0x52,
		0x60, 0x00, 0x60, 0x00, 0x60, 0x20, 0x60, 0x20,
		0x61, 0xc1, 0x0c, 0x62, 0x01, 0x86, 0xa0, 0xfa, 0x50,
	}
	var code []byte
	code = append(code, 0x60, 0x00, 0x60, 0x3f, 0x53)
	code = append(code, stamp...)
	for i := 0; i < k; i++ {
		code = append(code, 0x5b)
	}
	code = append(code, stamp...)
	code = append(code, 0x00)
	arm := map[string]interface{}{"code": "0x" + hex.EncodeToString(code), "calldata": "0x", "gas": 0,
		"wantOut": "0x", "wantTimedGas": 128 + 2500 + k}
	for _, tx := range []bool{false, true} {
		req := map[string]interface{}{
			"name": "txmode", "a": arm, "b": arm, "n": k, "opGas": 1, "gate": "equal",
			"rounds": 2, "batchNs": 100000, "pinCpu": -1, "timed": true, "prepare": true, "txMode": tx,
		}
		res := sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
		require.Nil(t, res["error"], "%v", res)
		r := res["result"].(map[string]interface{})
		require.Equal(t, true, r["gateOk"], "%v", r["gateNote"])
		if tx {
			require.Equal(t, "tx", r["mode"])
			require.Equal(t, true, r["codeMemo"])
		} else {
			require.Equal(t, "simulation", r["mode"])
			require.Equal(t, false, r["codeMemo"])
		}
		require.NotEmpty(t, r["goVersion"])
	}
}
