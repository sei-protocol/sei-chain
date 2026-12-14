package staking

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
)

// BondedValidator is a member of the bonded set.
type BondedValidator struct {
	Operator        common.Address
	ConsensusPubkey common.Hash // ed25519
	Power           uint64
}

// EpochValidators returns the latest epoch snapshot, the bonded set as it will be
// once the operations staged by that epoch's end take effect, in the order it
// ranks them, or none before the first snapshot. It fails when the stored set
// does not add up.
func EpochValidators(state precompiles.State) ([]BondedValidator, error) {
	return newStore(state).epochValidators()
}

// BondedValidators returns the bonded set the last EndBlock stored, in the
// order it ranks them, with each member's consensus key. It fails when the
// stored set does not add up.
func BondedValidators(state precompiles.State) ([]BondedValidator, error) {
	return bondedValidators(newStore(state))
}

// bondedValidators returns the bonded set the last EndBlock stored, with each
// member's consensus key.
func bondedValidators(s store) ([]BondedValidator, error) {
	last, err := s.lastValidators()
	if err != nil {
		return nil, err
	}
	bonded := make([]BondedValidator, len(last))
	for i, v := range last {
		pubkey := s.consensusPubkey(v.operator)
		if pubkey == (common.Hash{}) {
			return nil, fmt.Errorf("%w: %s", errUnknownValidator, v.operator)
		}
		bonded[i] = BondedValidator{Operator: v.operator, ConsensusPubkey: pubkey, Power: v.power}
	}
	return bonded, nil
}
