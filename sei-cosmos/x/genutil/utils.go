package genutil

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"github.com/cosmos/go-bip39"
	cfg "github.com/sei-protocol/sei-chain/sei-tendermint/config"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	tmos "github.com/sei-protocol/sei-chain/sei-tendermint/libs/os"
	"github.com/sei-protocol/sei-chain/sei-tendermint/privval"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"

	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
)

// ExportGenesisFile creates and writes the genesis configuration to disk. An
// error is returned if building or writing the configuration to file fails.
func ExportGenesisFile(genDoc *tmtypes.GenesisDoc, genFile string) error {
	if err := genDoc.ValidateAndComplete(); err != nil {
		return err
	}

	return genDoc.SaveAs(genFile)
}

// ExportGenesisFileWithTime creates and writes the genesis configuration to disk.
// An error is returned if building or writing the configuration to file fails.
func ExportGenesisFileWithTime(
	genFile, chainID string, validators []tmtypes.GenesisValidator,
	timeoutCommit time.Duration, appState json.RawMessage, genTime time.Time,
) error {
	consensusParams := tmtypes.DefaultConsensusParams()
	if timeoutCommit != 0 {
		consensusParams.Timeout.Commit = timeoutCommit
	}

	genDoc := tmtypes.GenesisDoc{
		GenesisTime:     genTime,
		ChainID:         chainID,
		Validators:      validators,
		ConsensusParams: consensusParams,
		AppState:        appState,
	}

	if err := genDoc.ValidateAndComplete(); err != nil {
		return err
	}

	return genDoc.SaveAs(genFile)
}

// InitializeNodeValidatorFiles creates private validator and p2p configuration files.
func InitializeNodeValidatorFiles(config *cfg.Config) (nodeID string, valPubKey cryptotypes.PubKey, err error) {
	return InitializeNodeValidatorFilesFromMnemonic(config, "")
}

// InitializeNodeValidatorFiles creates private validator and p2p configuration files using the given mnemonic.
// If no valid mnemonic is given, a random one will be used instead.
func InitializeNodeValidatorFilesFromMnemonic(config *cfg.Config, mnemonic string) (nodeID string, valPubKey cryptotypes.PubKey, err error) {
	return InitializeNodeValidatorFilesWithKeyType(config, mnemonic, "")
}

// InitializeNodeValidatorFilesWithKeyType creates private validator and p2p
// configuration files with a keyType consensus key, returning an error when an
// existing key is of another type. An empty keyType keeps an existing key of
// any type and generates an ed25519 one; an empty mnemonic means a random key.
func InitializeNodeValidatorFilesWithKeyType(config *cfg.Config, mnemonic string, keyType tmcrypto.KeyType) (nodeID string, valPubKey cryptotypes.PubKey, err error) {
	if keyType != "" && tmcrypto.SignatureSize(keyType) == 0 {
		return "", nil, fmt.Errorf("unsupported consensus key type %q", keyType)
	}
	if len(mnemonic) > 0 && !bip39.IsMnemonicValid(mnemonic) {
		return "", nil, fmt.Errorf("invalid mnemonic")
	}

	nodeKey, err := config.LoadOrGenNodeKeyID()
	if err != nil {
		return "", nil, err
	}

	nodeID = string(nodeKey)

	pvKeyFile := config.PrivValidator.KeyFile()
	if err := tmos.EnsureDir(filepath.Dir(pvKeyFile), 0777); err != nil {
		return "", nil, err
	}

	pvStateFile := config.PrivValidator.StateFile()
	if err := tmos.EnsureDir(filepath.Dir(pvStateFile), 0777); err != nil {
		return "", nil, err
	}

	var filePV *privval.FilePV
	if len(mnemonic) == 0 {
		filePV, err = privval.LoadOrGenFilePVWithKeyType(pvKeyFile, pvStateFile, keyType)
		if err != nil {
			return "", nil, err
		}
	} else {
		seedKeyType := keyType
		if seedKeyType == "" {
			seedKeyType = tmcrypto.KeyTypeEd25519
		}
		filePV = privval.NewFilePV(tmcrypto.TestPrivKey(seedKeyType, []byte(mnemonic)), pvKeyFile, pvStateFile)
	}

	tmValPubKey, err := filePV.GetPubKey(context.Background())
	if err != nil {
		return "", nil, err
	}

	valPubKey, err = cryptocodec.FromTmPubKeyInterface(tmValPubKey)
	if err != nil {
		return "", nil, err
	}

	return nodeID, valPubKey, nil
}
