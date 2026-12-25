package node

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// setPQCommittee makes this process sign and verify consensus with the PQ keys that the certificates of the
// autobahn config file give the validators, if genDoc sets their root keys.
func setPQCommittee(genDoc *types.GenesisDoc, autobahnConfigFile string) error {
	params := genDoc.GetAutobahn()
	roots, err := params.ValidatorPQRoots()
	if err != nil || len(roots) == 0 {
		return err
	}
	evmChainID, err := params.GetEVMChainID()
	if err != nil {
		return err
	}
	fc, err := loadAutobahnFileConfig(autobahnConfigFile)
	if err != nil {
		return fmt.Errorf("loading autobahn config from %q: %w", autobahnConfigFile, err)
	}
	if fc.PQCertsDir == "" {
		return errors.New("genesis sets pq_root_key, so autobahn.json needs pq_certs_dir")
	}
	dir := fc.PQCertsDir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(filepath.Dir(autobahnConfigFile), dir)
	}
	keys := make(map[atypes.PublicKey][]byte, len(roots))
	for validator, root := range roots {
		certs, err := readPQCerts(filepath.Join(dir, hex.EncodeToString(validator.Bytes())+".hex"))
		if err != nil {
			return err
		}
		if keys[validator], err = atypes.CertifiedPQKey(certs, root, validator); err != nil {
			return err
		}
	}
	return atypes.SetPQCommittee(evmChainID, keys)
}

// readPQCerts reads a file of hex certificates, one a line.
func readPQCerts(path string) ([]*atypes.PQCert, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is from operator-controlled config
	if err != nil {
		return nil, fmt.Errorf("PQ certificates: %w", err)
	}
	var certs []*atypes.PQCert
	for line := range strings.FieldsSeq(string(data)) {
		raw, err := hex.DecodeString(line)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		cert, err := atypes.DecodePQCert(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		certs = append(certs, cert)
	}
	return certs, nil
}
