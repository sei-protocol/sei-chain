package cli

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	flag "github.com/spf13/pflag"

	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	pvm "github.com/sei-protocol/sei-chain/sei-tendermint/privval"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/tx"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/version"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

const (
	flagKeyFile           = "key-file"
	flagActiveKeyFile     = "active-key-file"
	flagConsAddress       = "cons-address"
	flagActiveConsAddress = "active-cons-address"
	flagValidator         = "validator"
	flagKeySequence       = "key-sequence"
)

// NewCommitConsPubKeyCmd returns the command that commits a validator to the
// consensus key in a validator key file.
func NewCommitConsPubKeyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "commit-cons-pub-key",
		Args:  cobra.NoArgs,
		Short: "Commit a validator to a consensus key",
		Long: strings.TrimSpace(fmt.Sprintf(`Commit a validator to the consensus key in --key-file, signed by that key and
by the validator's active key in --active-key-file. The key must be an ML-DSA
or SLH-DSA-SHA2-128s key; it can be activated once governance allows its scheme.
--from must be the validator's operator account. A validator may have %d
committed keys, its active key included.

--validator defaults to the validator operated by --from.

Without --gas the transaction uses a gas limit of %d.

Example:
$ %s tendermint gen-next-validator-key --key ml_dsa_44
$ %s tx staking commit-cons-pub-key --key-file ~/.sei/config/priv_validator_key_next.json \
    --active-key-file ~/.sei/config/priv_validator_key.json --from mykey
`, types.MaxConsPubKeyCommitments, DefaultConsKeyGas, version.AppName, version.AppName)),
		RunE: func(cmd *cobra.Command, args []string) error {
			op, err := newConsKeyOp(cmd)
			if err != nil {
				return err
			}
			active, activePk, err := loadConsKeyFile(cmd, flagActiveKeyFile)
			if err != nil {
				return err
			}
			activeAddr := sdk.GetConsAddress(activePk)
			activeSig, err := op.sign(active, tmcrypto.AuthKindValRotate, activeAddr, op.pk)
			if err != nil {
				return err
			}
			proof, err := op.sign(op.key, tmcrypto.AuthKindValPop, activeAddr, op.pk)
			if err != nil {
				return err
			}
			msg, err := types.NewMsgCommitConsPubKey(op.clientCtx.GetFromAddress(), op.valAddr, op.pk, proof, activeSig)
			if err != nil {
				return err
			}
			return op.send(cmd, msg)
		},
	}
	addConsKeyOpFlags(cmd, "Validator key file holding the key to commit to")
	cmd.Flags().String(flagActiveKeyFile, "", "Validator key file holding the validator's active key")
	_ = cmd.MarkFlagRequired(flagActiveKeyFile)
	return cmd
}

// NewDecommitConsPubKeyCmd returns the command that removes a validator's
// commitment to the consensus key in a validator key file.
func NewDecommitConsPubKeyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "decommit-cons-pub-key",
		Args:  cobra.NoArgs,
		Short: "Remove a validator's committed consensus key",
		Long: strings.TrimSpace(fmt.Sprintf(`Remove a validator's commitment to a consensus key, signed by the validator's
active key in --active-key-file. Name the key by --cons-address, read from the
chain, or by --key-file; its private key is not needed. The active key cannot be
removed. The active key's scheme must be allowed and kept by any scheduled key
transition and, when the chain has a key commit cutoff height, it must have
been committed before it. --from must be the validator's operator account.

--validator defaults to the validator operated by --from.

Without --gas the transaction uses a gas limit of %d.

Example:
$ %s tx staking decommit-cons-pub-key --cons-address seivalcons1... --active-key-file ~/.sei/config/priv_validator_key.json --from mykey
`, DefaultConsKeyGas, version.AppName)),
		RunE: func(cmd *cobra.Command, args []string) error {
			op, err := newValidatorKeyOp(cmd)
			if err != nil {
				return err
			}
			pk, err := decommittedConsPubKey(cmd, op)
			if err != nil {
				return err
			}
			active, activePk, err := loadConsKeyFile(cmd, flagActiveKeyFile)
			if err != nil {
				return err
			}
			activeSig, err := op.sign(active, tmcrypto.AuthKindValDecommit, sdk.GetConsAddress(activePk), pk)
			if err != nil {
				return err
			}
			msg, err := types.NewMsgDecommitConsPubKey(op.clientCtx.GetFromAddress(), op.valAddr, pk, activeSig)
			if err != nil {
				return err
			}
			return op.send(cmd, msg)
		},
	}
	cmd.Flags().String(flagConsAddress, "", "Consensus address of the committed key to remove")
	cmd.Flags().String(flagKeyFile, "", "Validator key file holding the committed key to remove")
	cmd.MarkFlagsOneRequired(flagConsAddress, flagKeyFile)
	cmd.MarkFlagsMutuallyExclusive(flagConsAddress, flagKeyFile)
	cmd.Flags().String(flagActiveKeyFile, "", "Validator key file holding the validator's active key")
	_ = cmd.MarkFlagRequired(flagActiveKeyFile)
	addValidatorKeyOpFlags(cmd)
	return cmd
}

