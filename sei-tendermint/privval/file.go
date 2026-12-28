package privval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogo/protobuf/proto"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/jsontypes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/libs/protoio"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/libs/tempfile"
	tmbytes "github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	tmjson "github.com/sei-protocol/sei-chain/sei-tendermint/libs/json"
	tmos "github.com/sei-protocol/sei-chain/sei-tendermint/libs/os"
	tmtime "github.com/sei-protocol/sei-chain/sei-tendermint/libs/time"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// TODO: type ?
const (
	stepNone      int8 = 0 // Used to distinguish the initial state
	stepPropose   int8 = 1
	stepPrevote   int8 = 2
	stepPrecommit int8 = 3
)

// A vote is either stepPrevote or stepPrecommit.
func voteToStep(vote *tmproto.Vote) (int8, error) {
	switch vote.Type {
	case tmproto.PrevoteType:
		return stepPrevote, nil
	case tmproto.PrecommitType:
		return stepPrecommit, nil
	default:
		return 0, fmt.Errorf("unknown vote type: %v", vote.Type)
	}
}

//-------------------------------------------------------------------------------

// FilePVKey stores the immutable part of PrivValidator.
type FilePVKey struct {
	Address types.Address
	PubKey  crypto.PubKey
	PrivKey crypto.PrivKey

	filePath string
}

type filePVKeyJSON struct {
	Address types.Address   `json:"address"`
	PubKey  json.RawMessage `json:"pub_key"`
	PrivKey json.RawMessage `json:"priv_key"`
}

func (pvKey FilePVKey) MarshalJSON() ([]byte, error) {
	pubk, err := jsontypes.Marshal(pvKey.PubKey)
	if err != nil {
		return nil, err
	}
	privk, err := jsontypes.Marshal(pvKey.PrivKey)
	if err != nil {
		return nil, err
	}
	return json.Marshal(filePVKeyJSON{
		Address: pvKey.Address, PubKey: pubk, PrivKey: privk,
	})
}

func (pvKey *FilePVKey) UnmarshalJSON(data []byte) error {
	var key filePVKeyJSON
	if err := json.Unmarshal(data, &key); err != nil {
		return err
	}
	if err := jsontypes.Unmarshal(key.PubKey, &pvKey.PubKey); err != nil {
		return fmt.Errorf("decoding PubKey: %w", err)
	}
	if err := jsontypes.Unmarshal(key.PrivKey, &pvKey.PrivKey); err != nil {
		return fmt.Errorf("decoding PrivKey: %w", err)
	}
	pvKey.Address = key.Address
	return nil
}

// Save persists the FilePVKey to its filePath, and its public key to
// validator_pubkey.txt in the same directory.
func (pvKey FilePVKey) Save() error {
	if err := pvKey.saveKeyFile(); err != nil {
		return err
	}
	outFile := pvKey.filePath
	// Write pubkey in autobahn-compatible format alongside the key file.
	// TODO: use atypes.PublicKey.String() directly to avoid duplicating the "validator:" prefix.
	pubKeyStr := fmt.Sprintf("validator:%s", pvKey.PubKey)
	pubKeyPath := filepath.Join(filepath.Dir(outFile), "validator_pubkey.txt")
	return os.WriteFile(pubKeyPath, []byte(pubKeyStr), 0600)
}

// saveKeyFile persists the FilePVKey to its filePath.
func (pvKey FilePVKey) saveKeyFile() error {
	if pvKey.filePath == "" {
		return errors.New("cannot save PrivValidator key: filePath not set")
	}
	data, err := tmjson.MarshalIndent(pvKey, "", "  ")
	if err != nil {
		return err
	}
	return tempfile.WriteFileAtomic(pvKey.filePath, data, 0600)
}

//-------------------------------------------------------------------------------

// FilePVLastSignState stores the mutable part of PrivValidator.
type FilePVLastSignState struct {
	Height    int64            `json:"height,string"`
	Round     int32            `json:"round"`
	Step      int8             `json:"step"`
	Signature []byte           `json:"signature,omitempty"`
	SignBytes tmbytes.HexBytes `json:"signbytes,omitempty"`
	// SignerAddress is the address of the key that made Signature. It is empty
	// in a state written before it was recorded, when the signer was the key.
	SignerAddress tmbytes.HexBytes `json:"signer_address,omitempty"`

	filePath string
}

