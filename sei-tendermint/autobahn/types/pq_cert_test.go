package types

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// Axion's axion-p2p crate made the vector: a validator seed's keys, and a certificate and a signature of them.
func TestPQCertMatchesAxion(t *testing.T) {
	var v struct {
		Root, Seed, Validator, Hot, Cert string
		Signature                        string `json:"consensus_signature"`
	}
	require.NoError(t, json.Unmarshal(utils.OrPanic1(os.ReadFile("testdata/pq_cert_axion.json")), &v))
	unhex := func(s string) []byte { return utils.OrPanic1(hex.DecodeString(s)) }
	key := SecretKeyFromED25519(utils.OrPanic1(ed25519.SecretKeyFromSecretBytes(append(unhex(v.Seed), unhex(v.Validator)...))))
	require.Equal(t, v.Validator, hex.EncodeToString(key.Public().Bytes()))
	require.Equal(t, v.Hot, hex.EncodeToString(key.PQPublicKey(pqsig.MLDSA44)))

	cert, err := DecodePQCert(unhex(v.Cert))
	require.NoError(t, err)
	require.Equal(t, uint64(5), cert.Serial)
	require.Equal(t, v.Cert, hex.EncodeToString(cert.Encode()))
	got, err := CertifiedPQKey([]*PQCert{cert}, unhex(v.Root), key.Public(), pqsig.MLDSA44)
	require.NoError(t, err)
	require.Equal(t, v.Hot, hex.EncodeToString(got))

	message := [32]byte{}
	for i := range message {
		message[i] = 3
	}
	require.Equal(t, v.Signature, hex.EncodeToString(pqsig.MLDSA44.Sign(key.pq[pqsig.MLDSA44.ID], message[:])))
}

func TestCertifiedPQKey(t *testing.T) {
	rng := utils.TestRng()
	validator, other := GenSecretKey(rng).Public(), GenSecretKey(rng).Public()
	keyA, keyB := GenSecretKey(rng).PQPublicKey(pqsig.MLDSA65), GenSecretKey(rng).PQPublicKey(pqsig.MLDSA65)
	root, rootPublic, err := GeneratePQRoot()
	require.NoError(t, err)
	stranger, _, err := GeneratePQRoot()
	require.NoError(t, err)
	a1 := utils.OrPanic1(NewPQCert(root, validator, 1, keyA))
	b1 := utils.OrPanic1(NewPQCert(root, validator, 1, keyB))
	b2 := utils.OrPanic1(NewPQCert(root, validator, 2, keyB))
	foreign := utils.OrPanic1(NewPQCert(stranger, validator, 9, keyB))
	elsewhere := utils.OrPanic1(NewPQCert(root, other, 9, keyB))
	other87 := utils.OrPanic1(NewPQCert(root, validator, 9, GenSecretKey(rng).PQPublicKey(pqsig.MLDSA87)))
	raised := &PQCert{Scheme: pqsig.MLDSA65, Serial: 9, Key: keyB, Signature: b1.Signature}

	for name, tc := range map[string]struct {
		certs []*PQCert
		want  []byte
	}{
		"one":                            {[]*PQCert{a1}, keyA},
		"the same twice":                 {[]*PQCert{a1, a1}, keyA},
		"a higher serial":                {[]*PQCert{a1, b2}, keyB},
		"a lower serial last":            {[]*PQCert{b2, a1}, keyB},
		"invalid ones do not count":      {[]*PQCert{foreign, elsewhere, raised, a1, foreign}, keyA},
		"a conflict that was superseded": {[]*PQCert{a1, b1, b2}, keyB},
		"of another scheme":              {[]*PQCert{a1, other87}, keyA},
		"a conflict":                     {[]*PQCert{a1, b1}, nil},
		"a conflict after a repeat":      {[]*PQCert{a1, b1, a1}, nil},
		"none valid":                     {[]*PQCert{foreign}, nil},
		"none":                           {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := CertifiedPQKey(tc.certs, rootPublic, validator, pqsig.MLDSA65)
			require.Equal(t, tc.want == nil, err != nil)
			require.Equal(t, hex.EncodeToString(tc.want), hex.EncodeToString(got))
		})
	}
	_, err = CertifiedPQKey([]*PQCert{a1}, rootPublic[1:], validator, pqsig.MLDSA65)
	require.Error(t, err)
	decoded, err := DecodePQCert(b1.Encode())
	require.NoError(t, err)
	require.Equal(t, b1, decoded)
	_, err = DecodePQCert(a1.Encode()[1:])
	require.Error(t, err)
	_, err = DecodePQCert(append(a1.Encode(), 0))
	require.Error(t, err)
}
