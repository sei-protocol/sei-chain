package p2p

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"golang.org/x/time/rate"

	"github.com/sei-protocol/sei-chain/giga/apphash/builder"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/producer"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

<<<<<<< HEAD
type GigaNodeAddr struct {
	Key      atypes.NodePublicKey
	HostPort tcp.HostPort
}

func (a GigaNodeAddr) String() string {
	return fmt.Sprintf("%v@%v", a.Key, a.HostPort)
}

=======
>>>>>>> wen/validator-discovery-main
// GigaRouterCommonConfig is the slice of giga config shared by both
// validator and fullnode constructors.
type GigaRouterCommonConfig struct {
	DialInterval     time.Duration
	HandshakeTimeout utils.Option[time.Duration]
	ValidatorAddrs   map[atypes.PublicKey]atypes.ValidatorAddr
	// PersistentStateDir is the absolute on-disk root for durable state
	// (BlockDB, epoch snapshots, and the validator's consensus persister in
	// sibling subdirs). Required and must already exist.
	PersistentStateDir string
	// App is the application the blocks run on. The router reads its committed
	// height and validator set, and NewGigaValidatorRouter passes it to the
	// producer's mempool.
	App *abevm.Proxy
	// AppHashBuilder is the source of every Autobahn application hash. The
	// storage manager owns it. The router reads each executed block's app hash
	// from it.
	AppHashBuilder builder.AppHashBuilder
	// MaxInboundFullnodePeers caps inbound block-sync from non-committee
	// peers outside PersistentPeerIDs. 0 rejects every such peer; a positive
	// value caps at n, up to maxInboundFullnodePeers.
	MaxInboundFullnodePeers int
	// PersistentPeerIDs are node IDs from p2p.persistent-peers and
	// p2p.blocksync-peers. They do not consume MaxInboundFullnodePeers.
	PersistentPeerIDs map[types.NodeID]struct{}

	// AllowLocalAddrs permits loopback and link-local EVM RPC URLs in tests.
	AllowLocalAddrs bool
}

// GigaValidatorConfig configures a committee-member GigaRouter.
type GigaValidatorConfig struct {
	GigaRouterCommonConfig
	ValidatorKey    atypes.SecretKey
	EVMRPC          url.URL
	ViewTimeout     func(atypes.View) time.Duration
	ProposalTimeout time.Duration
	// MinRoadBlockInterval is the minimum interval between consensus instances; zero means unlimited.
	MinRoadBlockInterval time.Duration
	Producer             *producer.Config
}

// Verify checks the shared Giga router configuration.
func (cfg *GigaRouterCommonConfig) Verify() error {
	if cfg.DialInterval <= 0 {
		return fmt.Errorf("GigaRouterCommonConfig.DialInterval = %v, want > 0", cfg.DialInterval)
	}
	if timeout, ok := cfg.HandshakeTimeout.Get(); ok && timeout <= 0 {
		return fmt.Errorf("GigaRouterCommonConfig.HandshakeTimeout = %v, want > 0", timeout)
	}
	if cfg.MaxInboundFullnodePeers < 0 || cfg.MaxInboundFullnodePeers > maxInboundFullnodePeers {
		return fmt.Errorf("GigaRouterCommonConfig.MaxInboundFullnodePeers = %v, want 0..%v", cfg.MaxInboundFullnodePeers, maxInboundFullnodePeers)
	}
	if cfg.PersistentStateDir == "" {
		return errors.New("GigaRouterCommonConfig.PersistentStateDir is required")
	}
	return nil
}

// Verify checks the validator and shared Giga router configuration.
func (cfg *GigaValidatorConfig) Verify() error {
	if err := cfg.GigaRouterCommonConfig.Verify(); err != nil {
		return err
	}
	validatorKey := cfg.ValidatorKey.Public()
	self, ok := cfg.ValidatorAddrs[validatorKey]
	if !ok {
		return fmt.Errorf("local validator %v has no configured giga address", validatorKey)
	}
	if err := utils.CheckRPCURL(cfg.EVMRPC); err != nil {
		return fmt.Errorf("local validator %v evmrpc: %w", validatorKey, err)
	}
<<<<<<< HEAD
	selfAddr := NodeAddress{NodeID: types.NodeIDFromPubKey(self.Key), HostPort: self.HostPort}
=======
	selfAddr := NodeAddress{NodeID: giga.NodeIDOf(self.NodeKey), Hostname: self.HostPort.Hostname, Port: self.HostPort.Port}
>>>>>>> wen/validator-discovery-main
	// An invalid local address makes every peer reject our giga claim.
	if err := selfAddr.Validate(); err != nil {
		return fmt.Errorf("local validator %v address: %w", validatorKey, err)
	}
	// Peers reject an announcement whose hostname is over the limit, which closes the connection.
	if n := len(self.HostPort.Hostname); n > atypes.MaxHostnameLen {
		return fmt.Errorf("local validator %v hostname is %d bytes, want <= %d", validatorKey, n, atypes.MaxHostnameLen)
	}
	if cfg.ProposalTimeout <= 0 {
		return fmt.Errorf("GigaValidatorConfig.ProposalTimeout = %v, want > 0", cfg.ProposalTimeout)
	}
	if cfg.MinRoadBlockInterval < 0 {
		return fmt.Errorf("GigaValidatorConfig.MinRoadBlockInterval = %v, want >= 0", cfg.MinRoadBlockInterval)
	}
	maxRate := rate.Every(cfg.MinRoadBlockInterval)
	if !(0 < maxRate && maxRate <= rate.Inf) {
		return fmt.Errorf("maxRate must be positive and finite (or rate.Inf), got %v", maxRate)
	}
	return nil
}

// GigaRouter runs an Autobahn node and provides its shared services.
type GigaRouter interface {
	Run(ctx context.Context) error
	Common() *GigaRouterCommon
}
