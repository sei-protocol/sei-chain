package dynasty

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/validatorset"
)

// The validator set test vector of dynasty_spec.md, computed independently of this package.
const (
	// specValidatorSet is the serialized validator set of epoch 5 whose members are the test signers of seeds 1, 2
	// and 3, of weights 10, 20 and 30.
	specValidatorSet = "01" + "0000000000000005" + "00000003" +
		"00" + "694312c4794c6a4fda739ca7d77fc4a654d96cbd73ee27cd0a0ab5321f6d3bf4" + "000000000000001e" +
		"00" + "f25f8ba923d2406fdcaeef5f57abd67cdae3be33585ffba59d148c12aa35b51e" + "0000000000000014" +
		"00" + "f26e009336669279bd6e14130e7bf8d2c36ed0d82937e604dce2141c8562474b" + "000000000000000a"

	// specValidatorSetRowHash is the SHA-256 of the validator set row's value when it holds specValidatorSet: the
	// misc value version 0x00 followed by the set.
	specValidatorSetRowHash = "74d401732486a11962e7f6d72d2effb4a6678ada9bd1c0642af8d8c53e0529fb"

	// specValidatorSetKey is the key of the validator set row: "autobahn/next_validator_set".
	specValidatorSetKey = "6175746f6261686e2f6e6578745f76616c696461746f725f736574"
)

func TestSpecValidatorSetVector(t *testing.T) {
	set, err := validatorset.NewValidatorSet(5, []validatorset.Validator{
		validatorset.NewTestSigner(1).Validator(10),
		validatorset.NewTestSigner(2).Validator(20),
		validatorset.NewTestSigner(3).Validator(30),
	})
	require.NoError(t, err)
	require.Equal(t, specValidatorSet, hex.EncodeToString(set.Serialize()))
	require.Equal(t, uint64(60), set.TotalWeight())
	require.Equal(t, uint64(41), set.Quorum())

	rowHash := sha256.Sum256(validatorSetPayload(set))
	require.Equal(t, specValidatorSetRowHash, hex.EncodeToString(rowHash[:]))
	require.Equal(t, specValidatorSetKey, hex.EncodeToString(ValidatorSetKey()))

	decoded, err := validatorset.DeserializeValidatorSet(set.Serialize())
	require.NoError(t, err)
	require.Equal(t, set, decoded)
}
