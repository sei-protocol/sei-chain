package types

// EVMForkSeiAmsterdam is Sei's Amsterdam subset. It activates Osaka with it; Sei
// has no Osaka-only fork.
const EVMForkSeiAmsterdam = "sei_amsterdam"

// RecordedEVMForks are the EVM forks whose activation time a chain records in state.
var RecordedEVMForks = []string{EVMForkSeiAmsterdam}

// EVMForkActivationTimeKey is the store key of the recorded activation time of evmFork.
func EVMForkActivationTimeKey(evmFork string) []byte {
	return append(append([]byte{}, EVMForkActivationTimePrefix...), evmFork...)
}
