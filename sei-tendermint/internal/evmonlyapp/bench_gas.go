package evmonlyapp

import (
	"fmt"
	"os"
	"strings"
)

type benchGasStep struct{ from, limit uint64 }

// benchGasSteps is benchmark-only: SEID_BENCH_GAS, "height:limit,...", sets the block gas limit from each
// height on. Every node must run the same value before the first height.
var benchGasSteps = parseBenchGas(os.Getenv("SEID_BENCH_GAS"))

func parseBenchGas(s string) []benchGasStep {
	var steps []benchGasStep
	for part := range strings.SplitSeq(s, ",") {
		if part == "" {
			continue
		}
		var step benchGasStep
		if _, err := fmt.Sscanf(part, "%d:%d", &step.from, &step.limit); err != nil {
			panic(fmt.Sprintf("SEID_BENCH_GAS: %v", err))
		}
		steps = append(steps, step)
	}
	return steps
}

// benchGasLimit returns the gas limit of block number, given the limit it would run at.
func benchGasLimit(number, limit uint64) uint64 {
	for _, step := range benchGasSteps {
		if number >= step.from {
			limit = step.limit
		}
	}
	return limit
}
