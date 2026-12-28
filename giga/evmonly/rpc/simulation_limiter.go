package rpc

import (
	"errors"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
)

// errSimulationBusy refuses a simulation while every slot is taken.
var errSimulationBusy = errors.New("simulation rejected due to concurrency limit: " + rpcerr.MsgServerBusy)

// simulationLimiter caps the simulations running at once across eth_call, eth_estimateGas,
// eth_estimateGasAfterCalls and eth_createAccessList. Gas does not bound their wall-clock cost, so
// their number is what bounds the CPU and memory they hold. The zero value applies no limit.
type simulationLimiter struct {
	// slots holds one entry per running simulation; nil when the number is unbounded.
	slots chan struct{}
}

func newSimulationLimiter(maxConcurrent int) simulationLimiter {
	if maxConcurrent <= 0 {
		return simulationLimiter{}
	}
	return simulationLimiter{slots: make(chan struct{}, maxConcurrent)}
}

// newEstimateAfterCallsLimiter caps eth_estimateGasAfterCalls at half of maxConcurrent, and at
// least one when maxConcurrent is positive. A maxConcurrent of zero leaves it unbounded.
func newEstimateAfterCallsLimiter(maxConcurrent int) simulationLimiter {
	if maxConcurrent <= 0 {
		return simulationLimiter{}
	}
	return newSimulationLimiter(max(1, maxConcurrent/2))
}

// acquire reserves a simulation slot, refusing at once when every slot is taken. Each successful
// call must be matched by exactly one release.
func (l simulationLimiter) acquire() error {
	if l.slots == nil {
		return nil
	}
	select {
	case l.slots <- struct{}{}:
		return nil
	default:
		return rpcerr.LimitExceeded(errSimulationBusy)
	}
}

// release frees a slot acquire reserved.
func (l simulationLimiter) release() {
	if l.slots == nil {
		return
	}
	<-l.slots
}
