package privval

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	tmrand "github.com/sei-protocol/sei-chain/sei-tendermint/libs/rand"
	tmtime "github.com/sei-protocol/sei-chain/sei-tendermint/libs/time"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestNextKeyFilePath(t *testing.T) {
	require.Equal(t, filepath.Join("config", "priv_validator_key_next.json"),
		NextKeyFilePath(filepath.Join("config", "priv_validator_key.json")))
	require.Equal(t, "key_next", NextKeyFilePath("key"))
}

// newDualKeyFilePV saves a FilePV and an ML-DSA-65 next key, and loads them back.
func newDualKeyFilePV(t *testing.T) (*FilePV, string, string) {
	t.Helper()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "priv_validator_key.json")
	stateFile := filepath.Join(dir, "priv_validator_state.json")
	pv, err := GenFilePV(keyFile, stateFile, "")
	require.NoError(t, err)
	require.NoError(t, pv.Save())
	_, err = GenNextFilePVKey(keyFile, crypto.KeyTypeMLDSA65)
	require.NoError(t, err)
	loaded, err := LoadFilePV(keyFile, stateFile)
	require.NoError(t, err)
	return loaded, keyFile, stateFile
}

func TestLoadFilePVWithNextKey(t *testing.T) {
	pv, keyFile, _ := newDualKeyFilePV(t)
	next, ok := pv.NextKey.Get()
	require.True(t, ok)
	require.Equal(t, crypto.KeyTypeMLDSA65, next.PubKey.Type())

	keys, err := pv.GetPubKeys(t.Context())
	require.NoError(t, err)
	require.Equal(t, []crypto.PubKey{pv.Key.PubKey, next.PubKey}, keys)
	key, err := pv.GetPubKey(t.Context())
	require.NoError(t, err)
	require.Equal(t, pv.Key.PubKey, key)

	_, err = GenNextFilePVKey(keyFile, crypto.KeyTypeMLDSA65)
	require.ErrorContains(t, err, "already exists")
}

func TestLoadFilePVWithoutNextKey(t *testing.T) {
	pv, _, _ := newTestFilePV(t)
	require.NoError(t, pv.Save())
	loaded, err := LoadFilePV(pv.Key.filePath, pv.LastSignState.filePath)
	require.NoError(t, err)
	require.False(t, loaded.NextKey.IsPresent())
	keys, err := loaded.GetPubKeys(t.Context())
	require.NoError(t, err)
	require.Equal(t, []crypto.PubKey{loaded.Key.PubKey}, keys)
}

func TestLoadFilePVRejectsNextKeyEqualToKey(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "priv_validator_key.json")
	stateFile := filepath.Join(dir, "priv_validator_state.json")
	pv, err := GenFilePV(keyFile, stateFile, "")
	require.NoError(t, err)
	require.NoError(t, pv.Save())
	bz, err := os.ReadFile(keyFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(NextKeyFilePath(keyFile), bz, 0o600))

	_, err = LoadFilePV(keyFile, stateFile)
	require.ErrorContains(t, err, "is the current key")
}

// TestFilePVSignsWithTheKeyOfTheMessageAddress signs votes and a proposal
// addressed to the next key and to the current key, and requires each to verify
// under the key of its address, with one sign state across both keys.
func TestFilePVSignsWithTheKeyOfTheMessageAddress(t *testing.T) {
	ctx := t.Context()
	pv, _, _ := newDualKeyFilePV(t)
	next, _ := pv.NextKey.Get()
	const chainID = "mychainid"
	blockID := types.BlockID{
		Hash:          tmrand.Bytes(crypto.HashSize),
		PartSetHeader: types.PartSetHeader{Total: 5, Hash: tmrand.Bytes(crypto.HashSize)},
	}
	requireSignedBy := func(key crypto.PubKey, signBytes, sig []byte) {
		t.Helper()
		s, err := crypto.SigFromBytes(sig)
		require.NoError(t, err)
		require.NoError(t, key.Verify(signBytes, s))
	}

	vote := newVote(pv.Key.Address, 0, 10, 0, tmproto.PrevoteType, blockID).ToProto()
	require.NoError(t, pv.SignVote(ctx, chainID, vote))
	requireSignedBy(pv.Key.PubKey, types.VoteSignBytes(chainID, vote), vote.Signature)

	vote = newVote(next.Address, 0, 11, 0, tmproto.PrevoteType, blockID).ToProto()
	require.NoError(t, pv.SignVote(ctx, chainID, vote))
	requireSignedBy(next.PubKey, types.VoteSignBytes(chainID, vote), vote.Signature)

	proposal := newProposal(12, 0, blockID, tmtime.Now()).ToProto()
	proposal.ProposerAddress = next.Address
	require.NoError(t, pv.SignProposal(ctx, chainID, proposal))
	requireSignedBy(next.PubKey, types.ProposalSignBytes(chainID, proposal), proposal.Signature)

	vote = newVote(pv.Key.Address, 0, 11, 0, tmproto.PrevoteType, blockID).ToProto()
	require.Error(t, pv.SignVote(ctx, chainID, vote), "the current key signed below the height the next key signed at")
}

func TestGenNextFilePVKeyKeepsPubKeyFile(t *testing.T) {
	pv, keyFile, _ := newDualKeyFilePV(t)
	bz, err := os.ReadFile(filepath.Join(filepath.Dir(keyFile), "validator_pubkey.txt"))
	require.NoError(t, err)
	require.Equal(t, "validator:"+pv.Key.PubKey.String(), string(bz))
}

// TestGenNextFilePVKeyNeverReplacesAKey covers a next key that appears after
// the check for one, as when two runs overlap.
func TestGenNextFilePVKeyNeverReplacesAKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "priv_validator_key_next.json")
	require.NoError(t, os.WriteFile(path, []byte("first"), 0600))

	require.ErrorIs(t, writeNewFile(path, []byte("second"), 0600), fs.ErrExist)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "first", string(got))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temporary file is left behind")

	fresh := filepath.Join(dir, "fresh.json")
	require.NoError(t, writeNewFile(fresh, []byte("data"), 0600))
	info, err := os.Stat(fresh)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
}
