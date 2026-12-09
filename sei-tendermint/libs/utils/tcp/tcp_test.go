package tcp

import (
	"context"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp/pb"
)

func TestTestReservePort(t *testing.T) {
	for _, ip := range utils.Slice(
		IPv4Loopback(),
		netip.IPv4Unspecified(),
		netip.IPv6Loopback(),
		netip.IPv6Unspecified(),
	) {
		t.Run(ip.String(), func(t *testing.T) {
			addr := TestReservePort(ip)
			for i := range 5 {
				t.Logf("iteration %v - reserved port should be reopenable", i)
				err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
					t.Logf("open listener on %v", addr)
					l, err := Listen(addr)
					if err != nil {
						return fmt.Errorf("Listen(): %v", err)
					}
					t.Log("try to open duplicate listener (should fail)")
					if _, err = Listen(addr); err != nil {
						t.Logf("opening duplicate listener failed with: %v", err)
					} else {
						l.Close()
						return fmt.Errorf("duplicate listener created, while it should error")
					}
					t.Log("spawn task accepting connections")
					s.SpawnBg(func() error {
						for {
							conn, err := l.AcceptOrClose(ctx)
							if err != nil {
								return utils.IgnoreCancel(err)
							}
							defer conn.Close()
						}
					})
					t.Log("dial a bunch of connections")
					for range 3 {
						conn, err := Dial(ctx, addr)
						if err != nil {
							return fmt.Errorf("Dial(): %w", err)
						}
						defer conn.Close()
					}
					t.Log("connections established")
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestHostPortValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		addr  HostPort
		valid bool
	}{
		{"hostname", HostPort{Hostname: "example.com", Port: 26656}, true},
		{"ipv6", HostPort{Hostname: "::1", Port: 1}, true},
		{"maximum values", HostPort{Hostname: strings.Repeat("h", MaxHostnameLen), Port: math.MaxUint16}, true},
		{"empty hostname", HostPort{Port: 26656}, false},
		{"long hostname", HostPort{Hostname: strings.Repeat("h", MaxHostnameLen+1), Port: 26656}, false},
		{"hostname byte limit", HostPort{Hostname: strings.Repeat("é", MaxHostnameLen/2+1), Port: 26656}, false},
		{"zero port", HostPort{Hostname: "example.com"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.addr.Verify()
			if tc.valid {
				require.NoError(t, err)
				parsed, err := ParseHostPort(tc.addr.String())
				require.NoError(t, err)
				require.Equal(t, tc.addr, parsed)
			} else {
				require.Error(t, err)
				_, err := ParseHostPort(tc.addr.String())
				require.Error(t, err)
				_, err = tc.addr.Resolve(t.Context())
				require.Error(t, err)
			}
		})
	}
}

func TestHostPortResolve(t *testing.T) {
	for _, addr := range []netip.AddrPort{
		netip.AddrPortFrom(IPv4Loopback(), 26656),
		netip.AddrPortFrom(netip.IPv6Loopback(), 26656),
	} {
		t.Run(addr.String(), func(t *testing.T) {
			hp := HostPort{Hostname: addr.Addr().String(), Port: addr.Port()}
			resolved, err := hp.Resolve(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, len(resolved))
			require.Equal(t, addr.Addr(), resolved[0].Addr().Unmap())
			require.Equal(t, addr.Port(), resolved[0].Port())
		})
	}
}

func TestHostPortConvRoundTrips(t *testing.T) {
	for _, hp := range []HostPort{
		{Hostname: "example.com", Port: 26656},
		{Hostname: "127.0.0.1", Port: 1},
		{Hostname: "::1", Port: math.MaxUint16},
		{Hostname: strings.Repeat("h", MaxHostnameLen), Port: math.MaxUint16},
	} {
		require.NoError(t, HostPortConv.Test(hp))
	}
}

func TestHostPortConvRejectsInvalidFields(t *testing.T) {
	valid := HostPortConv.Encode(HostPort{Hostname: "example.com", Port: 26656})
	for name, mutate := range map[string]func(*pb.HostPort){
		"missing hostname": func(p *pb.HostPort) { p.Hostname = nil },
		"missing port":     func(p *pb.HostPort) { p.Port = nil },
		"empty hostname":   func(p *pb.HostPort) { p.Hostname = new("") },
		"long hostname":    func(p *pb.HostPort) { p.Hostname = new(strings.Repeat("h", MaxHostnameLen+1)) },
		"zero port":        func(p *pb.HostPort) { p.Port = new(uint32(0)) },
		"overflow port":    func(p *pb.HostPort) { p.Port = new(uint32(math.MaxUint16 + 1)) },
		"maximum port":     func(p *pb.HostPort) { p.Port = new(uint32(math.MaxUint32)) },
	} {
		t.Run(name, func(t *testing.T) {
			p := protoutils.Clone(valid)
			mutate(p)
			_, err := HostPortConv.Decode(p)
			require.Error(t, err)
		})
	}
}