func (lss *FilePVLastSignState) reset() {
	lss.Height = 0
	lss.Round = 0
	lss.Step = 0
	lss.Signature = nil
	lss.SignBytes = nil
	lss.SignerAddress = nil
}

// checkSigner returns an error unless Signature was made by the key at address,
// where keyAddress is the address of the FilePV's key.
func (lss *FilePVLastSignState) checkSigner(address, keyAddress crypto.Address) error {
	signer := lss.SignerAddress
	if len(signer) == 0 {
		signer = keyAddress
	}
	if !bytes.Equal(address, signer) {
		return fmt.Errorf("height %v round %v step %v was signed by key %v, not %v", lss.Height, lss.Round, lss.Step, signer, address)
	}
	return nil
}

// checkHRS checks the given height, round, step (HRS) against that of the
// FilePVLastSignState. It returns an error if the arguments constitute a regression,
// or if they match but the SignBytes are empty.
// The returned boolean indicates whether the last Signature should be reused -
// it returns true if the HRS matches the arguments and the SignBytes are not empty (indicating
// we have already signed for this HRS, and can reuse the existing signature).
// It panics if the HRS matches the arguments, there's a SignBytes, but no Signature.
func (lss *FilePVLastSignState) checkHRS(height int64, round int32, step int8) (bool, error) {

	if lss.Height > height {
		return false, fmt.Errorf("height regression. Got %v, last height %v", height, lss.Height)
	}

	if lss.Height == height {
		if lss.Round > round {
			return false, fmt.Errorf("round regression at height %v. Got %v, last round %v", height, round, lss.Round)
		}

		if lss.Round == round {
			if lss.Step > step {
				return false, fmt.Errorf(
					"step regression at height %v round %v. Got %v, last step %v",
					height,
					round,
					step,
					lss.Step,
				)
			} else if lss.Step == step {
				if lss.SignBytes != nil {
					if lss.Signature == nil {
						panic("pv: Signature is nil but SignBytes is not!")
					}
					return true, nil
				}
				return false, errors.New("no SignBytes found")
			}
		}
	}
	return false, nil
}

// Save persists the FilePvLastSignState to its filePath.
func (lss *FilePVLastSignState) Save() error {
	outFile := lss.filePath
	if outFile == "" {
		return errors.New("cannot save FilePVLastSignState: filePath not set")
	}
	jsonBytes, err := json.MarshalIndent(lss, "", "  ")
	if err != nil {
		return err
	}
	return tempfile.WriteFileAtomic(outFile, jsonBytes, 0600)
}

//-------------------------------------------------------------------------------

// FilePV implements PrivValidator using data persisted to disk
// to prevent double signing.
// NOTE: the directories containing pv.Key.filePath and pv.LastSignState.filePath must already exist.
// It includes the LastSignature and LastSignBytes so we don't lose the signature
// if the process crashes after signing but before the resulting consensus message is processed.
type FilePV struct {
	Key FilePVKey
	// NextKey is a second key the validator signs with once the chain has
	// rotated its consensus key to it.
	NextKey       utils.Option[FilePVKey]
	LastSignState FilePVLastSignState
}

var _ types.PrivValidator = (*FilePV)(nil)

// NewFilePV generates a new validator from the given key and paths.
func NewFilePV(privKey crypto.PrivKey, keyFilePath, stateFilePath string) *FilePV {
	return &FilePV{
		Key: FilePVKey{
			Address:  privKey.Public().Address(),
			PubKey:   privKey.Public(),
			PrivKey:  privKey,
			filePath: keyFilePath,
		},
		LastSignState: FilePVLastSignState{
			Step:     stepNone,
			filePath: stateFilePath,
		},
	}
}

