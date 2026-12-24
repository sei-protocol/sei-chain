package server

// DONTCOVER

import (
	"context"
	"errors"
	"fmt"
	"os"

	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	pvm "github.com/sei-protocol/sei-chain/sei-tendermint/privval"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/types"
	tversion "github.com/sei-protocol/sei-chain/sei-tendermint/version"
	"github.com/spf13/cobra"
	yaml "gopkg.in/yaml.v2"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

// ShowNodeIDCmd - ported from Tendermint, dump node ID to stdout
func ShowNodeIDCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show-node-id",
		Short: "Show this node's ID",
		RunE: func(cmd *cobra.Command, args []string) error {
			serverCtx := GetServerContextFromCmd(cmd)
			cfg := serverCtx.Config

			nodeKey, err := tmproto.LoadNodeKey(cfg.NodeKeyFile())
			if err != nil {
				return err
			}
			fmt.Println(nodeKey.ID())
			return nil
		},
	}
}

// flagNext selects the next validator key in show-validator.
const flagNext = "next"

// flagKeyType is the key type flag of gen-next-validator-key, named as in gen-validator.
const flagKeyType = "key"

// ShowValidatorCmd - ported from Tendermint, show this node's validator info
func ShowValidatorCmd() *cobra.Command {
	cmd := cobra.Command{
		Use:   "show-validator",
		Short: "Show this node's tendermint validator info",
		RunE: func(cmd *cobra.Command, args []string) error {
			serverCtx := GetServerContextFromCmd(cmd)
			cfg := serverCtx.Config

			privValidator, err := pvm.LoadFilePV(cfg.PrivValidator.KeyFile(), cfg.PrivValidator.StateFile())
			if err != nil {
				return err
			}
			pk, err := privValidator.GetPubKey(context.Background())
			if err != nil {
				return err
			}
			if next, _ := cmd.Flags().GetBool(flagNext); next {
				nextKey, ok := privValidator.NextKey.Get()
				if !ok {
					return fmt.Errorf("no next validator key at %s", pvm.NextKeyFilePath(cfg.PrivValidator.KeyFile()))
				}
				pk = nextKey.PubKey
			}
			return printConsPubKey(cmd, pk)
		},
	}
	cmd.Flags().Bool(flagNext, false, "Show the next validator key instead of the current one")

	return &cmd
}

// GenNextValidatorKeyCmd generates the key this node's validator commits to
// next, and prints its public key.
func GenNextValidatorKeyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gen-next-validator-key",
		Short: "Generate the validator key to commit to next",
		Long: `Generate a key of type --key as this node's next validator key and print its
public key. Commit the validator to it with tx staking commit-cons-pub-key,
--key-file pointing at the next key file and --active-key-file at the current
one. A node that has the next key signs
with whichever key the validator set holds, so it needs no restart when the key
is activated, by tx staking activate-cons-pub-key or by a key transition.
Restart the node once after generating the key so it loads it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := GetServerContextFromCmd(cmd).Config
			keyType, _ := cmd.Flags().GetString(flagKeyType)
			key, err := pvm.GenNextFilePVKey(cfg.PrivValidator.KeyFile(), tmcrypto.KeyType(keyType))
			if err != nil {
				return err
			}
			return printConsPubKey(cmd, key.PubKey)
		},
	}
	cmd.Flags().String(flagKeyType, string(tmcrypto.KeyTypeMLDSA44), fmt.Sprintf("Key type, one of %v", tmcrypto.KeyTypes))
	return cmd
}

// PromoteNextValidatorKeyCmd makes this node's next validator key its key.
func PromoteNextValidatorKeyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "promote-next-validator-key",
		Short: "Replace the validator key with the next validator key",
		Long: `Replace this node's validator key file with its next validator key file,
keeping the replaced key file beside it with a _prev suffix; an existing _prev
file must be moved aside first. Run it with the
node stopped, once the next key is the validator's active key, so that a new
next key can be generated.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			keyFile := GetServerContextFromCmd(cmd).Config.PrivValidator.KeyFile()
			nextFile := pvm.NextKeyFilePath(keyFile)
			if _, err := os.Stat(nextFile); err != nil {
				return fmt.Errorf("no next validator key: %w", err)
			}
			prevFile := pvm.PrevKeyFilePath(keyFile)
			if _, err := os.Stat(prevFile); err == nil {
				return fmt.Errorf("%s already exists, move it aside first", prevFile)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := os.Rename(keyFile, prevFile); err != nil {
				return err
			}
			if err := os.Rename(nextFile, keyFile); err != nil {
				if restoreErr := os.Rename(prevFile, keyFile); restoreErr != nil {
					return fmt.Errorf("promoting %s: %w; the validator key is now %s, rename it back to %s", nextFile, err, prevFile, keyFile)
				}
				return fmt.Errorf("promoting %s: %w", nextFile, err)
			}
			cmd.Printf("Kept the replaced validator key as %s\n", prevFile)
			key, err := pvm.LoadFilePVKey(keyFile)
			if err != nil {
				return err
			}
			return key.Save()
		},
	}
}

// printConsPubKey prints pk as the JSON a consensus public key takes in transactions.
func printConsPubKey(cmd *cobra.Command, pk tmcrypto.PubKey) error {
	sdkPK, err := cryptocodec.FromTmPubKeyInterface(pk)
	if err != nil {
		return err
	}
	clientCtx := client.GetClientContextFromCmd(cmd)
	bz, err := clientCtx.Codec.MarshalInterfaceJSON(sdkPK)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(bz))
	return err
}

// ShowAddressCmd - show this node's validator address
func ShowAddressCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show-address",
		Short: "Shows this node's tendermint validator consensus address",
		RunE: func(cmd *cobra.Command, args []string) error {
			serverCtx := GetServerContextFromCmd(cmd)
			cfg := serverCtx.Config

			privValidator, err := pvm.LoadFilePV(cfg.PrivValidator.KeyFile(), cfg.PrivValidator.StateFile())
			if err != nil {
				return err
			}
			valConsAddr := (sdk.ConsAddress)(privValidator.GetAddress())
			fmt.Println(valConsAddr.String())
			return nil
		},
	}

	return cmd
}

// VersionCmd prints tendermint and ABCI version numbers.
func VersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print tendermint libraries' version",
		Long: `Print protocols' and libraries' version numbers
against which this app has been compiled.
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			bs, err := yaml.Marshal(&struct {
				Tendermint    string
				ABCI          string
				BlockProtocol uint64
				P2PProtocol   uint64
			}{
				Tendermint:    tversion.ABCISemVer,
				ABCI:          tversion.ABCIVersion,
				BlockProtocol: tversion.BlockProtocol,
				P2PProtocol:   tversion.P2PProtocol,
			})
			if err != nil {
				return err
			}

			fmt.Println(string(bs))
			return nil
		},
	}
}
