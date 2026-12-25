package gov

// Exported for dec_test.go in package gov_test to avoid a test import cycle
// through sei-cosmos/types -> sei-tendermint/types -> precompiles/gov.
var (
	MulDec = mulDec
	QuoDec = quoDec
)
