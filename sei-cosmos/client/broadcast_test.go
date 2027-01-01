package client

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	ctypes "github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
)

type MockClient struct {
	Client
	err error
}

func (c MockClient) BroadcastTxCommit(ctx context.Context, tx tmtypes.Tx) (*ctypes.ResultBroadcastTxCommit, error) {
	return nil, c.err
}

func (c MockClient) BroadcastTxAsync(ctx context.Context, tx tmtypes.Tx) (*ctypes.ResultBroadcastTx, error) {
	return nil, c.err
}

func (c MockClient) BroadcastTxSync(ctx context.Context, tx tmtypes.Tx) (*ctypes.ResultBroadcastTx, error) {
	return nil, c.err
}

// Test the correct code is returned when
func TestBroadcastError(t *testing.T) {
	ctx := t.Context()
	errors := map[error]uint32{
		ErrTxInCache:       sdkerrors.ErrTxInMempoolCache.ABCICode(),
		ErrTxTooLarge{}:    sdkerrors.ErrTxTooLarge.ABCICode(),
		ErrMempoolIsFull{}: sdkerrors.ErrMempoolIsFull.ABCICode(),
		// The RPC client returns the mempool error inside a longer message.
		fmt.Errorf("RPC error: %w: next block height is 11", tmtypes.ErrTxPastTimeout): sdkerrors.ErrTxTimeoutHeight.ABCICode(),
	}

	modes := []string{
		flags.BroadcastAsync,
		flags.BroadcastBlock,
		flags.BroadcastSync,
	}

	txBytes := []byte{0xA, 0xB}
	txHash := fmt.Sprintf("%X", sha256.Sum256(txBytes))

	for _, mode := range modes {
		for err, code := range errors {
			node := MockClient{err: err}
			resp, returnedErr := BroadcastTx(ctx, node, mode, txBytes)
			require.NoError(t, returnedErr)
			require.Equal(t, code, resp.Code)
			require.NotEmpty(t, resp.Codespace)
			require.Equal(t, txHash, resp.TxHash)
		}
	}

}