// NewActivateConsPubKeyCmd returns the command that makes the committed
// consensus key in a validator key file a validator's active key.
func NewActivateConsPubKeyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "activate-cons-pub-key",
		Args:  cobra.NoArgs,
		Short: "Make a committed consensus key a validator's active key",
		Long: strings.TrimSpace(fmt.Sprintf(`Make the consensus key in --key-file, which the validator has committed to,
its active key, signed by that key. The key's scheme must be allowed and, when
the chain has a key commit cutoff height, it must have been committed before
it. A validator may activate a key once per unbonding period. --from must be
the validator's operator account.

A node that holds the key as its next validator key signs with it once the
change applies, two blocks after it is included, without a restart.

--validator defaults to the validator operated by --from.

Without --gas the transaction uses a gas limit of %d.

Example:
$ %s tx staking activate-cons-pub-key --key-file ~/.sei/config/priv_validator_key_next.json --from mykey
`, DefaultConsKeyGas, version.AppName)),
		RunE: func(cmd *cobra.Command, args []string) error {
			op, err := newConsKeyOp(cmd)
			if err != nil {
				return err
			}
			activeAddr, err := activeConsAddress(cmd, op)
			if err != nil {
				return err
			}
			proof, err := op.sign(op.key, tmcrypto.AuthKindValActivate, activeAddr, op.pk)
			if err != nil {
				return err
			}
			msg, err := types.NewMsgActivateConsPubKey(op.clientCtx.GetFromAddress(), op.valAddr, op.pk, proof)
			if err != nil {
				return err
			}
			return op.send(cmd, msg)
		},
	}
	addConsKeyOpFlags(cmd, "Validator key file holding the committed key to activate")
	cmd.Flags().String(flagActiveConsAddress, "", "Consensus address of the validator's active key (default: read from the chain)")
	return cmd
}

// consKeyOp is a validator key operation the command line is building.
type consKeyOp struct {
	clientCtx client.Context
	valAddr   sdk.ValAddress
	key       pvm.FilePVKey
	pk        cryptotypes.PubKey
	sequence  uint64
}

// newConsKeyOp reads the validator, the --key-file key and the validator's key
// operation sequence.
func newConsKeyOp(cmd *cobra.Command) (consKeyOp, error) {
	op, err := newValidatorKeyOp(cmd)
	if err != nil {
		return consKeyOp{}, err
	}
	op.key, op.pk, err = loadConsKeyFile(cmd, flagKeyFile)
	if err != nil {
		return consKeyOp{}, err
	}
	return op, nil
}

// newValidatorKeyOp reads the validator and its key operation sequence.
func newValidatorKeyOp(cmd *cobra.Command) (consKeyOp, error) {
	clientCtx, err := client.GetClientTxContext(cmd)
	if err != nil {
		return consKeyOp{}, err
	}
	valAddr, err := validatorFlag(cmd, clientCtx)
	if err != nil {
		return consKeyOp{}, err
	}
	sequence, err := consKeySequence(cmd, clientCtx, valAddr)
	if err != nil {
		return consKeyOp{}, err
	}
	return consKeyOp{clientCtx: clientCtx, valAddr: valAddr, sequence: sequence}, nil
}

