package forkstate

import (
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/app"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

// Impersonation lets Controller act as the account at Address, a bech32 or 0x address.
type Impersonation struct {
	Address    string
	Controller common.Address
}

// impersonate installs the forwarder at the account's EVM address. An account without an
// association gets one with the address that its bytes stand for.
func impersonate(ctx sdk.Context, a *app.App, imp Impersonation) error {
	account, err := seiAddress(ctx, a, imp.Address)
	if err != nil {
		return err
	}
	if len(account) != common.AddressLength {
		return errors.New("only accounts with a 20-byte address can be impersonated")
	}
	evmAddr := a.EvmKeeper.GetEVMAddressOrDefault(ctx, account)
	if evmAddr == imp.Controller {
		return errors.New("an account cannot be its own controller")
	}
	if code := a.EvmKeeper.GetCode(ctx, evmAddr); len(code) != 0 {
		if _, delegated := ethtypes.ParseDelegation(code); !delegated {
			return errors.New("the address is a contract")
		}
	}
	a.EvmKeeper.SetCode(ctx, evmAddr, forwarder(imp.Controller))
	return nil
}

// forwarder returns the runtime code of a contract that makes the calls its controller
// asks for with call(address target, uint256 value, bytes data), and returns or reverts
// with their result. Every other call succeeds without effect, as it does for an account
// without code.
func forwarder(controller common.Address) []byte {
	return slices.Concat(
		// if (calldatasize * (caller == controller) == 0) stop
		common.FromHex("363373"), controller[:], common.FromHex("1402601d57005b"),
		// calldatacopy(0, 0x84, calldataload(0x64))
		common.FromHex("6064358060845f37"),
		// call(gas, calldataload(4), calldataload(0x24), 0, calldataload(0x64), 0, 0)
		common.FromHex("5f5f915f6024356004355af1"),
		// returndatacopy(0, 0, returndatasize); return it on success, else revert with it
		common.FromHex("3d5f5f3e603c573d5ffd5b3d5ff3"),
	)
}
