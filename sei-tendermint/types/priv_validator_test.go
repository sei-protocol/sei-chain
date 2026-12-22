package types

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
)

func TestMockPVGetPubKeys(t *testing.T) {
	pv := NewMockPV()
	keys, err := pv.GetPubKeys(t.Context())
	require.NoError(t, err)
	require.Equal(t, []crypto.PubKey{pv.PrivKey.Public()}, keys)

	_, err = NewErroringMockPV().GetPubKeys(t.Context())
	require.ErrorIs(t, err, ErroringMockPVErr)
}