// decommittedConsPubKey returns the public key in --key-file, or the key at
// --cons-address the validator has committed to.
func decommittedConsPubKey(cmd *cobra.Command, op consKeyOp) (cryptotypes.PubKey, error) {
	if cmd.Flags().Changed(flagKeyFile) {
		_, pk, err := loadConsKeyFile(cmd, flagKeyFile)
		return pk, err
	}
	consAddrFlag, _ := cmd.Flags().GetString(flagConsAddress)
	consAddr, err := sdk.ConsAddressFromBech32(consAddrFlag)
	if err != nil {
		return nil, fmt.Errorf("--%s: %w", flagConsAddress, err)
	}
	return committedConsPubKey(op.clientCtx, op.valAddr, consAddr)
}

// committedConsPubKey reads the key at consAddr that valAddr has committed to.
func committedConsPubKey(clientCtx client.Context, valAddr sdk.ValAddress, consAddr sdk.ConsAddress) (cryptotypes.PubKey, error) {
	bz, _, err := clientCtx.QueryStore(types.GetConsPubKeyCommitmentKey(valAddr, consAddr), types.StoreKey)
	if err != nil {
		return nil, fmt.Errorf("reading the commitment to %s: %w", consAddr, err)
	}
	if len(bz) == 0 {
		return nil, fmt.Errorf("%s has not committed to %s", valAddr, consAddr)
	}
	var commitment types.ConsPubKeyCommitment
	if err := clientCtx.Codec.Unmarshal(bz, &commitment); err != nil {
		return nil, err
	}
	var pk cryptotypes.PubKey
	if err := clientCtx.InterfaceRegistry.UnpackAny(commitment.Pubkey, &pk); err != nil {
		return nil, err
	}
	return pk, nil
}

// sign returns signer's signature over the key operation message of kind
// naming pk, with oldConsAddr the validator's active key's address.
func (op consKeyOp) sign(signer pvm.FilePVKey, kind byte, oldConsAddr sdk.ConsAddress, pk cryptotypes.PubKey) ([]byte, error) {
	msg, err := types.KeyOpMessage(kind, op.clientCtx.ChainID, op.valAddr, oldConsAddr, op.sequence, pk)
	if err != nil {
		return nil, err
	}
	return signer.PrivKey.SignRaw(msg).Bytes(), nil
}

// activeConsAddress returns --active-cons-address, or the address of the
// validator's active key read from the chain.
func activeConsAddress(cmd *cobra.Command, op consKeyOp) (sdk.ConsAddress, error) {
	if addr, _ := cmd.Flags().GetString(flagActiveConsAddress); addr != "" {
		consAddr, err := sdk.ConsAddressFromBech32(addr)
		if err != nil {
			return nil, fmt.Errorf("--%s: %w", flagActiveConsAddress, err)
		}
		return consAddr, nil
	}
	bz, _, err := op.clientCtx.QueryStore(types.GetValidatorKey(op.valAddr), types.StoreKey)
	if err != nil {
		return nil, fmt.Errorf("reading the validator (set --%s to skip): %w", flagActiveConsAddress, err)
	}
	if len(bz) == 0 {
		return nil, fmt.Errorf("no validator %s", op.valAddr)
	}
	validator, err := types.UnmarshalValidator(op.clientCtx.Codec, bz)
	if err != nil {
		return nil, err
	}
	if err := validator.UnpackInterfaces(op.clientCtx.InterfaceRegistry); err != nil {
		return nil, err
	}
	return validator.GetConsAddr()
}

func (op consKeyOp) send(cmd *cobra.Command, msg sdk.Msg) error {
	return tx.GenerateOrBroadcastTxWithFactory(cmd.Context(), op.clientCtx, consKeyTxFactory(op.clientCtx, cmd.Flags()), msg)
}

// addConsKeyOpFlags adds the flags of a validator key operation on the key in --key-file.
func addConsKeyOpFlags(cmd *cobra.Command, keyFileUsage string) {
	cmd.Flags().String(flagKeyFile, "", keyFileUsage)
	_ = cmd.MarkFlagRequired(flagKeyFile)
	addValidatorKeyOpFlags(cmd)
}

// addValidatorKeyOpFlags adds the flags of a validator key operation.
func addValidatorKeyOpFlags(cmd *cobra.Command) {
	cmd.Flags().String(flagValidator, "", "Operator address of the validator (default: the validator operated by --from)")
	cmd.Flags().Uint64(flagKeySequence, 0, "Validator key operation sequence to sign (default: read from the chain)")
	flags.AddTxFlagsToCmd(cmd)
}

