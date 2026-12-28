package codec

import (
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	pb "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/crypto"

	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/mldsa44"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/mldsa65"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/mldsa87"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/secp256k1"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/slhdsasha2128s"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
)

// FromTmProtoPublicKey converts a TM's pb.PublicKey into our own PubKey. It
// rejects a key that is not a valid public key of its scheme.
func FromTmProtoPublicKey(protoPk pb.PublicKey) (cryptotypes.PubKey, error) {
	pk, err := fromTmProtoSum(protoPk)
	if err != nil {
		return nil, err
	}
	if _, err := crypto.PubKeyFromProto(protoPk); err != nil {
		return nil, sdkerrors.Wrap(sdkerrors.ErrInvalidPubKey, err.Error())
	}
	return pk, nil
}

func fromTmProtoSum(protoPk pb.PublicKey) (cryptotypes.PubKey, error) {
	switch protoPk := protoPk.Sum.(type) {
	case *pb.PublicKey_Ed25519:
		return &ed25519.PubKey{
			Key: protoPk.Ed25519,
		}, nil
	case *pb.PublicKey_MlDsa_44:
		return &mldsa44.PubKey{Key: protoPk.MlDsa_44}, nil
	case *pb.PublicKey_MlDsa_65:
		return &mldsa65.PubKey{Key: protoPk.MlDsa_65}, nil
	case *pb.PublicKey_MlDsa_87:
		return &mldsa87.PubKey{Key: protoPk.MlDsa_87}, nil
	case *pb.PublicKey_SlhDsaSha2_128S:
		return &slhdsasha2128s.PubKey{Key: protoPk.SlhDsaSha2_128S}, nil
	default:
		return nil, sdkerrors.Wrapf(sdkerrors.ErrInvalidType, "cannot convert %v from Tendermint public key", protoPk)
	}
}

// ToTmProtoPublicKey converts our own PubKey to TM's pb.PublicKey.
func ToTmProtoPublicKey(pk cryptotypes.PubKey) (pb.PublicKey, error) {
	switch pk := pk.(type) {
	case *ed25519.PubKey:
		return pb.PublicKey{
			Sum: &pb.PublicKey_Ed25519{
				Ed25519: pk.Key,
			},
		}, nil
	case *mldsa44.PubKey:
		return pb.PublicKey{Sum: &pb.PublicKey_MlDsa_44{MlDsa_44: pk.Key}}, nil
	case *mldsa65.PubKey:
		return pb.PublicKey{Sum: &pb.PublicKey_MlDsa_65{MlDsa_65: pk.Key}}, nil
	case *mldsa87.PubKey:
		return pb.PublicKey{Sum: &pb.PublicKey_MlDsa_87{MlDsa_87: pk.Key}}, nil
	case *slhdsasha2128s.PubKey:
		return pb.PublicKey{Sum: &pb.PublicKey_SlhDsaSha2_128S{SlhDsaSha2_128S: pk.Key}}, nil
	case *secp256k1.PubKey:
		return pb.PublicKey{}, sdkerrors.Wrapf(sdkerrors.ErrNotSupported, "secp256k1 consensus keys are not supported")
	default:
		return pb.PublicKey{}, sdkerrors.Wrapf(sdkerrors.ErrInvalidType, "cannot convert %v to Tendermint public key", pk)
	}
}

// FromTmPubKeyInterface converts TM's crypto.PubKey to our own PubKey.
func FromTmPubKeyInterface(tmPk crypto.PubKey) (cryptotypes.PubKey, error) {
	return FromTmProtoPublicKey(crypto.PubKeyToProto(tmPk))
}

// ToTmPubKeyInterface converts our own PubKey to TM's crypto.PubKey.
func ToTmPubKeyInterface(pk cryptotypes.PubKey) (crypto.PubKey, error) {
	tmProtoPk, err := ToTmProtoPublicKey(pk)
	if err != nil {
		return crypto.PubKey{}, err
	}

	return crypto.PubKeyFromProto(tmProtoPk)
}
