package evmrpc_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// captureOps logs every instance of the listed opcodes (STOP included) with
// the frame's memory length, capacity and backing array; batchDiag reports
// process-wide deltas around each timed batch; debug_benchRuntime returns the
// GC CPU classes.
func TestBenchCaptureLogAndRuntime(t *testing.T) {
	// PUSH1 a5 PUSH2 1fe0 MSTORE (grow to 8,192); PUSH1 a5 PUSH3 00ffe0 MSTORE (grow to 65,536); STOP
	code := "0x60a5611fe05260a56200ffe05200"
	arm := map[string]interface{}{"code": code, "calldata": "0x", "gas": 0}
	req := map[string]interface{}{
		"name": "growlog", "a": arm, "b": arm, "n": 1, "opGas": 0, "gate": "none",
		"rounds": 2, "itersA": 2, "itersB": 2, "pinCpu": -1, "txMode": true, "batchNs": 200000,
		"capture": true, "captureOp": 0x52, "captureOps": "0x5200", "subBatches": 1, "batchDiag": true,
	}
	res := sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	require.Nil(t, res["error"], "%v", res)
	r := res["result"].(map[string]interface{})
	require.Equal(t, true, r["gateOk"], "%v", r["gateNote"])
	rounds := r["rounds"].([]interface{})
	require.Len(t, rounds, 2)
	for _, x := range rounds {
		rd := x.(map[string]interface{})
		d := rd["diagBatchA"].(map[string]interface{})
		require.Greater(t, d["allocBytes"].(float64), 65536.0) // two executions, each allocates the 64 KiB array
		for _, when := range []string{"before", "after"} {
			log := rd["capA"].(map[string]interface{})[when].(map[string]interface{})["log"].([]interface{})
			require.Len(t, log, 3)
			m1, m2, st := log[0].(map[string]interface{}), log[1].(map[string]interface{}), log[2].(map[string]interface{})
			require.EqualValues(t, 0x52, m1["op"])
			require.EqualValues(t, 0, m1["memLen"])
			require.EqualValues(t, 0x52, m2["op"])
			require.EqualValues(t, 8192, m2["memLen"])
			require.GreaterOrEqual(t, m2["memCap"].(float64), 8192.0)
			require.EqualValues(t, 0, st["op"])
			require.EqualValues(t, 65536, st["memLen"])
			require.GreaterOrEqual(t, st["memCap"].(float64), 65536.0)
			require.NotEqual(t, m2["memBase"], st["memBase"]) // the second growth moved to a new array
			require.Equal(t, m1["memObj"], st["memObj"])      // same Memory object throughout the frame
			require.EqualValues(t, 1, st["depth"])
		}
	}
	res = sendRequestGoodWithNamespace(t, "debug", "benchRuntime")
	require.Nil(t, res["error"], "%v", res)
	rt := res["result"].(map[string]interface{})
	require.Greater(t, rt["unixNano"].(float64), 0.0)
	require.Greater(t, rt["totalAlloc"].(float64), 0.0)
	require.Greater(t, rt["allocObjects"].(float64), 0.0)
	require.GreaterOrEqual(t, rt["gcCpuSec"].(float64), rt["gcAssistSec"].(float64)+rt["gcDedicatedSec"].(float64)+rt["gcIdleSec"].(float64)-1e-6)
}
