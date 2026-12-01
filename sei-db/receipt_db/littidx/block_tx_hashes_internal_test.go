package littidx

import (
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/stretchr/testify/require"
)

type unreadableReceiptValues struct {
	litt.Table
}

func (t unreadableReceiptValues) IteratorAt(key []byte, reverse bool) (litt.Iterator, bool, error) {
	it, found, err := t.Table.IteratorAt(key, reverse)
	if err != nil || !found {
		return it, found, err
	}
	return unreadableReceiptIterator{Iterator: it}, true, nil
}

type unreadableReceiptIterator struct {
	litt.Iterator
}

func (unreadableReceiptIterator) GetValue() ([]byte, error) {
	return nil, errors.New("receipt values must not be read")
}

func TestGetBlockTxHashesDoesNotReadReceiptValues(t *testing.T) {
	s, _ := setupLittCtxStore(t)
	defer func() { require.NoError(t, s.Close()) }()
	addr, topic := common.HexToAddress("0x1"), common.Hash{2}
	firstHash, first := littCtxTestReceipt(7, 0, addr, topic, 1)
	lastHash, last := littCtxTestReceipt(7, 1, addr, topic, 1)
	require.NoError(t, s.SetReceipts(newTestCtxAtHeight(7), []receipttypes.ReceiptRecord{
		{TxHash: lastHash, Receipt: last},
		{TxHash: firstHash, Receipt: first},
	}))
	require.NoError(t, s.Flush())
	// Keep the running store's table unchanged: its background flusher reads it too.
	reader := &littReceiptStore{
		receipts:      unreadableReceiptValues{Table: s.receipts},
		latestVersion: utils.NewAtomicSend(s.LatestVersion()),
	}
	reader.earliestVersion.Store(s.EarliestVersion())
	block, err := reader.GetBlockTxHashes(7)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{firstHash, lastHash}, block.OrPanic("stored block"))
}
