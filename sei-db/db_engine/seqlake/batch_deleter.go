package seqlake

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
)

// batchDeleter deletes, in key order on its own goroutine, the batch files of batches whose every key lies below the
// bound of the latest permission it was given. Goroutine safe.
type batchDeleter struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The permission the deletion goroutine has not yet taken, if any.
	permissions chan deletePermission

	// The lowest key whose batch file may still exist. Written only by the deletion goroutine.
	deletionWatermark atomic.Uint64

	// Receives the failure that stopped the deletion goroutine.
	failure chan error

	// The context of every delete. Cancelled by Close().
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Closed when the deletion goroutine exits.
	done chan struct{}
}

// deletePermission allows the deletion of every batch file whose keys all lie below a bound.
type deletePermission struct {
	// Every batch file whose keys all lie below it may be deleted.
	bound uint64

	// A history covering every key from the deletion watermark up to at least bound.
	history BatchHistory

	// The first key put into the store while it was empty, or 0 if there is none. No batch file the deleter has yet
	// to delete lies below it.
	restartKey uint64

	// Receives the outcome once every batch file below bound is deleted. Nil unless the permission was sent by
	// Drain().
	drained chan error
}

// newBatchDeleter returns a running deleter of a store whose batch files below deletionWatermark are all deleted. It
// deletes nothing until given a permission. The caller must Close() it.
func newBatchDeleter(
	// Bounds the deleter's lifetime: once it ends, every delete fails.
	ctx context.Context,
	storeBucket *storeBucket,
	deletionWatermark uint64,
) *batchDeleter {
	ctx, cancel := context.WithCancel(ctx)
	d := &batchDeleter{
		storeBucket: storeBucket,
		permissions: make(chan deletePermission, 1),
		failure:     make(chan error, 1),
		ctx:         ctx,
		cancel:      cancel,
		done:        make(chan struct{}),
	}
	d.deletionWatermark.Store(deletionWatermark)
	go d.deletionGoroutine()
	return d
}

// Permit gives the deleter the provided permission, unless it already holds one it has not started on, in which case
// the permission is dropped. Never blocks.
func (d *batchDeleter) Permit(permission deletePermission) {
	select {
	case d.permissions <- permission:
	default:
	}
}

// Drain gives the deleter the provided permission and waits until every batch file it allows is deleted.
func (d *batchDeleter) Drain(permission deletePermission) error {
	permission.drained = make(chan error, 1)
	select {
	case d.permissions <- permission:
	case <-d.done:
		return d.stoppedError()
	}
	select {
	case err := <-permission.drained:
		return err
	case <-d.done:
		return d.stoppedError()
	}
}

// DeletionWatermark returns the lowest key whose batch file may still exist.
func (d *batchDeleter) DeletionWatermark() uint64 {
	return d.deletionWatermark.Load()
}

// Failure returns a channel that receives the failure that stopped the deleter.
func (d *batchDeleter) Failure() <-chan error {
	return d.failure
}

// Close stops the deleter, abandoning the delete in progress.
func (d *batchDeleter) Close() {
	d.cancel()
	<-d.done
}

// stoppedError returns why the deletion goroutine exited.
func (d *batchDeleter) stoppedError() error {
	select {
	case err := <-d.failure:
		return fmt.Errorf("the deleter failed: %w", err)
	default:
		return errors.New("the deleter is closed")
	}
}

// deletionGoroutine performs the deletes each permission allows, until the deleter is closed or a delete fails.
func (d *batchDeleter) deletionGoroutine() {
	defer close(d.done)
	for {
		select {
		case <-d.ctx.Done():
			return
		case permission := <-d.permissions:
			err := d.deleteBelow(permission)
			if permission.drained != nil {
				permission.drained <- err
			}
			if err != nil {
				d.failure <- err
				return
			}
		}
	}
}

// deleteBelow deletes, in key order from the deletion watermark, every batch file the provided permission allows.
func (d *batchDeleter) deleteBelow(permission deletePermission) error {
	next := max(d.deletionWatermark.Load(), permission.restartKey)
	d.deletionWatermark.Store(next)
	for {
		batch, ok := permission.history.BatchOf(next)
		if !ok {
			changes := permission.history.Changes()
			if len(changes) == 0 || changes[0].start <= next {
				return nil
			}
			// No batch file exists below the history's first change.
			next = changes[0].start
			d.deletionWatermark.Store(next)
			continue
		}
		if batch.Last >= permission.bound {
			return nil
		}
		if err := d.storeBucket.DeleteFile(d.ctx, batch.FileName()); err != nil {
			return fmt.Errorf("delete the batch at key %d: %w", batch.First, err)
		}
		next = batch.End()
		d.deletionWatermark.Store(next)
	}
}
