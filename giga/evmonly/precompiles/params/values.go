package params

import (
	"errors"
	"math/big"
)

var (
	decOne = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

	errInvalidValue = errors.New("invalid param value")
)

// boolValue returns b as a KindBool value.
func boolValue(b bool) *big.Int {
	if b {
		return big.NewInt(1)
	}
	return new(big.Int)
}
