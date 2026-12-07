// Package config defines sei.toml, the single configuration file of a seid node and client.
package config

import (
	"github.com/sei-protocol/sei-chain/admin"
	seiapp "github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/cosmosmetrics"
	evmrpcconfig "github.com/sei-protocol/sei-chain/evmrpc/config"
	giganodeconfig "github.com/sei-protocol/sei-chain/giga/config"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/executor/config"
	clientconfig "github.com/sei-protocol/sei-chain/sei-cosmos/client/config"
	srvconfig "github.com/sei-protocol/sei-chain/sei-cosmos/server/config"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	tmcfg "github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/x/evm/blocktest"
	"github.com/sei-protocol/sei-chain/x/evm/querier"
	"github.com/sei-protocol/sei-chain/x/evm/replay"
)

// ClientSection is the sei.toml table holding the client settings.
const ClientSection = "client"

// AppConfig is the application configuration: the SDK server config plus the Sei sections.
type AppConfig struct {
	srvconfig.Config

	StateCommit     seidbconfig.StateCommitConfig  `mapstructure:"state-commit"`
	StateStore      seidbconfig.StateStoreConfig   `mapstructure:"state-store"`
	ReceiptStore    seidbconfig.ReceiptStoreConfig `mapstructure:"receipt-store"`
	EVM             evmrpcconfig.Config            `mapstructure:"evm"`
	GigaExecutor    gigaconfig.Config              `mapstructure:"giga_executor"`
	Giga            giganodeconfig.Config          `mapstructure:"giga"`
	ETHReplay       replay.Config                  `mapstructure:"eth_replay"`
	ETHBlockTest    blocktest.Config               `mapstructure:"eth_block_test"`
	EvmQuery        querier.Config                 `mapstructure:"evm_query"`
	LightInvariance seiapp.LightInvarianceConfig   `mapstructure:"light_invariance"`
	Admin           admin.Config                   `mapstructure:"admin_server"`
	CosmosMetrics   cosmosmetrics.Config           `mapstructure:"cosmos_metrics"`
}

// NewAppConfig returns an AppConfig with the given server and EVM config and default Sei sections.
func NewAppConfig(baseConfig *srvconfig.Config, evmConfig evmrpcconfig.Config) AppConfig {
	return AppConfig{
		Config:          *baseConfig,
		StateCommit:     seidbconfig.DefaultStateCommitConfig(),
		StateStore:      seidbconfig.DefaultStateStoreConfig(),
		ReceiptStore:    seidbconfig.DefaultReceiptStoreConfig(),
		EVM:             evmConfig,
		GigaExecutor:    gigaconfig.DefaultConfig,
		Giga:            giganodeconfig.DefaultConfig,
		ETHReplay:       replay.DefaultConfig,
		ETHBlockTest:    blocktest.DefaultConfig,
		EvmQuery:        querier.DefaultConfig,
		LightInvariance: seiapp.DefaultLightInvarianceConfig,
		Admin:           admin.DefaultConfig,
		CosmosMetrics:   cosmosmetrics.DefaultConfig,
	}
}

// SeidConfig is the full configuration of a seid node and client, as held in sei.toml.
type SeidConfig struct {
	Tendermint *tmcfg.Config
	App        AppConfig
	Client     clientconfig.ClientConfig
}

// DefaultSeidConfig returns the Tendermint, server, Sei and client defaults.
func DefaultSeidConfig() *SeidConfig {
	return &SeidConfig{
		Tendermint: tmcfg.DefaultConfig(),
		App:        NewAppConfig(srvconfig.DefaultConfig(), evmrpcconfig.DefaultConfig),
		Client:     clientconfig.DefaultClientConfig(),
	}
}
