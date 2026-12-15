package json

import (
	"encoding"
	"strconv"
	"time"
)

// Duration is a wrapper type around time.Duration that supports JSON marshaling/unmarshaling.
// nolint:recvcheck
type Duration time.Duration

// MarshalText encodes the duration as a string.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// UnmarshalText decodes a duration string or an integer nanosecond count.
func (d *Duration) UnmarshalText(b []byte) error {
	// Accept unitless nanoseconds for backward compatibility with time.Duration
	// fields encoded using the JSON ",string" tag.
	if nanos, err := strconv.ParseInt(string(b), 10, 64); err == nil {
		*d = Duration(nanos)
		return nil
	}
	tmp, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(tmp)
	return nil
}

var _ encoding.TextMarshaler = Duration(0)
var _ encoding.TextUnmarshaler = (*Duration)(nil)

// Duration returns the underlying time.Duration value.
func (d Duration) Duration() time.Duration {
	return time.Duration(d)
}

// Seconds returns the underlying time.Duration value in seconds.
func (d Duration) Seconds() float64 {
	return time.Duration(d).Seconds()
}

// Uint64 is an unsigned 64-bit integer encoded as a JSON string.
// nolint:recvcheck
type Uint64 uint64

var _ encoding.TextMarshaler = Uint64(0)
var _ encoding.TextUnmarshaler = (*Uint64)(nil)

// MarshalText encodes the integer as a decimal string.
func (u Uint64) MarshalText() ([]byte, error) {
	return []byte(strconv.FormatUint(uint64(u), 10)), nil
}

// UnmarshalText decodes a decimal string.
func (u *Uint64) UnmarshalText(text []byte) error {
	v, err := strconv.ParseUint(string(text), 10, 64)
	if err != nil {
		return err
	}
	*u = Uint64(v)
	return nil
}
