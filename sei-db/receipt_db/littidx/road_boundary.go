package littidx

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	dbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/pebbledb"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// RoadBoundary identifies the final EVM block of a complete RoadBlock in the receipt store.
type RoadBoundary struct {
	RoadHeight abevm.RoadHeight
	EvmHeight  abevm.EvmHeight
}

// ReadRoadBoundary reads the newest complete RoadBlock within the given height bounds from a
// closed receipt store. newestRoad is the RoadBlock of the latest indexed EVM block in the EVM range,
// even when only some of that RoadBlock's chunks were indexed.
func ReadRoadBoundary(cfg dbconfig.ReceiptStoreConfig, maxEVM abevm.EvmHeight, maxRoad abevm.RoadHeight) (boundary RoadBoundary, newestRoad abevm.RoadHeight, retErr error) {
	if maxEVM == 0 {
		return RoadBoundary{}, 0, nil
	}
	indexCfg := pebbledb.DefaultConfig()
	indexCfg.DataDir = filepath.Join(cfg.DBDirectory, littIndexDirName)
	if _, err := os.Stat(indexCfg.DataDir); os.IsNotExist(err) {
		return RoadBoundary{}, 0, nil
	}
	index, err := pebbledb.Open(context.Background(), &indexCfg)
	if err != nil {
		return RoadBoundary{}, 0, err
	}
	defer func() { retErr = errors.Join(retErr, index.Close()) }()
	// Stored metadata heights fit in int64.
	iter, err := index.NewIter(&dbtypes.IterOptions{
		LowerBound: []byte{blockMetadataKeyPrefix},
		UpperBound: blockMetadataKey(uint64(min(maxEVM, math.MaxInt64)) + 1),
		Reverse:    true,
	})
	if err != nil {
		return RoadBoundary{}, 0, err
	}
	defer func() { retErr = errors.Join(retErr, iter.Close()) }()
	for ; iter.Valid(); iter.Next() {
		block, err := receiptdb.DecodeBlockMetadata(iter.Value())
		if err != nil {
			return RoadBoundary{}, 0, fmt.Errorf("decode receipt metadata at key %x: %w", iter.Key(), err)
		}
		road := block.RoadHeight
		if newestRoad == 0 {
			newestRoad = road
		}
		if road <= maxRoad && !block.MoreInRoadBlock {
			return RoadBoundary{RoadHeight: road, EvmHeight: block.Height}, newestRoad, nil
		}
	}
	return RoadBoundary{}, newestRoad, iter.Error()
}
