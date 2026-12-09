package utils

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// IgnoreCancel returns nil if the error is context.Canceled, err otherwise.
func IgnoreCancel(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// WithDeadline executes a function with a deadline.
// If deadline is none, it executes the function without a deadline.
func WithDeadline(ctx context.Context, md Option[time.Time], f func(ctx context.Context) error) error {
	d, ok := md.Get()
	if !ok {
		return f(ctx)
	}
	ctx, cancel := context.WithDeadline(ctx, d)
	defer cancel()
	return f(ctx)
}

// WithTimeout executes a function with a timeout.
func WithTimeout(ctx context.Context, d time.Duration, f func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return f(ctx)
}

// WithOptTimeout executes a function with a timeout.
func WithOptTimeout(ctx context.Context, d Option[time.Duration], f func(ctx context.Context) error) error {
	if d, ok := d.Get(); ok {
		return WithTimeout(ctx, d, f)
	}
	return f(ctx)
}

// WithTimeout1 executes a function with a timeout.
func WithTimeout1[R any](ctx context.Context, d time.Duration, f func(ctx context.Context) (R, error)) (R, error) {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return f(ctx)
}

// WithOptTimeout1 executes a function with a timeout.
func WithOptTimeout1[R any](ctx context.Context, d Option[time.Duration], f func(ctx context.Context) (R, error)) (R, error) {
	if d, ok := d.Get(); ok {
		return WithTimeout1(ctx, d, f)
	}
	return f(ctx)
}

// Sleep sleeps for a duration or until the context is canceled.
func Sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// SleepUntil sleeps until deadline t or until the context is canceled.
func SleepUntil(ctx context.Context, t time.Time) error {
	return Sleep(ctx, time.Until(t))
}

// WaitFor polls a check function until it returns true or the context is canceled.
func WaitFor(ctx context.Context, interval time.Duration, check func() bool) error {
	if check() {
		return nil
	}
	ticker := time.NewTicker(interval)
	for {
		if check() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// WaitForWithTimeout polls a check function until it returns true, the context is canceled, or the timeout is reached.
func WaitForWithTimeout(ctx context.Context, interval, timeout time.Duration, check func() bool) error {
	if check() {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if check() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Once is an idempotent signal.
type Once struct {
	_    NoCopy
	ch   chan struct{}
	done atomic.Bool
}

func NewOnce() (o Once) {
	o.ch = make(chan struct{})
	return
}

func (o *Once) Send() {
	if o.done.Swap(true) {
		return
	}
	close(o.ch)
}

func (o *Once) Recv(ctx context.Context) error {
	_, _, err := RecvOrClosed(ctx, o.ch)
	return err
}
