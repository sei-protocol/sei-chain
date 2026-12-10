package p2p

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

const defaultPort uint16 = 26657

var (
	// stringHasScheme tries to detect URLs with schemes. It looks for a : before a / (if any).
	stringHasScheme = func(str string) bool {
		return strings.Contains(str, "://")
	}

	// reSchemeIsHost tries to detect URLs where the scheme part is instead a
	// hostname, i.e. of the form "host:80/path" where host: is a hostname.
	reSchemeIsHost = regexp.MustCompile(`^[^/:]+:\d+(/|$)`)
)

// NodeAddress is a node address URL. It differs from a transport Endpoint in
// that it contains the node's ID, and that the hostname migth be either an IP or a DNS address.
type NodeAddress struct {
	NodeID   types.NodeID
	HostPort tcp.HostPort
}

// ParsePexAddrs parses at most MaxPexAddrs addresses, skipping invalid entries.
func ParsePexAddrs(raw []string) ([]NodeAddress, error) {
	// Verify that the address list does not exceed the safety limit before filtering entries.
	if len(raw) > MaxPexAddrs {
		return nil, fmt.Errorf("too many PEX addresses (%d > %d)", len(raw), MaxPexAddrs)
	}
	addrs := make([]NodeAddress, 0, len(raw))
	for _, value := range raw {
		addr, err := ParseNodeAddress(value)
		if err != nil {
			// Older peers can advertise hostnames longer than 253 bytes that still fit
			// the handshake wire limit. Skip those entries so valid addresses in the
			// same batch are usable and the peer stays connected.
			// TODO: Remove this tolerance when every supported peer version enforces
			// the hostname limit before advertising PEX addresses, including cached ones.
			continue
		}
		addrs = append(addrs, addr)
	}
	return addrs, nil
}

// ParseNodeAddress parses a node address URL into a NodeAddress, normalizing
// and validating it.
func ParseNodeAddress(urlString string) (NodeAddress, error) {
	// url.Parse requires a scheme, so if it fails to parse a scheme-less URL
	// we try to apply a default scheme.
	url, err := url.Parse(urlString)
	if (err != nil || url.Scheme == "") &&
		(!stringHasScheme(urlString) || reSchemeIsHost.MatchString(urlString)) {
		url, err = url.Parse("mconn://" + urlString)
	}
	if err != nil {
		return NodeAddress{}, fmt.Errorf("invalid node address %q: %w", urlString, err)
	}

	address := NodeAddress{}

	// Otherwise, just parse a normal networked URL.
	if url.User != nil {
		address.NodeID = types.NodeID(strings.ToLower(url.User.Username()))
	}

	address.HostPort.Hostname = url.Hostname()

	if portString := url.Port(); portString != "" {
		port64, err := strconv.ParseUint(portString, 10, 16)
		if err != nil {
			return NodeAddress{}, fmt.Errorf("invalid port %q: %w", url.Port(), err)
		}
		address.HostPort.Port = uint16(port64)
	}
	// For some reasons, missing or 0 port on parsing is interpretented as the default port.
	if address.HostPort.Port == 0 {
		address.HostPort.Port = defaultPort
	}
	return address, address.Validate()
}

// Resolve resolves a NodeAddress into a set of Endpoints, by expanding
// out a DNS hostname to IP addresses.
func (a NodeAddress) Resolve(ctx context.Context) ([]Endpoint, error) {
	// LookIP for some reason returns IPv6-embedded addresses.
	addrs, err := a.HostPort.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	endpoints := make([]Endpoint, len(addrs))
	for i, addr := range addrs {
		endpoints[i] = Endpoint{netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())}
	}
	return endpoints, nil
}

// String formats the address as a URL string.
func (a NodeAddress) String() string {
	u := url.URL{Scheme: "mconn"}
	if a.NodeID != "" {
		u.User = url.User(string(a.NodeID))
	}
	if a.HostPort.Port > 0 {
		u.Host = net.JoinHostPort(a.HostPort.Hostname, strconv.Itoa(int(a.HostPort.Port)))
	} else {
		u.Host = a.HostPort.Hostname
	}
	return strings.TrimPrefix(u.String(), "//")
}

// Validate validates a NodeAddress.
func (a NodeAddress) Validate() error {
	if a.NodeID == "" {
		return errors.New("no peer ID")
	}
	if err := a.NodeID.Validate(); err != nil {
		return fmt.Errorf("invalid peer ID: %w", err)
	}
	return a.HostPort.Verify()
}
