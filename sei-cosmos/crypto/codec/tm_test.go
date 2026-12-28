package codec_test

import (
	"reflect"
	"testing"

	"github.com/gogo/protobuf/proto"
	"github.com/stretchr/testify/require"

	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
)

// consensusKeys returns a valid SDK public key of each consensus scheme, and a
// copy whose encoding is one byte short.
func consensusKeys(t *testing.T) map[tmcrypto.KeyType][2]cryptotypes.PubKey {
	keys := map[tmcrypto.KeyType][2]cryptotypes.PubKey{}
	for _, kt := range tmcrypto.KeyTypes {
		tmPk := tmcrypto.TestPrivKey(kt, []byte("codec")).Public()
		good, err := codec.FromTmPubKeyInterface(tmPk)
		require.NoError(t, err, kt)
		bad := proto.Clone(good.(proto.Message)).(cryptotypes.PubKey)
		field := reflect.ValueOf(bad).Elem().FieldByName("Key")
		field.SetBytes(good.Bytes()[:len(good.Bytes())-1])
		keys[kt] = [2]cryptotypes.PubKey{good, bad}
	}
	return keys
}

func TestFromTmProtoPublicKeyRejectsMalformedKeys(t *testing.T) {
	for kt, k := range consensusKeys(t) {
		good, bad := k[0], k[1]
		p, err := codec.ToTmProtoPublicKey(good)
		require.NoError(t, err, kt)
		_, err = codec.FromTmProtoPublicKey(p)
		require.NoError(t, err, kt)

		p, err = codec.ToTmProtoPublicKey(bad)
		require.NoError(t, err, kt)
		_, err = codec.FromTmProtoPublicKey(p)
		require.ErrorIs(t, err, sdkerrors.ErrInvalidPubKey, kt)
	}
}

func TestUnpackAnyRejectsMalformedConsensusKeys(t *testing.T) {
	registry := codectypes.NewInterfaceRegistry()
	codec.RegisterInterfaces(registry)
	unpack := func(pk cryptotypes.PubKey) error {
		a, err := codectypes.NewAnyWithValue(pk)
		require.NoError(t, err)
		bz, err := a.Marshal()
		require.NoError(t, err)
		var fresh codectypes.Any
		require.NoError(t, fresh.Unmarshal(bz))
		var out cryptotypes.PubKey
		return registry.UnpackAny(&fresh, &out)
	}
	for kt, k := range consensusKeys(t) {
		if kt == tmcrypto.KeyTypeEd25519 {
			continue
		}
		require.NoError(t, unpack(k[0]), kt)
		require.ErrorIs(t, unpack(k[1]), sdkerrors.ErrInvalidPubKey, kt)
	}
}
