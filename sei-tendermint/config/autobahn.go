package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

type URL struct{ *url.URL }

func (u URL) MarshalText() ([]byte, error) { return []byte(u.String()), nil }
func (u *URL) UnmarshalText(text []byte) error {
	parsed, err := url.Parse(string(text))
	if err != nil {
		return err
	}
	if err := utils.CheckRPCURL(*parsed); err != nil {
		return err
	}
	u.URL = parsed
	return nil
}

// AutobahnValidator represents a validator peer entry in the autobahn config file.
type AutobahnValidator struct {
	ValidatorKey atypes.PublicKey     `json:"validator_key"`
	NodeKey      atypes.NodePublicKey `json:"node_key"`
	Address      tcp.HostPort         `json:"address"`
}

// AutobahnFileConfig is the JSON structure of the autobahn config file.
type AutobahnFileConfig struct {
	// EVMRPC is this validator's advertised WebSocket RPC endpoint. Fullnodes omit it.
	EVMRPC     utils.Option[URL]   `json:"evmrpc,omitzero"`
	Validators []AutobahnValidator `json:"validators"`
	// PersistentStateDir is the on-disk root for Autobahn's durable state
	// (Giga storage, BlockDB, hashvault, epoch snapshots, and the validator's
	// consensus persister, each in a subdirectory). A relative path is
	// resolved against the node's home dir. Required: every Autobahn node
	// runs on on-disk storage.
	PersistentStateDir string            `json:"persistent_state_dir"`
	DialInterval       jsonutil.Duration `json:"dial_interval"`
	// MaxInboundFullnodePeers caps concurrent inbound block-sync from
	// non-committee peers, applied on both validators and fullnodes (relay
	// fullnodes serving downstream block-sync are subject to the same
	// cap). Absent ⇒ DefaultMaxInboundFullnodePeers. Some(0) ⇒ reject every
	// inbound fullnode that is neither in p2p.persistent-peers nor in p2p.blocksync-peers.
	MaxInboundFullnodePeers utils.Option[uint64] `json:"max_inbound_fullnode_peers,omitzero"`
	// MaxConcurrentCheckTx caps the number of CheckTx calls the local mempool
	// runs concurrently for incoming broadcast_tx requests, so that ingest
	// cannot starve the consensus and data loops of CPU.
	// Absent ⇒ half of GOMAXPROCS (at least 1).
	MaxConcurrentCheckTx utils.Option[uint64] `json:"max_concurrent_check_tx,omitzero"`
	// PQCertsDir holds the validators' PQ certificates on a chain whose genesis sets pq_root_key. File
	// <validator key in hex>.hex has one hex certificate a line. A relative path is resolved against the
	// directory of this file.
	PQCertsDir string `json:"pq_certs_dir,omitempty"`
	// PQSchedule gives the PQ scheme that validators sign with from an epoch on. Its first entry is for epoch 0.
	// Every node needs a new entry, and every validator a certificate for its scheme, before the epoch starts.
	// Empty means the one scheme that the certificates are for.
	PQSchedule []PQScheduleEntry `json:"pq_schedule,omitempty"`
	// PQNodeKeys pins the PQ keys of p2p nodes, by node key. The value is the hash a node logs at startup.
	PQNodeKeys map[atypes.NodePublicKey]atypes.PQNodeKeyHash `json:"pq_node_keys,omitempty"`
}

// PQScheduleEntry is one entry of AutobahnFileConfig.PQSchedule.
type PQScheduleEntry struct {
	Epoch  uint64 `json:"epoch"`
	Scheme string `json:"scheme"` // ML-DSA-44, ML-DSA-65 or ML-DSA-87
}

// DefaultMaxInboundFullnodePeers is the built-in cap used when
// AutobahnFileConfig.MaxInboundFullnodePeers is absent. Peers in
// p2p.persistent-peers and p2p.blocksync-peers do not consume it.
const DefaultMaxInboundFullnodePeers = 10

// Validate performs basic validation of the autobahn file config.
func (fc *AutobahnFileConfig) Validate() error {
	if len(fc.Validators) == 0 {
		return errors.New("validators must not be empty")
	}
	if endpoint, ok := fc.EVMRPC.Get(); ok {
		if endpoint.URL == nil {
			return errors.New("evmrpc URL is missing")
		}
		if err := utils.CheckRPCURL(*endpoint.URL); err != nil {
			return fmt.Errorf("evmrpc: %w", err)
		}
	}
	if fc.DialInterval <= 0 {
		return errors.New("dial_interval must be > 0")
	}
	if v, ok := fc.MaxConcurrentCheckTx.Get(); ok && (v == 0 || v > math.MaxInt32) {
		return fmt.Errorf("max_concurrent_check_tx must be in 1..%d when set", math.MaxInt32)
	}
	if fc.PersistentStateDir == "" {
		return errors.New("persistent_state_dir must not be empty")
	}
	return nil
}
