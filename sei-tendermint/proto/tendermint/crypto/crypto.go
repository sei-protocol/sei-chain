package crypto

// These functions export type tags for use with internal/jsontypes.

func (*PublicKey) TypeTag() string          { return "tendermint.crypto.PublicKey" }
func (*PublicKey_Ed25519) TypeTag() string  { return "tendermint.crypto.PublicKey_Ed25519" }
func (*PublicKey_MlDsa_44) TypeTag() string { return "tendermint.crypto.PublicKey_MlDsa_44" }
func (*PublicKey_MlDsa_65) TypeTag() string { return "tendermint.crypto.PublicKey_MlDsa_65" }
func (*PublicKey_MlDsa_87) TypeTag() string { return "tendermint.crypto.PublicKey_MlDsa_87" }
func (*PublicKey_SlhDsaSha2_128S) TypeTag() string {
	return "tendermint.crypto.PublicKey_SlhDsaSha2_128S"
}
