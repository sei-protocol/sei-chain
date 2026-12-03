package types

import (
	"strings"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestNewSigDomainRejectsBadChainIDs(t *testing.T) {
	_, err := NewSigDomain("")
	require.Error(t, err)
	_, err = NewSigDomain(strings.Repeat("x", 256))
	require.Error(t, err)
	domain, err := NewSigDomain("pacific-1")
	require.NoError(t, err)
	require.Equal(t, "pacific-1", domain.ChainID())
}