// GenFilePV generates a new validator with randomly generated private key
// and sets the filePaths, but does not call Save().
func GenFilePV(keyFilePath, stateFilePath string, keyType crypto.KeyType) (*FilePV, error) {
	if keyType == "" {
		keyType = crypto.KeyTypeEd25519
	}
	privKey, err := crypto.GeneratePrivKey(keyType)
	if err != nil {
		return nil, fmt.Errorf("key type: %w", err)
	}
	return NewFilePV(privKey, keyFilePath, stateFilePath), nil
}

// LoadFilePV loads a FilePV from the filePaths.  The FilePV handles double
// signing prevention by persisting data to the stateFilePath.  If either file path
// does not exist, the program will exit.
func LoadFilePV(keyFilePath, stateFilePath string) (*FilePV, error) {
	return loadFilePV(keyFilePath, stateFilePath, true)
}

// LoadFilePVEmptyState loads a FilePV from the given keyFilePath, with an empty LastSignState.
// If the keyFilePath does not exist, the program will exit.
func LoadFilePVEmptyState(keyFilePath, stateFilePath string) (*FilePV, error) {
	return loadFilePV(keyFilePath, stateFilePath, false)
}

// NextKeyFilePath returns the path of the next key file that goes with the key
// file at keyFilePath: priv_validator_key.json gives priv_validator_key_next.json.
func NextKeyFilePath(keyFilePath string) string {
	ext := filepath.Ext(keyFilePath)
	return strings.TrimSuffix(keyFilePath, ext) + "_next" + ext
}

// PrevKeyFilePath returns the path the key file at keyFilePath is kept under
// once the next key replaces it: priv_validator_key.json gives
// priv_validator_key_prev.json.
func PrevKeyFilePath(keyFilePath string) string {
	ext := filepath.Ext(keyFilePath)
	return strings.TrimSuffix(keyFilePath, ext) + "_prev" + ext
}

// GenNextFilePVKey generates a keyType key and saves it as the next key of the
// key file at keyFilePath. It refuses to replace an existing next key.
func GenNextFilePVKey(keyFilePath string, keyType crypto.KeyType) (FilePVKey, error) {
	path := NextKeyFilePath(keyFilePath)
	privKey, err := crypto.GeneratePrivKey(keyType)
	if err != nil {
		return FilePVKey{}, fmt.Errorf("key type: %w", err)
	}
	key := FilePVKey{
		Address:  privKey.Public().Address(),
		PubKey:   privKey.Public(),
		PrivKey:  privKey,
		filePath: path,
	}
	data, err := tmjson.MarshalIndent(key, "", "  ")
	if err != nil {
		return FilePVKey{}, err
	}
	if err := writeNewFile(path, data, 0600); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return FilePVKey{}, fmt.Errorf("next validator key %s already exists", path)
		}
		return FilePVKey{}, err
	}
	return key, nil
}

// PromoteNextFilePVKey makes the next key of the key file at keyFilePath its
// key, keeping the replaced key file at PrevKeyFilePath, and returns the
// promoted key. An interrupted promotion leaves one of the two keys at
// keyFilePath, and running it again finishes it.
func PromoteNextFilePVKey(keyFilePath string) (FilePVKey, error) {
	nextPath := NextKeyFilePath(keyFilePath)
	next, err := loadFilePVKey(nextPath)
	if errors.Is(err, fs.ErrNotExist) {
		return FilePVKey{}, fmt.Errorf("no next validator key: %w", err)
	}
	if err != nil {
		return FilePVKey{}, err
	}
	current, err := os.ReadFile(filepath.Clean(keyFilePath))
	if err != nil {
		return FilePVKey{}, err
	}
	if err := keepPrevKeyFile(keyFilePath, current); err != nil {
		return FilePVKey{}, err
	}
	// A rename replaces the key file in one step, so it is never missing.
	if err := os.Rename(nextPath, keyFilePath); err != nil {
		return FilePVKey{}, err
	}
	next.filePath = keyFilePath
	return next, next.Save()
}

