package types

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/jsontypes"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Verify that the event data types satisfy their shared interface.
var (
	_ EventData = EventDataBlockSyncStatus{}
	_ EventData = EventDataCompleteProposal{}
	_ EventData = EventDataNewBlock{}
	_ EventData = EventDataNewBlockHeader{}
	_ EventData = EventDataNewEvidence{}
	_ EventData = EventDataNewRound{}
	_ EventData = EventDataRoundState{}
	_ EventData = EventDataStateSyncStatus{}
	_ EventData = EventDataTx{}
	_ EventData = EventDataValidatorSetUpdates{}
	_ EventData = EventDataVote{}
	_ EventData = EventDataString("")
)

func TestQueryTxFor(t *testing.T) {
	tx := Tx("foo")
	assert.Equal(t,
		fmt.Sprintf("tm.event = 'Tx' AND tx.hash = '%X'", tx.Hash()),
		EventQueryTxFor(tx).String(),
	)
}

func TestQueryForEvent(t *testing.T) {
	assert.Equal(t,
		"tm.event = 'NewBlock'",
		QueryForEvent(EventNewBlockValue).String(),
	)
	assert.Equal(t,
		"tm.event = 'NewEvidence'",
		QueryForEvent(EventNewEvidenceValue).String(),
	)
}

func TestTryUnmarshalForEvent(t *testing.T) {
	eventData := EventDataTx{
		TxResultV2: types.TxResultV2{
			Height: 123,
		},
	}
	garbage := json.RawMessage("stuff")

	bz, err := jsontypes.Marshal(eventData)
	require.NoError(t, err)

	unmarshaled, err := TryUnmarshalEventData(json.RawMessage(bz))
	require.NoError(t, err)
	assert.Equal(t, eventData, unmarshaled)

	_, err = TryUnmarshalEventData(garbage)
	require.Error(t, err)
}

func TestEventDataNewBlockToLegacyKeepsValidatorParams(t *testing.T) {
	params := &tmproto.ValidatorParams{PubKeyTypes: []string{ABCIPubKeyTypeEd25519}, LeaderRule: 1}
	event := EventDataNewBlock{ResultFinalizeBlock: types.ResponseFinalizeBlock{
		ConsensusParamUpdates: &tmproto.ConsensusParams{Validator: params},
	}}

	legacy, ok := event.ToLegacy().(*LegacyEventDataNewBlock)
	require.True(t, ok)
	require.Equal(t, params, legacy.ResultEndBlock.ConsensusParamUpdates.Validator)
}
