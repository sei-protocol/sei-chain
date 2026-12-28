package node

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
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
	certs := make(map[atypes.PublicKey][]*atypes.PQCert, len(roots))
	for validator := range roots {
		if certs[validator], err = readPQCerts(filepath.Join(dir, hex.EncodeToString(validator.Bytes())+".hex")); err != nil {
			return err
		}
	}
	schedule, err := pqSchedule(fc.PQSchedule, certs)
	if err != nil {
		return err
	}
	keys := make(map[atypes.PublicKey][][]byte, len(roots))
	for validator, root := range roots {
		for _, stage := range schedule {
			key, err := atypes.CertifiedPQKey(certs[validator], root, validator, stage.Scheme)
			if err != nil {
				return err
			}
			keys[validator] = append(keys[validator], key)
		}
	}
	return atypes.SetPQCommittee(utils.Some(atypes.PQCommittee{EVMChainID: evmChainID, Schedule: schedule, Keys: keys, NodeKeys: fc.PQNodeKeys}))
}

// pqSchedule returns the configured schedule, or when there is none, the one scheme that all certs are for.
func pqSchedule(entries []config.PQScheduleEntry, certs map[atypes.PublicKey][]*atypes.PQCert) ([]atypes.PQStage, error) {
	var schedule []atypes.PQStage
	for _, e := range entries {
		scheme, ok := pqsig.ByName(e.Scheme)
		if !ok {
			return nil, fmt.Errorf("pq_schedule: unknown scheme %q", e.Scheme)
		}
		schedule = append(schedule, atypes.PQStage{From: atypes.EpochIndex(e.Epoch), Scheme: scheme})
	}
	if len(schedule) > 0 {
		return schedule, nil
	}
	for _, validatorCerts := range certs {
		for _, c := range validatorCerts {
			if len(schedule) == 0 {
				schedule = []atypes.PQStage{{Scheme: c.Scheme}}
			}
			if schedule[0].Scheme != c.Scheme {
				return nil, errors.New("the PQ certificates are for several schemes, so autobahn.json needs pq_schedule")
			}
		}
	}
	return schedule, nil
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