// keepPrevKeyFile writes current, the contents of the key file at keyFilePath,
// to its prev key file. It accepts a prev key file that already holds current,
// as an interrupted promotion leaves it.
func keepPrevKeyFile(keyFilePath string, current []byte) error {
	prevPath := PrevKeyFilePath(keyFilePath)
	err := writeNewFile(prevPath, current, 0600)
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	kept, err := os.ReadFile(filepath.Clean(prevPath))
	if err != nil {
		return err
	}
	if !bytes.Equal(kept, current) {
		return fmt.Errorf("%s already exists, move it aside first", prevPath)
	}
	return nil
}

// writeNewFile writes data to a new file at path, failing with fs.ErrExist
// when path already exists. The file appears complete or not at all.
func writeNewFile(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Unlike a rename, a link never replaces an existing file.
	return os.Link(tmp.Name(), path)
}

// LoadFilePVKey reads the key file at path.
func LoadFilePVKey(path string) (FilePVKey, error) { return loadFilePVKey(path) }

// loadFilePVKey reads the key file at path.
func loadFilePVKey(path string) (FilePVKey, error) {
	keyJSONBytes, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return FilePVKey{}, err
	}
	pvKey := FilePVKey{}
	if err := tmjson.Unmarshal(keyJSONBytes, &pvKey); err != nil {
		return FilePVKey{}, fmt.Errorf("error reading PrivValidator key from %v: %w", path, err)
	}
	// overwrite pubkey and address for convenience
	pvKey.PubKey = pvKey.PrivKey.Public()
	pvKey.Address = pvKey.PubKey.Address()
	pvKey.filePath = path
	return pvKey, nil
}

// loadNextFilePVKey reads the next key that goes with key, if its file exists.
func loadNextFilePVKey(key FilePVKey) (utils.Option[FilePVKey], error) {
	path := NextKeyFilePath(key.filePath)
	if !tmos.FileExists(path) {
		return utils.None[FilePVKey](), nil
	}
	next, err := loadFilePVKey(path)
	if err != nil {
		return utils.None[FilePVKey](), err
	}
	if bytes.Equal(next.Address, key.Address) {
		return utils.None[FilePVKey](), fmt.Errorf("next validator key %s is the current key", path)
	}
	return utils.Some(next), nil
}

// If loadState is true, we load from the stateFilePath. Otherwise, we use an empty LastSignState.
func loadFilePV(keyFilePath, stateFilePath string, loadState bool) (*FilePV, error) {
	pvKey, err := loadFilePVKey(keyFilePath)
	if err != nil {
		return nil, err
	}
	nextKey, err := loadNextFilePVKey(pvKey)
	if err != nil {
		return nil, err
	}

	pvState := FilePVLastSignState{}

	if loadState {
		stateJSONBytes, err := os.ReadFile(filepath.Clean(stateFilePath))
		if err != nil {
			return nil, err
		}
		err = json.Unmarshal(stateJSONBytes, &pvState)
		if err != nil {
			return nil, fmt.Errorf("error reading PrivValidator state from %v: %w", stateFilePath, err)
		}
	}

	pvState.filePath = stateFilePath

	return &FilePV{
		Key:           pvKey,
		NextKey:       nextKey,
		LastSignState: pvState,
	}, nil
}

// LoadOrGenFilePV loads a FilePV from the given filePaths
// or else generates a new ed25519 one and saves it to the filePaths.
func LoadOrGenFilePV(keyFilePath, stateFilePath string) (*FilePV, error) {
	return LoadOrGenFilePVWithKeyType(keyFilePath, stateFilePath, "")
}

// LoadOrGenFilePVWithKeyType loads a FilePV from the given filePaths or else
// generates a new one with a keyType key and saves it. It returns an error when
// the loaded key is not of keyType. An empty keyType accepts a loaded key of
// any type and generates an ed25519 one.
func LoadOrGenFilePVWithKeyType(keyFilePath, stateFilePath string, keyType crypto.KeyType) (*FilePV, error) {
	if tmos.FileExists(keyFilePath) {
		pv, err := LoadFilePV(keyFilePath, stateFilePath)
		if err != nil {
			return nil, err
		}
		if got := pv.Key.PubKey.Type(); keyType != "" && got != keyType {
			return nil, fmt.Errorf("%s holds a %s key, not %s", keyFilePath, got, keyType)
		}
		return pv, nil
	}
	if err := checkNoOrphanedKeyFile(keyFilePath); err != nil {
		return nil, err
	}
	pv, err := GenFilePV(keyFilePath, stateFilePath, keyType)
	if err != nil {
		return nil, err
	}

	if err := pv.Save(); err != nil {
		return nil, err
	}

	return pv, nil
}

