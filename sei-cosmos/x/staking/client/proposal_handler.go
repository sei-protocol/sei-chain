package client

import (
	"net/http"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	govclient "github.com/sei-protocol/sei-chain/sei-cosmos/x/gov/client"
	govrest "github.com/sei-protocol/sei-chain/sei-cosmos/x/gov/client/rest"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/client/cli"
)

// KeyTransitionProposalHandler is the key transition proposal handler.
var KeyTransitionProposalHandler = govclient.NewProposalHandler(cli.NewSubmitKeyTransitionProposalCmd, keyTransitionRESTHandler)

// keyTransitionRESTHandler answers the legacy REST route for key transition
// proposals, which are submitted only through transactions.
func keyTransitionRESTHandler(client.Context) govrest.ProposalRESTHandler {
	return govrest.ProposalRESTHandler{
		SubRoute: "key_transition",
		Handler: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "submit key transition proposals with a transaction", http.StatusNotImplemented)
		},
	}
}
