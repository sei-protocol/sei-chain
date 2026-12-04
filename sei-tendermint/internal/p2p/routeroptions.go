package p2p

import (
	"fmt"
	"time"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
	"golang.org/x/time/rate"
)

type DialFailuresError struct {
	Failures uint32
	Address  types.NodeID
}

func (e DialFailuresError) Error() string {
	return fmt.Sprintf("dialing failed %d times will not retry for address=%s, deleting peer", e.Failures, e.Address)
}

// PeerStatus is a peer status.
//
// The peer manager has many more internal states for a peer (e.g. dialing,
// connected, evicting, and so on), which are tracked separately. PeerStatus is
// for external use outside of the peer manager.
type PeerStatus string

const (
	PeerStatusUp   PeerStatus = "up"   // connected and ready
	PeerStatusDown PeerStatus = "down" // disconnected
)

// RouterOptions specifies options for a PeerManager.
type RouterOptions struct {
	// SelfAddress is the address that will be advertised to peers for them to dial back to us.
	SelfAddress utils.Option[NodeAddress]

	// Whether node should participate in peer exchange during handshake.
	// TODO(gprusak): the real intent behind disabling pex (on handshake and in general),
	// is to prevent node from connecting to random peers.
	// We should deprecate the "pex" flag in favor of setting "MaxConnected" to 0.
	// TODO(gprusak): currently PEX is a separate reactor, while it should rather be
	// a property of the router. To fix that, the whole pex package would have to be merged
	// into p2p package (kinda ugly), or we would have to break the p2p package
	// (it is getting large anyway) but thats a major refactor.
	PexOnHandshake bool

	// Giga, if Some, is the already-constructed GigaRouter the Router
	// should attach. Setup-side code (node/setup.go) opens BlockDB via
	// BuildDataState, then picks NewGigaValidatorRouter or
	// NewGigaFullnodeRouter based on cfg.Mode. BlockDB lifecycle is owned
	// by nodeImpl, not the Router.
	Giga utils.Option[GigaRouter]

	// SigDomain is the signing domain of the chain, under which the Router checks the Giga validator
	// claim of a peer. It must not be empty, and it must equal the signing domain of the data state of
	// Giga when Giga is present.
	SigDomain atypes.SigDomain

	// Local endpoint to listen for p2p connections on.
	// SelfAddress should point to this endpoint.
	Endpoint Endpoint

	// MaxIncomingConnectionAttempts rate limits the number of incoming connection
	// attempts per IP address. Defaults to 100.
	MaxIncomingConnectionAttempts utils.Option[uint]

	// IncomingConnectionWindow describes how often an IP address
	// can attempt to create a new connection. Defaults to 100ms.
	IncomingConnectionWindow utils.Option[time.Duration]

	// MaxDialRate limits the rate at which router is dialing peers.
	MaxDialRate rate.Limit

	// MaxAcceptRate limits the sustained rate at which router is accepting TCP
	// connections; the limiter's burst is MaxConcurrentAccepts. Required — the
	// default lives on the `accept-interval` config key, not here, and Validate
	// rejects a zero value rather than letting a construction site inherit a rate
	// too low to drain the listen backlog.
	MaxAcceptRate rate.Limit

	// ResolveTimeout is the timeout for resolving NodeAddress URLs.
	ResolveTimeout utils.Option[time.Duration]

	// DialTimeout is the timeout for dialing a peer.
	DialTimeout utils.Option[time.Duration]

	// HandshakeTimeout is the timeout for handshaking with a peer.
	HandshakeTimeout utils.Option[time.Duration]

	// List of peers to be added to the peer store on startup.
	BootstrapPeers []NodeAddress

	// PersistentPeers are peers that we want to maintain persistent connections to.
	// We will not preserve any addresses different than those specified in the config,
	// since they are forgeable.
	PersistentPeers []NodeAddress

	// Peers which we will unconditionally accept connections from.
	UnconditionalPeers []types.NodeID

	// Only include those peers for block sync.
	// These are also unconditional peers.
	// If empty, all peers are used for block sync.
	BlockSyncPeers []types.NodeID

	// PrivatePeerIDs defines a set of NodeID objects which the PEX reactor will
	// consider private and never gossip.
	PrivatePeers []types.NodeID

	// MaxInbound is the maximum number of inbound connections.
	// Persistent and unconditional connections are not counted towards this limit.
	// Defaults to 40.
	MaxInbound utils.Option[int]

	// MaxOutbound is the maximum number of outbound connections.
	// Persistent and unconditional connections are not counted towards this limit.
	// Defaults to 20.
	MaxOutbound utils.Option[int]

	// MaxConncurrentAccepts limites the number of concurrent inbound connection handshakes.
	// Defaults to 10.
	MaxConcurrentAccepts utils.Option[int]

	// Per-connection config.
	Connection conn.MConnConfig

	// Frequency of dumping connected peers list to the db.
	// Defaults to 10s.
	PeerStoreInterval utils.Option[time.Duration]
}

func (o *RouterOptions) maxAccepts() int  { return o.MaxConcurrentAccepts.Or(10) }
func (o *RouterOptions) maxOutbound() int { return o.MaxOutbound.Or(20) }
func (o *RouterOptions) maxInbound() int  { return o.MaxInbound.Or(40) }

func (o *RouterOptions) peerStoreInterval() time.Duration {
	return o.PeerStoreInterval.Or(10 * time.Second)
}

// Validate validates the options.
func (o *RouterOptions) Validate() error {
	if o.MaxDialRate <= 0 {
		return fmt.Errorf("MaxDialRate = %v, want > 0", o.MaxDialRate)
	}
	if o.MaxAcceptRate <= 0 {
		return fmt.Errorf("MaxAcceptRate = %v, want > 0", o.MaxAcceptRate)
	}
	if err := o.SigDomain.Validate(); err != nil {
		return fmt.Errorf("SigDomain: %w", err)
	}
	if giga, ok := o.Giga.Get(); ok {
		if want := giga.Common().data.SigDomain(); o.SigDomain != want {
			return fmt.Errorf("SigDomain = %v, want %v, the signing domain of the Giga data state", o.SigDomain, want)
		}
	}
	for _, addr := range o.BootstrapPeers {
		if err := addr.Validate(); err != nil {
			return fmt.Errorf("invalid BoodstrapPeer address %v: %w", addr, err)
		}
	}
	for _, addr := range o.PersistentPeers {
		if err := addr.Validate(); err != nil {
			return fmt.Errorf("invalid PersistentPeer address %v: %w", addr, err)
		}
	}
	for _, id := range o.BlockSyncPeers {
		if err := id.Validate(); err != nil {
			return fmt.Errorf("invalid block sync peer ID %q: %w", id, err)
		}
	}
	for _, id := range o.UnconditionalPeers {
		if err := id.Validate(); err != nil {
			return fmt.Errorf("invalid unconditional peer ID %q: %w", id, err)
		}
	}
	for _, id := range o.PrivatePeers {
		if err := id.Validate(); err != nil {
			return fmt.Errorf("invalid private peer ID %q: %w", id, err)
		}
	}
	return nil
}

func (o *RouterOptions) maxDialRate() rate.Limit {
	return o.MaxDialRate
}

func (o *RouterOptions) maxAcceptRate() rate.Limit {
	return o.MaxAcceptRate
}

func (o *RouterOptions) incomingConnectionWindow() time.Duration {
	return o.IncomingConnectionWindow.Or(100 * time.Millisecond)
}

func (o *RouterOptions) maxIncomingConnectionAttempts() uint {
	return o.MaxIncomingConnectionAttempts.Or(100)
}
