package controller

import (
	"fmt"
	"sync"
	"time"
)

// ViewReferenceCounter tracks the read views that are open, so that no block a view reads is pruned while the view
// is open, and reports views that stay open for too long. It is safe for concurrent use.
type ViewReferenceCounter struct {
	// Guards every field below.
	lock sync.Mutex

	// How long a view may stay open before GetStaleViews() reports it.
	staleThreshold time.Duration

	// The highest height passed to RequestPrune(). No new reservation starts below it. It equals firstRequiredBlock
	// once every block below it is free, and runs ahead of it while open views hold blocks below it. Only ever
	// rises.
	pruneIntent uint64

	// The lowest block that may still be needed: no block below it has an open view, and none can gain one. Never
	// above pruneIntent, and only ever rises.
	firstRequiredBlock uint64

	// The number of open views that start at each block. A block with no open views has no entry.
	reservationsByBlock map[uint64]uint64

	// The open views by serial number. The same views are also linked into a list in the order Reserve() opened
	// them, running from oldestOpen to newestOpen through each view's previous and next.
	openViews map[uint64]*viewRecord

	// The head of the linked list of open views: the oldest view in openViews, or nil when the list is empty.
	oldestOpen *viewRecord

	// The tail of the linked list of open views: the newest view in openViews, or nil when the list is empty.
	newestOpen *viewRecord

	// The serial number the next view receives.
	nextSerial uint64
}

// viewRecord describes an open view, linked into openViews in opening order.
type viewRecord struct {
	// Names the caller that opened the view.
	name string

	// The view's serial number.
	serial uint64

	// The first block of the view's reservation.
	firstBlockHeight uint64

	// When the view was opened.
	openedAt time.Time

	// The next older view in openViews, or nil when this is the oldest.
	previous *viewRecord

	// The next newer view in openViews, or nil when this is the newest.
	next *viewRecord
}

// StaleView describes an open view held longer than the stale threshold.
type StaleView struct {
	// Names the caller that opened the view.
	Name string

	// The view's serial number.
	Serial uint64

	// How long the view has been open.
	Age time.Duration
}

// NewViewReferenceCounter returns a counter with no open views, on which the blocks below firstBlockHeight may
// already be pruned.
func NewViewReferenceCounter(
	// How long a view may stay open before GetStaleViews() reports it.
	staleThreshold time.Duration,
	// The lowest block held by every store the views read, or 0 when they hold none. No reservation starts
	// below it.
	firstBlockHeight uint64,
) *ViewReferenceCounter {
	return &ViewReferenceCounter{
		staleThreshold:      staleThreshold,
		pruneIntent:         firstBlockHeight,
		firstRequiredBlock:  firstBlockHeight,
		reservationsByBlock: map[uint64]uint64{},
		openViews:           map[uint64]*viewRecord{},
	}
}

// Reserve records an open view and reserves every block from the lowest block not yet scheduled for pruning, so that
// none of them is pruned until the view is released. It returns the view's serial number and the first reserved
// block.
func (c *ViewReferenceCounter) Reserve(
	// Names the caller that opens the view, for reports of stale views.
	name string,
	// The current time.
	now time.Time,
) (serial uint64, reservedFirstBlockHeight uint64) {
	c.lock.Lock()
	defer c.lock.Unlock()

	reservedFirstBlockHeight = c.pruneIntent
	serial = c.nextSerial
	c.nextSerial++
	c.reservationsByBlock[reservedFirstBlockHeight]++

	view := &viewRecord{
		name:             name,
		serial:           serial,
		firstBlockHeight: reservedFirstBlockHeight,
		openedAt:         now,
		previous:         c.newestOpen,
	}
	if c.newestOpen == nil {
		c.oldestOpen = view
	} else {
		c.newestOpen.next = view
	}
	c.newestOpen = view
	c.openViews[serial] = view
	return serial, reservedFirstBlockHeight
}

// Release ends the view with the provided serial number. It panics when no open view has that serial number.
func (c *ViewReferenceCounter) Release(
	// The serial number Reserve() returned for the view.
	serial uint64,
) {
	c.lock.Lock()
	defer c.lock.Unlock()

	view, ok := c.openViews[serial]
	if !ok {
		panic(fmt.Sprintf("release of view %d, which is not open", serial))
	}
	delete(c.openViews, serial)

	if view.previous == nil {
		c.oldestOpen = view.next
	} else {
		view.previous.next = view.next
	}
	if view.next == nil {
		c.newestOpen = view.previous
	} else {
		view.next.previous = view.previous
	}

	c.reservationsByBlock[view.firstBlockHeight]--
	if c.reservationsByBlock[view.firstBlockHeight] == 0 {
		delete(c.reservationsByBlock, view.firstBlockHeight)
	}
}

// RequestPrune returns the height below which blocks may be deleted now, which is never above blockHeight. From
// this call on, no new reservation starts below blockHeight, so once the views already open below it are released,
// a repeated request is granted in full.
func (c *ViewReferenceCounter) RequestPrune(
	// The height below which the caller wants to delete blocks.
	blockHeight uint64,
) uint64 {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.pruneIntent = max(c.pruneIntent, blockHeight)
	// No new reservation starts below pruneIntent, so a block passed here with no open views stays free for good.
	c.firstRequiredBlock = c.findFirstRequiredBlock(blockHeight)
	return min(c.firstRequiredBlock, blockHeight)
}

// findFirstRequiredBlock returns the lowest height at or above firstRequiredBlock that has an open view, or limit
// when no such height is below limit. It returns firstRequiredBlock unchanged when limit is not above it.
func (c *ViewReferenceCounter) findFirstRequiredBlock(
	// The height at which the search stops.
	limit uint64,
) uint64 {
	if limit <= c.firstRequiredBlock {
		return c.firstRequiredBlock
	}
	if limit-c.firstRequiredBlock <= uint64(len(c.reservationsByBlock)) {
		// Scanning block numbers is faster than scanning reservations.
		return c.scanBlockNumbersForReservation(limit)
	}
	// Scanning reservations is faster than scanning block numbers.
	return c.scanReservationsForLowestBlock(limit)
}

// scanBlockNumbersForReservation checks each block number from firstRequiredBlock up to limit in turn, and returns
// the first one with an open view, or limit when none below it has one.
func (c *ViewReferenceCounter) scanBlockNumbersForReservation(
	// The block number at which the search stops.
	limit uint64,
) uint64 {
	height := c.firstRequiredBlock
	for height < limit && c.reservationsByBlock[height] == 0 {
		height++
	}
	return height
}

// scanReservationsForLowestBlock checks every reservation, and returns the lowest block number with an open view,
// or limit when no open view starts below limit.
func (c *ViewReferenceCounter) scanReservationsForLowestBlock(
	// The largest block number this returns.
	limit uint64,
) uint64 {
	// Every open view starts at or above firstRequiredBlock, so the result never drops below it.
	lowest := limit
	for height := range c.reservationsByBlock {
		lowest = min(lowest, height)
	}
	return lowest
}

// GetStaleViews returns the open views held longer than the stale threshold as of now, oldest first.
func (c *ViewReferenceCounter) GetStaleViews(now time.Time) []StaleView {
	c.lock.Lock()
	defer c.lock.Unlock()

	var found []StaleView
	// The list is in opening order, so the stale views are the ones before the first view under the threshold.
	for view := c.oldestOpen; view != nil && now.Sub(view.openedAt) > c.staleThreshold; view = view.next {
		found = append(found, StaleView{
			Name:   view.name,
			Serial: view.serial,
			Age:    now.Sub(view.openedAt),
		})
	}
	return found
}