// checkNoOrphanedKeyFile returns an error when the next or prev key file of
// the missing key file at keyFilePath exists, since generating a new key there
// would replace the validator's key.
func checkNoOrphanedKeyFile(keyFilePath string) error {
	for _, path := range []string{NextKeyFilePath(keyFilePath), PrevKeyFilePath(keyFilePath)} {
		if tmos.FileExists(path) {
			return fmt.Errorf("%s exists but %s does not; restore the validator key file before starting", path, keyFilePath)
		}
	}
	return nil
}

// GetAddress returns the address of the validator.
// Implements PrivValidator.
func (pv *FilePV) GetAddress() types.Address {
	return pv.Key.Address
}

// GetPubKey returns the public key of the validator.
// Implements PrivValidator.
func (pv *FilePV) GetPubKey(ctx context.Context) (crypto.PubKey, error) {
	return pv.Key.PubKey, nil
}

// GetPubKeys returns the validator's key, followed by its next key if it has one.
// Implements PrivValidator.
func (pv *FilePV) GetPubKeys(ctx context.Context) ([]crypto.PubKey, error) {
	keys := []crypto.PubKey{pv.Key.PubKey}
	if next, ok := pv.NextKey.Get(); ok {
		keys = append(keys, next.PubKey)
	}
	return keys, nil
}

// signingKey returns the key to sign with for a message from the validator at
// address: the next key when address is its address, and the key otherwise.
func (pv *FilePV) signingKey(address []byte) crypto.PrivKey {
	if next, ok := pv.NextKey.Get(); ok && bytes.Equal(address, next.Address) {
		return next.PrivKey
	}
	return pv.Key.PrivKey
}

// SignVote signs a canonical representation of the vote, along with the
// chainID. Implements PrivValidator.
func (pv *FilePV) SignVote(ctx context.Context, chainID string, vote *tmproto.Vote) error {
	if err := pv.signVote(chainID, vote); err != nil {
		return fmt.Errorf("error signing vote: %w", err)
	}
	return nil
}

// SignProposal signs a canonical representation of the proposal, along with
// the chainID. Implements PrivValidator.
func (pv *FilePV) SignProposal(ctx context.Context, chainID string, proposal *tmproto.Proposal) error {
	if err := pv.signProposal(chainID, proposal); err != nil {
		return fmt.Errorf("error signing proposal: %w", err)
	}
	return nil
}

// Save persists the FilePV to disk.
func (pv *FilePV) Save() error {
	if err := pv.Key.Save(); err != nil {
		return err
	}
	return pv.LastSignState.Save()
}

// Reset resets all fields in the FilePV.
// NOTE: Unsafe!
func (pv *FilePV) Reset() error {
	pv.LastSignState.reset()
	return pv.Save()
}

// String returns a string representation of the FilePV.
func (pv *FilePV) String() string {
	return fmt.Sprintf(
		"PrivValidator{%v LH:%v, LR:%v, LS:%v}",
		pv.GetAddress(),
		pv.LastSignState.Height,
		pv.LastSignState.Round,
		pv.LastSignState.Step,
	)
}

//------------------------------------------------------------------------------------

