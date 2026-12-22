package client_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	stakingclient "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/client"
)

func TestKeyTransitionProposalHandler(t *testing.T) {
	require.Equal(t, "key-transition", stakingclient.KeyTransitionProposalHandler.CLIHandler().Name())

	rest := stakingclient.KeyTransitionProposalHandler.RESTHandler(client.Context{})
	require.Equal(t, "key_transition", rest.SubRoute)
	rec := httptest.NewRecorder()
	rest.Handler(rec, httptest.NewRequest(http.MethodPost, "/gov/proposals/key_transition", nil))
	require.Equal(t, http.StatusNotImplemented, rec.Code)
}
