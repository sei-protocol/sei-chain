package types

import (
	"fmt"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

// KeyEventLayout is the ordered attributes of a consensus key event: Indexed,
// at most three, then Data. An EVM log of the event carries Indexed as its
// topics after the event signature, and Data as its data, in the same order.
type KeyEventLayout struct {
	Indexed []string
	Data    []string
}

// Attributes returns the layout's attribute keys, Indexed then Data.
func (l KeyEventLayout) Attributes() []string {
	return append(append([]string{}, l.Indexed...), l.Data...)
}

// KeyEventLayouts are the layouts of the consensus key events, by event type.
var KeyEventLayouts = map[string]KeyEventLayout{
	EventTypeCommitConsPubKey: {
		Indexed: []string{AttributeKeyValidator, AttributeKeyConsAddress, AttributeKeyKeyType},
		Data:    []string{AttributeKeyCommitHeight, AttributeKeyConsPubKey},
	},
	EventTypeDecommitConsPubKey: {
		Indexed: []string{AttributeKeyValidator, AttributeKeyConsAddress, AttributeKeyKeyType},
		Data:    []string{AttributeKeyCommitHeight, AttributeKeyConsPubKey},
	},
	EventTypeActivateConsPubKey: {
		Indexed: []string{AttributeKeyValidator, AttributeKeyOldConsAddress, AttributeKeyNewConsAddress},
		Data: []string{AttributeKeyOldKeyType, AttributeKeyNewKeyType, AttributeKeyAutomatic,
			AttributeKeyOldConsPubKey, AttributeKeyNewConsPubKey},
	},
	EventTypeApplyConsPubKeyRotation: {
		Indexed: []string{AttributeKeyValidator, AttributeKeyOldConsAddress, AttributeKeyNewConsAddress},
	},
	EventTypeNoEligibleConsPubKey: {
		Indexed: []string{AttributeKeyValidator, AttributeKeyKeyType},
	},
	EventTypeKeyTransitionScheduled: {
		Indexed: []string{AttributeKeySwitchTime},
		Data:    []string{AttributeKeyPubKeyTypes},
	},
	EventTypeKeyTransitionApplied: {
		Indexed: []string{AttributeKeyRemovalHeight},
		Data:    []string{AttributeKeyPubKeyTypes, AttributeKeyRemovedKeyTypes},
	},
	EventTypeKeyTransitionCancelled: {
		Indexed: []string{AttributeKeyPubKeyTypes},
		Data:    []string{AttributeKeyEligibleTokens, AttributeKeyBondedTokens, AttributeKeyAllowedKeyTypes},
	},
	EventTypeKeyTransitionWithdrawn: {
		Indexed: []string{AttributeKeySwitchTime},
		Data:    []string{AttributeKeyPubKeyTypes},
	},
}

// NewKeyEvent returns the consensus key event of eventType whose attributes
// take values in the order of its layout. It panics when eventType has no
// layout or values do not match it.
func NewKeyEvent(eventType string, values ...string) sdk.Event {
	layout, ok := KeyEventLayouts[eventType]
	if !ok {
		panic(fmt.Sprintf("no layout for key event %q", eventType))
	}
	keys := layout.Attributes()
	if len(values) != len(keys) {
		panic(fmt.Sprintf("key event %q takes %d values, got %d", eventType, len(keys), len(values)))
	}
	attrs := make([]sdk.Attribute, len(keys))
	for i, key := range keys {
		attrs[i] = sdk.NewAttribute(key, values[i])
	}
	return sdk.NewEvent(eventType, attrs...)
}
