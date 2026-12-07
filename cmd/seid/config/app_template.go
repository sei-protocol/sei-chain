package config

import (
	"github.com/sei-protocol/sei-chain/admin"
	"github.com/sei-protocol/sei-chain/cosmosmetrics"
	evmrpcconfig "github.com/sei-protocol/sei-chain/evmrpc/config"
	giganodeconfig "github.com/sei-protocol/sei-chain/giga/config"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/executor/config"
	srvconfig "github.com/sei-protocol/sei-chain/sei-cosmos/server/config"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
)

// AppTemplate renders an AppConfig as app.toml.
const AppTemplate = srvconfig.ManualConfigTemplate +
	seidbconfig.StateCommitConfigTemplate +
	seidbconfig.StateStoreConfigTemplate +
	seidbconfig.ReceiptStoreConfigTemplate +
	evmrpcconfig.ConfigTemplate +
	gigaconfig.ConfigTemplate +
	giganodeconfig.ConfigTemplate +
	admin.ConfigTemplate +
	cosmosmetrics.ConfigTemplate +
	srvconfig.AutoManagedConfigTemplate + `
###############################################################################
###                     ETH Replay Configuration (Auto-managed)             ###
###############################################################################

[eth_replay]
eth_replay_enabled = {{ .ETHReplay.Enabled }}
eth_rpc = "{{ .ETHReplay.EthRPC }}"
eth_data_dir = "{{ .ETHReplay.EthDataDir }}"
eth_replay_contract_state_checks = {{ .ETHReplay.ContractStateChecks }}

###############################################################################
###                   ETH Block Test Configuration (Auto-managed)           ###
###############################################################################

[eth_blocktest]
eth_blocktest_enabled = {{ .ETHBlockTest.Enabled }}
eth_blocktest_test_data_path = "{{ .ETHBlockTest.TestDataPath }}"

###############################################################################
###                    EVM Query Configuration (Auto-managed)               ###
###############################################################################

[evm_query]
evm_query_gas_limit = {{ .EvmQuery.GasLimit }}

###############################################################################
###                 Light Invariance Configuration (Auto-managed)           ###
###############################################################################

[light_invariance]
supply_enabled = {{ .LightInvariance.SupplyEnabled }}
`
