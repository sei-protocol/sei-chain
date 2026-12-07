package cmd

import seidconfig "github.com/sei-protocol/sei-chain/cmd/seid/config"

// CustomAppConfig is the app.toml configuration.
type CustomAppConfig = seidconfig.AppConfig

// NewCustomAppConfig returns a CustomAppConfig with the given server and EVM config and default Sei sections.
var NewCustomAppConfig = seidconfig.NewAppConfig
