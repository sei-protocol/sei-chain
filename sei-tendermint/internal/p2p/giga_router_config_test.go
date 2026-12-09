package p2p

import (
	"net/url"
	"strings"
	"testing"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/producer"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

func testGigaCommonConfig(t testing.TB, app *abevm.Proxy) GigaRouterCommonConfig {
	t.Helper()
	return GigaRouterCommonConfig{DialInterval: time.Second, PersistentStateDir: t.TempDir(), App: app, AppHashBuilder: newPublishingAppHashBuilder()}
}

func testGigaValidatorConfig(t testing.TB, rng utils.Rng) (*GigaValidatorConfig, atypes.NodeSecretKey) {
	t.Helper()
	key := makeKey(rng)
	validator := atypes.GenSecretKey(rng)
	cfg := &GigaValidatorConfig{
		GigaRouterCommonConfig: testGigaCommonConfig(t, abevm.NewProxy(newTestApp(testAppStateJSON(rng)))),
		ValidatorKey:           validator, EVMRPC: testEVMRPCURL(),
		ViewTimeout: func(atypes.View) time.Duration { return time.Hour }, ProposalTimeout: time.Hour,
		MinRoadBlockInterval: 50 * time.Millisecond, Producer: &producer.Config{},
	}
	cfg.ValidatorAddrs = map[atypes.PublicKey]atypes.ValidatorAddr{validator.Public(): {NodeKey: key.Public(), HostPort: tcp.HostPort{Hostname: "validator.example.com", Port: 26656}}}
	return cfg, key
}

func TestGigaRouterCommonConfigVerify(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*GigaRouterCommonConfig)
	}{
		{"zero dial interval", func(c *GigaRouterCommonConfig) { c.DialInterval = 0 }},
		{"negative dial interval", func(c *GigaRouterCommonConfig) { c.DialInterval = -time.Second }},
		{"zero handshake timeout", func(c *GigaRouterCommonConfig) { c.HandshakeTimeout = utils.Some(time.Duration(0)) }},
		{"negative peer cap", func(c *GigaRouterCommonConfig) { c.MaxInboundFullnodePeers = -1 }},
		{"excessive peer cap", func(c *GigaRouterCommonConfig) { c.MaxInboundFullnodePeers = maxInboundFullnodePeers + 1 }},
		{"missing directory", func(c *GigaRouterCommonConfig) { c.PersistentStateDir = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := utils.TestRng()
			cfg, key := testGigaValidatorConfig(t, rng)
			require.NoError(t, cfg.Verify())
			tc.change(&cfg.GigaRouterCommonConfig)
			require.Error(t, cfg.GigaRouterCommonConfig.Verify())
			require.Error(t, cfg.Verify())
			_, err := NewGigaFullnodeRouter(&cfg.GigaRouterCommonConfig, key, nil, nil)
			require.Error(t, err)
			_, err = NewGigaValidatorRouter(cfg, key, nil, nil)
			require.Error(t, err)
		})
	}
}

func TestGigaValidatorConfigVerify(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*GigaValidatorConfig)
	}{
		{"negative road interval", func(c *GigaValidatorConfig) { c.MinRoadBlockInterval = -time.Second }},
		{"zero proposal timeout", func(c *GigaValidatorConfig) { c.ProposalTimeout = 0 }},
		{"negative proposal timeout", func(c *GigaValidatorConfig) { c.ProposalTimeout = -time.Second }},
		{"missing local validator", func(c *GigaValidatorConfig) { delete(c.ValidatorAddrs, c.ValidatorKey.Public()) }},
		{"invalid rpc url", func(c *GigaValidatorConfig) { c.EVMRPC = url.URL{} }},
		{"overlong local hostname", func(c *GigaValidatorConfig) {
			addr := c.ValidatorAddrs[c.ValidatorKey.Public()]
			addr.HostPort.Hostname = strings.Repeat("a", atypes.MaxHostnameLen+1)
			c.ValidatorAddrs[c.ValidatorKey.Public()] = addr
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := utils.TestRng()
			cfg, key := testGigaValidatorConfig(t, rng)
			require.NoError(t, cfg.Verify())
			tc.change(cfg)
			require.NoError(t, cfg.GigaRouterCommonConfig.Verify())
			require.Error(t, cfg.Verify())
			_, err := NewGigaValidatorRouter(cfg, key, nil, nil)
			require.Error(t, err)
		})
	}
	t.Run("unlimited rate", func(t *testing.T) {
		rng := utils.TestRng()
		cfg, _ := testGigaValidatorConfig(t, rng)
		cfg.MinRoadBlockInterval = 0
		require.NoError(t, cfg.Verify())
	})
}
