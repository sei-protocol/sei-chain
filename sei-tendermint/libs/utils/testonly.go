package utils

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"math/rand"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gogo/protobuf/proto"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/protobuf/testing/protocmp"
)

func cmpComparer[T any, PT interface {
	Cmp(b *T) int
	*T
}](a PT, b PT) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Cmp(b) == 0
}

var cmpOpts = []cmp.Option{
	protocmp.Transform(),
	cmp.Exporter(isReadOnly),
	cmpopts.EquateEmpty(),
	// Optimization for comparing slices of bytes.
	// Applies iff any of the slices is non-empty to avoid collision with EquateEmpty.
	cmp.FilterValues(func(x, y []byte) bool { return len(x) > 0 || len(y) > 0 }, cmp.Comparer(bytes.Equal)),
	cmp.Comparer(cmpComparer[big.Int]),
}

// TestDiff generates a human-readable diff between two objects.
func TestDiff[T any](want, got T) error {
	if diff := cmp.Diff(want, got, cmpOpts...); diff != "" {
		return fmt.Errorf("want (-) got (+):\n%s", diff)
	}
	return nil
}

// TestEqual is a more robust replacement for reflect.DeepEqual for tests.
func TestEqual[T any](a, b T) bool {
	return cmp.Equal(a, b, cmpOpts...)
}

// Thread-safe wrapper of rand.Rand.
type Rng struct{ inner *Mutex[*rand.Rand] }

func (rng Rng) Read(p []byte) (int, error) {
	for inner := range rng.inner.Lock() {
		return inner.Read(p)
	}
	panic("unreachable")
}

func (rng Rng) Int63() int64 {
	for inner := range rng.inner.Lock() {
		return inner.Int63()
	}
	panic("unreachable")
}

func (rng Rng) Uint64() uint64 {
	for inner := range rng.inner.Lock() {
		return inner.Uint64()
	}
	panic("unreachable")
}

func (rng Rng) Int() int {
	for inner := range rng.inner.Lock() {
		return inner.Int()
	}
	panic("unreachable")
}

func (rng Rng) Intn(n int) int {
	for inner := range rng.inner.Lock() {
		return inner.Intn(n)
	}
	panic("unreachable")
}

func (rng Rng) Int63n(n int64) int64 {
	for inner := range rng.inner.Lock() {
		return inner.Int63n(n)
	}
	panic("unreachable")
}

func (rng Rng) Shuffle(n int, swap func(i, j int)) {
	for inner := range rng.inner.Lock() {
		inner.Shuffle(n, swap)
	}
}

// Split returns a new random number splitted from the given one.
// It should be used to provide deterministic rngs to independent goroutines.
// This is a very primitive splitting, known to result with dependent randomness.
// If that ever causes a problem, we can switch to SplitMix.
func (rng Rng) Split() Rng {
	for inner := range rng.inner.Lock() {
		return TestRngFromSeed(inner.Int63())
	}
	panic("unreachable")
}

// TestRng returns a deterministic random number generator.
func TestRng() Rng {
	return TestRngFromSeed(789345342)
}

func TestRngFromSeed(seed int64) Rng {
	return Rng{new(NewMutex(rand.New(rand.NewSource(seed))))}
}

func GenBool(rng Rng) bool {
	return rng.Intn(2) == 0
}

var alphanum = []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")

// GenString generates a random string of length n.
func GenString(rng Rng, n int) string {
	s := make([]rune, n)
	for i := range n {
		s[i] = alphanum[rand.Intn(len(alphanum))]
	}
	return string(s)
}

// Shuffle reorders the elements of s uniformly at random.
func Shuffle[T any](rng Rng, s []T) {
	for i := 1; i < len(s); i += 1 {
		j := rng.Intn(i)
		s[i], s[j] = s[j], s[i]
	}
}

// GenBytes generates a random byte slice.
func GenBytes(rng Rng, n int) []byte {
	s := make([]byte, n)
	for inner := range rng.inner.Lock() {
		_, _ = inner.Read(s)
	}
	return s
}

// GenF is a function which generates T.
type GenF[T any] = func(rng Rng) T

// GenSlice generates a slice of small random length.
func (rng Rng) GenSlice[T any](gen func(rng Rng) T) []T {
	return rng.GenSliceN(2+rng.Intn(3), gen)
}

// GenSliceN generates a slice of n elements.
func (rng Rng) GenSliceN[T any](n int, gen func(rng Rng) T) []T {
	s := make([]T, n)
	for i := range s {
		s[i] = gen(rng)
	}
	return s
}

// GenMap generates a map of small random length.
func (rng Rng) GenMap[K comparable, V any](genK func(rng Rng) K, genV func(rng Rng) V) map[K]V {
	return rng.GenMapN(2+rng.Intn(3), genK, genV)
}

// GenMapN generates a map of n elements.
func (rng Rng) GenMapN[K comparable, V any](n int, genK func(rng Rng) K, genV func(rng Rng) V) map[K]V {
	m := make(map[K]V, n)
	for len(m) < n {
		m[genK(rng)] = genV(rng)
	}
	return m
}

// GenTimestamp generates a random timestamp.
func GenTimestamp(rng Rng) time.Time {
	return time.Unix(0, rng.Int63())
}

// Test tests whether reencoding a value is an identity operation.
func (c *ProtoConv[T, P]) Test(want T) error {
	p := c.Encode(want)
	raw, err := proto.Marshal(p)
	if err != nil {
		return fmt.Errorf("Marshal(): %w", err)
	}
	if err := proto.Unmarshal(raw, p); err != nil {
		return fmt.Errorf("Unmarshal(): %w", err)
	}
	got, err := c.Decode(p)
	if err != nil {
		return fmt.Errorf("Decode(Encode()): %w", err)
	}
	return TestDiff(want, got)
}

// IgnoreAfterCancel silently drops the error if the context is already canceled.
// Should be used for background tasks in tests, which cannot be guaranteed to exit gracefully.
// For example - if you have a tcp connection, then during cleanup one end will disconnect faster than the other,
// causing a race condition between context cancellation and disconnection error.
func IgnoreAfterCancel(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

var syncTestWaitGroups sync.Map // map[*testing.T]chan struct{}

// wrapper of synctest.Wait which support concurrent calls.
// Semantics: synctest.Wait() calls are all woken up concurrently once the bubble is blocked.
func SyncTestWait(t *testing.T) {
	done := make(chan struct{})
	actual, loaded := syncTestWaitGroups.LoadOrStore(t, done)
	if loaded {
		<-actual.(chan struct{})
		return
	}

	// No race conditions within bubble, since after synctest.Wait()
	// this is the only running goroutine.
	synctest.Wait()
	syncTestWaitGroups.Delete(t)
	close(done)
}