// signVote checks if the vote is good to sign and sets the vote signature.
// It may need to set the timestamp as well if the vote is otherwise the same as
// a previously signed vote (ie. we crashed after signing but before the vote hit the WAL).
func (pv *FilePV) signVote(chainID string, vote *tmproto.Vote) error {
	step, err := voteToStep(vote)
	if err != nil {
		return err
	}

	height := vote.Height
	round := vote.Round
	lss := pv.LastSignState

	sameHRS, err := lss.checkHRS(height, round, step)
	if err != nil {
		return err
	}

	signBytes := types.VoteSignBytes(chainID, vote)
	key := pv.signingKey(vote.ValidatorAddress)

	// We might crash before writing to the wal,
	// causing us to try to re-sign for the same HRS.
	// If signbytes are the same, use the last signature.
	// If they only differ by timestamp, use last timestamp and signature
	// Otherwise, return error
	if sameHRS {
		// Sign bytes do not name the validator, so the last signature fits only
		// a vote for its signer, and the sign state cannot tell whether another
		// of our keys already signed this step.
		if err := lss.checkSigner(key.Public().Address(), pv.Key.Address); err != nil {
			return err
		}
		if bytes.Equal(signBytes, lss.SignBytes) {
			vote.Signature = lss.Signature
		} else {
			// Compares the canonicalized votes (i.e. without vote extensions
			// or vote extension signatures).
			timestamp, ok, err := checkVotesOnlyDifferByTimestamp(lss.SignBytes, signBytes)
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("conflicting data")
			}

			vote.Timestamp = timestamp
			vote.Signature = lss.Signature
		}

		return nil
	}

	// It passed the checks. Sign the vote
	sig := key.Sign(signBytes)
	sigBytes := sig.Bytes()
	if err := pv.saveSigned(height, round, step, signBytes, sigBytes, key.Public().Address()); err != nil {
		return err
	}
	vote.Signature = sigBytes

	return nil
}

// signProposal checks if the proposal is good to sign and sets the proposal signature.
func (pv *FilePV) signProposal(chainID string, proposal *tmproto.Proposal) error {
	height, round, step := proposal.Height, proposal.Round, stepPropose

	lss := pv.LastSignState

	sameHRS, err := lss.checkHRS(height, round, step)
	if err != nil {
		return err
	}

	signBytes := types.ProposalSignBytes(chainID, proposal)
	key := pv.signingKey(proposal.ProposerAddress)

	// We might crash before writing to the wal,
	// causing us to try to re-sign for the same HRS.
	// If signbytes are the same, use the last signature.
	if sameHRS {
		if err := lss.checkSigner(key.Public().Address(), pv.Key.Address); err != nil {
			return err
		}
		if !bytes.Equal(signBytes, lss.SignBytes) {
			return errors.New("conflicting data")
		}
		proposal.Signature = lss.Signature
		return nil
	}

	// It passed the checks. Sign the proposal
	sig := key.Sign(signBytes)
	sigBytes := sig.Bytes()
	if err := pv.saveSigned(height, round, step, signBytes, sigBytes, key.Public().Address()); err != nil {
		return err
	}
	proposal.Signature = sigBytes
	return nil
}

// Persist height/round/step, signature and the signer's address
func (pv *FilePV) saveSigned(height int64, round int32, step int8, signBytes []byte, sig []byte, signer crypto.Address) error {
	pv.LastSignState.Height = height
	pv.LastSignState.Round = round
	pv.LastSignState.Step = step
	pv.LastSignState.Signature = sig
	pv.LastSignState.SignBytes = signBytes
	pv.LastSignState.SignerAddress = signer
	return pv.LastSignState.Save()
}

//-----------------------------------------------------------------------------------------

// Returns the timestamp from the lastSignBytes.
// Returns true if the only difference in the votes is their timestamp.
// Performs these checks on the canonical votes (excluding the vote extension
// and vote extension signatures).
func checkVotesOnlyDifferByTimestamp(lastSignBytes, newSignBytes []byte) (time.Time, bool, error) {
	var lastVote, newVote tmproto.CanonicalVote
	if err := protoio.UnmarshalDelimited(lastSignBytes, &lastVote); err != nil {
		return time.Time{}, false, fmt.Errorf("LastSignBytes cannot be unmarshalled into vote: %w", err)
	}
	if err := protoio.UnmarshalDelimited(newSignBytes, &newVote); err != nil {
		return time.Time{}, false, fmt.Errorf("signBytes cannot be unmarshalled into vote: %w", err)
	}

	lastTime := lastVote.Timestamp
	// set the times to the same value and check equality
	now := tmtime.Now()
	lastVote.Timestamp = now
	newVote.Timestamp = now

	return lastTime, proto.Equal(&newVote, &lastVote), nil
}
