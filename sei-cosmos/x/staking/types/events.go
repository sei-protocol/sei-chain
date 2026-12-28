package types

// staking module event types
const (
	EventTypeCompleteUnbonding       = "complete_unbonding"
	EventTypeCompleteRedelegation    = "complete_redelegation"
	EventTypeCreateValidator         = "create_validator"
	EventTypeEditValidator           = "edit_validator"
	EventTypeCommitConsPubKey        = "commit_cons_pubkey"
	EventTypeDecommitConsPubKey      = "decommit_cons_pubkey"
	EventTypeActivateConsPubKey      = "activate_cons_pubkey"
	EventTypeApplyConsPubKeyRotation = "apply_cons_pubkey_rotation"
	EventTypeNoEligibleConsPubKey    = "no_eligible_cons_pubkey"
	EventTypeDelegate                = "delegate"
	EventTypeUnbond                  = "unbond"
	EventTypeRedelegate              = "redelegate"

	AttributeKeyValidator         = "validator"
	AttributeKeyOldConsAddress    = "old_consensus_address"
	AttributeKeyNewConsAddress    = "new_consensus_address"
	AttributeKeyKeyType           = "key_type"
	AttributeKeyConsAddress       = "consensus_address"
	AttributeKeyConsPubKey        = "consensus_pubkey"
	AttributeKeyOldConsPubKey     = "old_consensus_pubkey"
	AttributeKeyNewConsPubKey     = "new_consensus_pubkey"
	AttributeKeyOldKeyType        = "old_key_type"
	AttributeKeyNewKeyType        = "new_key_type"
	AttributeKeyCommitHeight      = "commit_height"
	AttributeKeyAutomatic         = "automatic"
	AttributeKeyCommissionRate    = "commission_rate"
	AttributeKeyMinSelfDelegation = "min_self_delegation"
	AttributeKeySrcValidator      = "source_validator"
	AttributeKeyDstValidator      = "destination_validator"
	AttributeKeyDelegator         = "delegator"
	AttributeKeyCompletionTime    = "completion_time"
	AttributeKeyNewShares         = "new_shares"
	AttributeValueCategory        = ModuleName
)
