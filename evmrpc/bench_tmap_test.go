package evmrpc_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func tmapReq(armA, armB string, q, rounds int, seed int) map[string]interface{} {
	return map[string]interface{}{
		"name": "tmap", "tmap": map[string]interface{}{"armA": armA, "armB": armB, "q": q, "seed": seed},
		"rounds": rounds, "batchNs": 100000, "pinCpu": -1, "itersA": 1, "itersB": 1, "subBatches": 1, "txMode": true,
	}
}

// create vs exist: every fixture is written exactly once, the checks pass in
// both arms, the two arms of a round share their inputs and rounds differ.
func TestBenchTmapPairAndAccounting(t *testing.T) {
	for _, arms := range [][2]string{{"create", "exist"}, {"exist", "create"}, {"exist", "exist"}} {
		const q, rounds = 8, 4
		res := sendRequestGoodWithNamespace(t, "debug", "benchProgram", tmapReq(arms[0], arms[1], q, rounds, 20261222))
		require.Nil(t, res["error"], "%v", res)
		r := res["result"].(map[string]interface{})
		require.Equal(t, true, r["gateOk"], "%v", r["gateNote"])
		require.Equal(t, "", r["gateNote"])
		require.Equal(t, "tx", r["mode"])
		require.Equal(t, true, r["codeMemo"])
		rs := r["rounds"].([]interface{})
		require.Len(t, rs, rounds)
		for i, x := range rs {
			rd := x.(map[string]interface{})
			require.Greater(t, rd["nsA"].(float64), 0.0)
			require.Greater(t, rd["nsB"].(float64), 0.0)
			require.Equal(t, []string{"AB", "BA"}[i%2], rd["order"])
		}
		m := r["tmap"].(map[string]interface{})
		require.Equal(t, arms[0], m["armA"])
		require.Equal(t, arms[1], m["armB"])
		require.EqualValues(t, rounds, m["batchesA"])
		require.EqualValues(t, rounds, m["batchesB"])
		require.EqualValues(t, q*rounds, m["writtenA"])
		require.EqualValues(t, q*rounds, m["writtenB"])
		require.EqualValues(t, 0, m["exhaustedA"])
		require.EqualValues(t, 0, m["exhaustedB"])
		require.EqualValues(t, 0, m["failureCount"], "%v", m["failures"])
		require.Equal(t, "", m["rollback"])
		require.EqualValues(t, 2, m["journalLen0"]) // initial-snapshot watermark + seed write
		require.EqualValues(t, 1, m["outerMaps0"])
		require.GreaterOrEqual(t, m["journalSpare0"].(float64), 0.0) // equal in every fixture of both arms
		require.Greater(t, m["height"].(float64), 0.0)
		trs := m["rounds"].([]interface{})
		require.Len(t, trs, rounds)
		seen := map[string]bool{}
		for _, x := range trs {
			rd := x.(map[string]interface{})
			require.Equal(t, true, rd["okA"])
			require.Equal(t, true, rd["okB"])
			require.NotEqual(t, rd["target"], rd["other"])
			require.NotEqual(t, rd["key"], rd["seedSlot"])
			require.NotEqual(t, "0x0000000000000000000000000000000000000000000000000000000000000000", rd["val"])
			k := rd["target"].(string) + rd["key"].(string)
			require.False(t, seen[k], "inputs repeat across rounds")
			seen[k] = true
		}
	}
	// the same seed reproduces the same inputs; another seed does not
	in := func(seed int) string {
		res := sendRequestGoodWithNamespace(t, "debug", "benchProgram", tmapReq("create", "exist", 1, 1, seed))
		rd := res["result"].(map[string]interface{})["tmap"].(map[string]interface{})["rounds"].([]interface{})[0].(map[string]interface{})
		return rd["target"].(string) + rd["key"].(string) + rd["val"].(string)
	}
	require.Equal(t, in(7), in(7))
	require.NotEqual(t, in(7), in(8))
}

func TestBenchTmapRejects(t *testing.T) {
	bad := func(mut func(map[string]interface{})) map[string]interface{} {
		req := tmapReq("create", "exist", 4, 2, 1)
		mut(req)
		return sendRequestGoodWithNamespace(t, "debug", "benchProgram", req)
	}
	// each fixture is written once: no repeated bodies
	require.NotNil(t, bad(func(r map[string]interface{}) { r["itersA"] = 2 })["error"])
	require.NotNil(t, bad(func(r map[string]interface{}) { r["itersB"] = 0 })["error"])
	require.NotNil(t, bad(func(r map[string]interface{}) { r["subBatches"] = 2 })["error"])
	fails := func(res map[string]interface{}) {
		require.Nil(t, res["error"], "%v", res)
		r := res["result"].(map[string]interface{})
		require.Equal(t, false, r["gateOk"])
		require.Contains(t, r["gateNote"], "FAIL tmap")
		require.Empty(t, r["rounds"])
	}
	fails(bad(func(r map[string]interface{}) { r["tmap"].(map[string]interface{})["armA"] = "other" }))
	fails(bad(func(r map[string]interface{}) { r["tmap"].(map[string]interface{})["q"] = 0 }))
	fails(bad(func(r map[string]interface{}) { r["tmap"].(map[string]interface{})["q"] = 100000 }))
	fails(bad(func(r map[string]interface{}) { r["txMode"] = false }))
}
