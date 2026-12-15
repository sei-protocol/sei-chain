package rpc

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var (
	errBlockNotSpecified   = errors.New("neither block number nor hash specified")
	errBlockNotFound       = errors.New("block not found")
	errBlockAboveHead      = errors.New("block is above the latest block")
	errBlockTagUnsupported = errors.New("block tag is not supported by EVM-only RPC")
	errStorageKeyInvalid   = errors.New("hex string invalid")
	errStorageKeyTooLong   = errors.New("hex string too long, want at most 32 bytes")
)

type stateAPI struct {
	backend Backend
}

// GetBalance returns the address balance in the committed EVM state after block.
func (api *stateAPI) GetBalance(ctx context.Context, address common.Address, block ethrpc.BlockNumberOrHash) (*hexutil.Big, error) {
	height, head, err := stateHeight(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}
	balance, err := readState(ctx, head,
		func() (uint256.Int, error) { return api.backend.EvmBalanceAt(address, height) },
		func() (uint256.Int, error) { return api.backend.EvmBalance(address), nil })
	if err != nil {
		return nil, err
	}
	return (*hexutil.Big)(balance.ToBig()), nil
}

// GetCode returns the contract code at address in the committed EVM state after
// block. An account without code yields empty bytes, encoded as "0x".
func (api *stateAPI) GetCode(ctx context.Context, address common.Address, block ethrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	height, head, err := stateHeight(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}
	return readState(ctx, head,
		func() (hexutil.Bytes, error) { return api.backend.EvmCodeAt(address, height) },
		func() (hexutil.Bytes, error) { return api.backend.EvmCode(address) })
}

// readState returns readAt's result, or readLatest's when the query named a head tag and readAt
// fails. It returns ctx's error when ctx has ended before the read starts or by the time it returns.
func readState[T any](ctx context.Context, head bool, readAt, readLatest func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	value, err := readAt()
	if head && err != nil {
		// A point read at a height fails only when the state after it is out of reach: not held by
		// this node, or not readable from its archive. The latest committed state answers a
		// current-state query then.
		value, err = readLatest()
	}
	if err != nil {
		return zero, err
	}
	// Backend point reads take no ctx and run to completion, so a read that outlived the request
	// deadline is reported as that deadline rather than as a late success.
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	return value, nil
}

// pinnedStateMissing reports whether an execution that named a head tag failed with err because
// this node holds no state after the request's pinned head. The latest committed state answers such
// an execution instead.
func pinnedStateMissing(head bool, err error) bool {
	// The pinned head is the receipt-indexed one. The live state can move past it before this
	// node's state history applies it, or on a node that keeps no history at all, and then only
	// the latest state answers a current-state query. Any other failure is the execution's own,
	// which running it again against the latest state would only repeat.
	return head && errors.Is(err, abevm.ErrPruned)
}

// stateHeight returns the block a state query reads, and whether the query named a head tag: the
// request's pinned head for a head tag, or else the block a number or hash names, with earliest and
// 0x0 naming the earliest block store retains and requireCanonical ignored.
func stateHeight(ctx context.Context, backend Backend, block ethrpc.BlockNumberOrHash) (height int64, head bool, err error) {
	if hash, ok := block.Hash(); ok {
		if height, err = blockHeightByHash(ctx, backend, hash); err != nil {
			return 0, false, err
		}
	} else {
		number, ok := block.Number()
		if !ok {
			return 0, false, rpcerr.InvalidParams(errBlockNotSpecified)
		}
		kind, err := classifyBlockNumber(number)
		if err != nil {
			return 0, false, err
		}
		switch kind {
		case headBlock:
			return committedHead(ctx, backend), true, nil
		case earliestBlock:
			height = earliestRetainedHeight(backend)
		case heightBlock:
			height = number.Int64()
		}
	}
	latest := committedHead(ctx, backend)
	if height > latest {
		return 0, false, rpcerr.InvalidParams(fmt.Errorf("%w: block %d, latest %d", errBlockAboveHead, height, latest))
	}
	return height, false, nil
}

// blockHeightByHash returns the height of the stored block with hash.
func blockHeightByHash(ctx context.Context, backend Backend, hash common.Hash) (int64, error) {
	block, err := backend.BlockByHash(ctx, hash)
	if err != nil {
		return 0, translateBlockError(err, utils.None[int64]())
	}
	value, ok := block.Get()
	if !ok {
		return 0, rpcerr.ResourceNotFound(fmt.Errorf("%w: %s", errBlockNotFound, hash))
	}
	height, ok := utils.SafeCast[int64](value.Height)
	if !ok {
		return 0, fmt.Errorf("block height %d exceeds int64 range", value.Height)
	}
	return height, nil
}

// GetStorageAt returns the 32-byte value at hexKey in address's storage in the
// committed EVM state after block. An unset slot yields 32 zero bytes.
func (api *stateAPI) GetStorageAt(ctx context.Context, address common.Address, hexKey string, block ethrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	height, head, err := stateHeight(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}
	key, err := decodeStorageKey(hexKey)
	if err != nil {
		return nil, rpcerr.InvalidParams(fmt.Errorf("unable to decode storage key: %w", err))
	}
	value, err := readState(ctx, head,
		func() (common.Hash, error) { return api.backend.EvmStorageAt(address, key, height) },
		func() (common.Hash, error) { return api.backend.EvmStorage(address, key) })
	if err != nil {
		return nil, err
	}
	return value[:], nil
}

// GetProof implements eth_getProof, matching v2: Sei serves no state proofs.
func (*stateAPI) GetProof(context.Context, common.Address, []string, ethrpc.BlockNumberOrHash) (any, error) {
	return nil, rpcerr.MethodNotSupported(errors.New("eth_getProof is not supported yet; please reach out to the Sei Labs if you need this endpoint"))
}

// decodeStorageKey decodes a hex storage slot of at most 32 bytes, with or
// without a 0x prefix and odd length allowed, left-padding it to 32 bytes.
func decodeStorageKey(s string) (common.Hash, error) {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
	}
	if len(s)%2 == 1 {
		s = "0" + s
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return common.Hash{}, errStorageKeyInvalid
	}
	if len(b) > common.HashLength {
		return common.Hash{}, errStorageKeyTooLong
	}
	return common.BytesToHash(b), nil
}
