package lakeops

import (
	"context"
	"fmt"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// CheckNoLiveWriter returns an error if any of the stores named storeNames changes over interval, which means
// something is writing it. A writer that changes nothing during interval goes undetected.
func CheckNoLiveWriter(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	storeNames []string,
	interval time.Duration,
) error {
	before := make([]StoreRange, 0, len(storeNames))
	for _, storeName := range storeNames {
		storeRange, err := ReadStoreRange(ctx, config, storeName)
		if err != nil {
			return err
		}
		before = append(before, storeRange)
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("check for a live writer: %w", ctx.Err())
	case <-timer.C:
	}
	for i, storeName := range storeNames {
		after, err := ReadStoreRange(ctx, config, storeName)
		if err != nil {
			return err
		}
		if after != before[i] {
			return fmt.Errorf("store %q changed while it was being checked, so something is writing it; "+
				"stop the node writing to this bucket first", storeName)
		}
	}
	return nil
}
