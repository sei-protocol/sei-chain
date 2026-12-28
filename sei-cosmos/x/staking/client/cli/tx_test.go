package cli

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
)

func TestPrepareConfigForTxCreateValidator(t *testing.T) {
	chainID := "chainID"
	ip := "1.1.1.1"
	nodeID := "nodeID"
	privKey := ed25519.GenPrivKey()
	valPubKey := privKey.PubKey()
	moniker := "DefaultMoniker"
	mkTxValCfg := func(amount, commission, commissionMax, commissionMaxChange, minSelfDelegation string) TxCreateValidatorConfig {
		return TxCreateValidatorConfig{
			IP:                      ip,
			P2PPort:                 "26656",
			ChainID:                 chainID,
			NodeID:                  nodeID,
			PubKey:                  valPubKey,
			Moniker:                 moniker,
			Amount:                  amount,
			CommissionRate:          commission,
			CommissionMaxRate:       commissionMax,
			CommissionMaxChangeRate: commissionMaxChange,
			MinSelfDelegation:       minSelfDelegation,
		}
	}

	tests := []struct {
		name        string
		fsModify    func(fs *pflag.FlagSet)
		expectedCfg TxCreateValidatorConfig
	}{
		{
			name:        "all defaults",
			fsModify:    func(fs *pflag.FlagSet) {},
			expectedCfg: mkTxValCfg(defaultAmount, "0.1", "0.2", "0.01", "1"),
		}, {
			name: "Custom amount",
			fsModify: func(fs *pflag.FlagSet) {
				fs.Set(FlagAmount, "2000usei")
			},
			expectedCfg: mkTxValCfg("2000usei", "0.1", "0.2", "0.01", "1"),
		}, {
			name: "Custom commission rate",
			fsModify: func(fs *pflag.FlagSet) {
				fs.Set(FlagCommissionRate, "0.54")
			},
			expectedCfg: mkTxValCfg(defaultAmount, "0.54", "0.2", "0.01", "1"),
		}, {
			name: "Custom commission max rate",
			fsModify: func(fs *pflag.FlagSet) {
				fs.Set(FlagCommissionMaxRate, "0.89")
			},
			expectedCfg: mkTxValCfg(defaultAmount, "0.1", "0.89", "0.01", "1"),
		}, {
			name: "Custom commission max change rate",
			fsModify: func(fs *pflag.FlagSet) {
				fs.Set(FlagCommissionMaxChangeRate, "0.55")
			},
			expectedCfg: mkTxValCfg(defaultAmount, "0.1", "0.2", "0.55", "1"),
		},
		{
			name: "Custom min self delegations",
			fsModify: func(fs *pflag.FlagSet) {
				fs.Set(FlagMinSelfDelegation, "0.33")
			},
			expectedCfg: mkTxValCfg(defaultAmount, "0.1", "0.2", "0.01", "0.33"),
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			fs, _ := CreateValidatorMsgFlagSet(ip)
			fs.String(flags.FlagName, "", "name of private key with which to sign the gentx")

			tc.fsModify(fs)

			cvCfg, err := PrepareConfigForTxCreateValidator(fs, moniker, nodeID, chainID, valPubKey)
			require.NoError(t, err)

			require.Equal(t, tc.expectedCfg, cvCfg)
		})
	}
}

func TestConsKeyGasDefault(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		gas      uint64
		simulate bool
	}{
		{name: "no --gas", gas: DefaultConsKeyGas},
		{name: "explicit --gas", args: []string{"--gas=123456"}, gas: 123456},
		{name: "--gas auto", args: []string{"--gas=auto"}, gas: 0, simulate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := NewActivateConsPubKeyCmd()
			require.NoError(t, cmd.Flags().Parse(tc.args))
			txf := consKeyTxFactory(client.Context{}, cmd.Flags())
			require.Equal(t, tc.gas, txf.Gas())
			require.Equal(t, tc.simulate, txf.SimulateAndExecute())
		})
	}
}
