package blocklake

import (
	"context"
	"errors"
	"fmt"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// queueSize is the number of received records a stream holds before the block store's writes wait for it.
const queueSize = 64

// record is a block store record and its road.
type record struct {
	road  types.RoadHeight
	bytes []byte
}

// stream writes the records of one kind to the kind's data lake store, in road order.
type stream struct {
	// kind names the records, in logs and errors.
	kind string

	// lake is the kind's store in the data lake.
	lake datalaketypes.DataLake

	// store is the block store whose records it writes.
	store *blockstore.Store

	// read reads a record of the kind back from the block store.
	read func(types.RoadHeight) (utils.Option[[]byte], error)

	// queue holds the records received and not yet written.
	queue chan record

	// stopped is closed once the stream has stopped writing.
	stopped chan struct{}
}

func newStream(
	kind string,
	lake datalaketypes.DataLake,
	store *blockstore.Store,
	read func(types.RoadHeight) (utils.Option[[]byte], error),
) *stream {
	return &stream{
		kind:    kind,
		lake:    lake,
		store:   store,
		read:    read,
		queue:   make(chan record, queueSize),
		stopped: make(chan struct{}),
	}
}

// receive queues a record the block store wrote, waiting while the queue is full. Once the stream has stopped, it
// returns without queuing the record.
func (s *stream) receive(road types.RoadHeight, bytes []byte) {
	select {
	case s.queue <- record{road: road, bytes: bytes}:
	case <-s.stopped:
	}
}

// run writes records until ctx ends or a write fails. A failure is logged and stops this stream.
func (s *stream) run(ctx context.Context) {
	defer close(s.stopped)
	err := s.writeRecords(ctx)
	if ctx.Err() == nil {
		logger.Error("stopped writing block store records to the data lake", "kind", s.kind, "err", err)
	}
}

// writeRecords writes each record it receives, in road order, until ctx ends or a write fails.
func (s *stream) writeRecords(ctx context.Context) error {
	next := types.RoadHeight(s.lake.GetDurableWatermark())
	_, started := s.lake.GetFirstKey()
	for {
		var received record
		select {
		case <-ctx.Done():
			return ctx.Err()
		case received = <-s.queue:
		}
		if !started {
			// An empty store starts at the lowest road the block store retains.
			next, started = s.store.First(), true
		}
		var err error
		if next, err = s.write(ctx, next, received); err != nil {
			return err
		}
	}
}

// write writes received, after writing from the block store each record from road next on that it did not receive,
// and returns the road of the next record to write.
func (s *stream) write(ctx context.Context, next types.RoadHeight, received record) (types.RoadHeight, error) {
	if received.road < next {
		return next, nil
	}
	for ; next < received.road; next++ {
		if err := s.writeStored(ctx, next); err != nil {
			return next, err
		}
	}
	if err := s.lake.Put(ctx, uint64(received.road), received.bytes); err != nil {
		return next, fmt.Errorf("write %s %d: %w", s.kind, received.road, err)
	}
	return received.road + 1, nil
}

// writeStored writes the record of road, read back from the block store.
func (s *stream) writeStored(ctx context.Context, road types.RoadHeight) error {
	stored, err := s.read(road)
	if errors.Is(err, types.ErrPruned) {
		return fmt.Errorf("%s %d was pruned from the block store before it was written: %w", s.kind, road, err)
	}
	if err != nil {
		return fmt.Errorf("read %s %d: %w", s.kind, road, err)
	}
	bytes, ok := stored.Get()
	if !ok {
		return fmt.Errorf("%s %d: %w", s.kind, road, types.ErrNotFound)
	}
	if err := s.lake.Put(ctx, uint64(road), bytes); err != nil {
		return fmt.Errorf("write %s %d: %w", s.kind, road, err)
	}
	return nil
}
