package metrics

var (
	TxsRejectedInvalidFee    = Global.TxsRejectedAt("invalid_fee")
	TxsRejectedDuplicate     = Global.TxsRejectedAt("duplicate")
	TxsRejectedNonceConflict = Global.TxsRejectedAt("nonce_conflict")
	TxsRejectedNonceTooLow   = Global.TxsRejectedAt("nonce_too_low")
	TxsRejectedNonceGap      = Global.TxsRejectedAt("nonce_gap")
)
