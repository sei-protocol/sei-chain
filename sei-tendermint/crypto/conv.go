package crypto

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/jsontypes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	pb "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/crypto"
)

func init() {
	jsontypes.MustRegister((*pb.PublicKey)(nil))
	jsontypes.MustRegister((*pb.PublicKey_Ed25519)(nil))
	jsontypes.MustRegister((*pb.PublicKey_MlDsa_44)(nil))
	jsontypes.MustRegister((*pb.PublicKey_MlDsa_65)(nil))
	jsontypes.MustRegister((*pb.PublicKey_MlDsa_87)(nil))
	jsontypes.MustRegister((*pb.PublicKey_SlhDsaSha2_128S)(nil))
}

var PubKeyConv = utils.ProtoConv[PubKey, *pb.PublicKey]{
	Encode: func(k PubKey) *pb.PublicKey { return utils.Alloc(PubKeyToProto(k)) },
	Decode: func(x *pb.PublicKey) (PubKey, error) { return PubKeyFromProto(*x) },
}

// PubKeyToProto takes crypto.PubKey and transforms it to a protobuf Pubkey
func PubKeyToProto(k PubKey) pb.PublicKey {
	switch k.Type() {
	case KeyTypeMLDSA44:
		return pb.PublicKey{Sum: &pb.PublicKey_MlDsa_44{MlDsa_44: k.Bytes()}}
	case KeyTypeMLDSA65:
		return pb.PublicKey{Sum: &pb.PublicKey_MlDsa_65{MlDsa_65: k.Bytes()}}
	case KeyTypeMLDSA87:
		return pb.PublicKey{Sum: &pb.PublicKey_MlDsa_87{MlDsa_87: k.Bytes()}}
	case KeyTypeSLHDSASHA2128s:
		return pb.PublicKey{Sum: &pb.PublicKey_SlhDsaSha2_128S{SlhDsaSha2_128S: k.Bytes()}}
	default:
		return pb.PublicKey{Sum: &pb.PublicKey_Ed25519{Ed25519: k.Bytes()}}
	}
}

// PubKeyFromProto takes a protobuf Pubkey and transforms it to a crypto.Pubkey
func PubKeyFromProto(k pb.PublicKey) (PubKey, error) {
	switch k := k.Sum.(type) {
	case *pb.PublicKey_Ed25519:
		return PubKeyFromBytes(KeyTypeEd25519, k.Ed25519)
	case *pb.PublicKey_MlDsa_44:
		return PubKeyFromBytes(KeyTypeMLDSA44, k.MlDsa_44)
	case *pb.PublicKey_MlDsa_65:
		return PubKeyFromBytes(KeyTypeMLDSA65, k.MlDsa_65)
	case *pb.PublicKey_MlDsa_87:
		return PubKeyFromBytes(KeyTypeMLDSA87, k.MlDsa_87)
	case *pb.PublicKey_SlhDsaSha2_128S:
		return PubKeyFromBytes(KeyTypeSLHDSASHA2128s, k.SlhDsaSha2_128S)
	default:
		return PubKey{}, fmt.Errorf("fromproto: key type %v is not supported", k)
	}
}