// validatorFlag returns --validator, or the validator operated by --from.
func validatorFlag(cmd *cobra.Command, clientCtx client.Context) (sdk.ValAddress, error) {
	validator, _ := cmd.Flags().GetString(flagValidator)
	if validator == "" {
		return sdk.ValAddress(clientCtx.GetFromAddress()), nil
	}
	valAddr, err := sdk.ValAddressFromBech32(validator)
	if err != nil {
		return nil, fmt.Errorf("--%s: %w", flagValidator, err)
	}
	return valAddr, nil
}

// consKeySequence returns --key-sequence, or valAddr's key operation sequence
// read from the chain.
func consKeySequence(cmd *cobra.Command, clientCtx client.Context, valAddr sdk.ValAddress) (uint64, error) {
	return flagConsKeySequence(cmd.Flags(), clientCtx, valAddr)
}

// flagConsKeySequence returns --key-sequence in fs, or valAddr's key operation
// sequence read from the chain.
func flagConsKeySequence(fs *flag.FlagSet, clientCtx client.Context, valAddr sdk.ValAddress) (uint64, error) {
	if fs.Changed(flagKeySequence) {
		return fs.GetUint64(flagKeySequence)
	}
	bz, _, err := clientCtx.QueryStore(types.GetConsKeySequenceKey(valAddr), types.StoreKey)
	if err != nil {
		return 0, fmt.Errorf("reading the key operation sequence (set --%s to skip): %w", flagKeySequence, err)
	}
	if len(bz) == 0 {
		return 0, nil
	}
	return sdk.BigEndianToUint64(bz), nil
}

// loadConsKeyFile reads the validator key file named by the flag name.
func loadConsKeyFile(cmd *cobra.Command, name string) (pvm.FilePVKey, cryptotypes.PubKey, error) {
	path, _ := cmd.Flags().GetString(name)
	key, err := pvm.LoadFilePVKey(path)
	if err != nil {
		return pvm.FilePVKey{}, nil, fmt.Errorf("--%s: %w", name, err)
	}
	pk, err := cryptocodec.FromTmPubKeyInterface(key.PubKey)
	if err != nil {
		return pvm.FilePVKey{}, nil, err
	}
	return key, pk, nil
}

// proveCreateValidatorConsPubKey sets msg's key operation nonce and, when its
// key needs one, its pubkey proof, signed on chainID by the key in keyFile.
func proveCreateValidatorConsPubKey(msg *types.MsgCreateValidator, chainID, keyFile string, nonce uint64) error {
	msg.ValidatorKeyNonce = nonce
	pk, ok := msg.Pubkey.GetCachedValue().(cryptotypes.PubKey)
	if !ok {
		return fmt.Errorf("expecting cryptotypes.PubKey, got %T", msg.Pubkey.GetCachedValue())
	}
	if !types.NeedsConsPubKeyProof(pk.Type()) {
		return nil
	}
	if keyFile == "" {
		return fmt.Errorf("a %s consensus key needs its validator key file to prove possession", pk.Type())
	}
	key, err := pvm.LoadFilePVKey(keyFile)
	if err != nil {
		return err
	}
	if !bytes.Equal(key.PubKey.Bytes(), pk.Bytes()) {
		return fmt.Errorf("%s holds a different key than the validator's", keyFile)
	}
	valAddr, err := sdk.ValAddressFromBech32(msg.ValidatorAddress)
	if err != nil {
		return err
	}
	popMsg, err := types.KeyOpMessage(tmcrypto.AuthKindValPop, chainID, valAddr, nil, nonce, pk)
	if err != nil {
		return err
	}
	msg.PubkeyProof = key.PrivKey.SignRaw(popMsg).Bytes()
	return nil
}

// consKeyTxFactory returns the transaction factory the flags describe, with a
// gas limit of DefaultConsKeyGas when --gas is not given.
func consKeyTxFactory(clientCtx client.Context, flagSet *flag.FlagSet) tx.Factory {
	txf := tx.NewFactoryCLI(clientCtx, flagSet)
	if !flagSet.Changed(flags.FlagGas) {
		txf = txf.WithGas(DefaultConsKeyGas)
	}
	return txf
}
