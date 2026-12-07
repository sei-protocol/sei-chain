package receiptsim

import (
	"math"
	"sync/atomic"
	"time"
)

// latencyHistogramFloor is the upper bound of the lowest bucket, which holds every shorter latency.
const latencyHistogramFloor = time.Microsecond

// latencyBucketGrowth is how many times wider each bucket is than the one below it, which bounds how far a
// percentile read from the histogram can overstate the true value.
const latencyBucketGrowth = 1.05

// latencyBucketCount is the number of buckets. They reach about 100 s, and the top bucket also holds every
// longer latency.
const latencyBucketCount = 380

// latencyHistogram counts latencies in log-scaled buckets. It is safe for concurrent use.
type latencyHistogram struct {
	// counts[i] is the number of latencies recorded in bucket i.
	counts [latencyBucketCount]atomic.Uint64
}

// latencySnapshot is the bucket counts of a latencyHistogram at one moment, or the difference between two such
// moments.
type latencySnapshot struct {
	// counts[i] is the number of latencies in bucket i.
	counts [latencyBucketCount]uint64
}

// logBucketGrowth is the natural logarithm of latencyBucketGrowth.
var logBucketGrowth = math.Log(latencyBucketGrowth)

// Record counts one latency.
func (h *latencyHistogram) Record(latency time.Duration) {
	h.counts[latencyBucket(latency)].Add(1)
}

// Snapshot returns the counts recorded so far.
func (h *latencyHistogram) Snapshot() latencySnapshot {
	var snapshot latencySnapshot
	for i := range h.counts {
		snapshot.counts[i] = h.counts[i].Load()
	}
	return snapshot
}

// Since returns the latencies counted after earlier, which must be an older snapshot of the same histogram.
func (s latencySnapshot) Since(earlier latencySnapshot) latencySnapshot {
	var difference latencySnapshot
	for i := range s.counts {
		difference.counts[i] = s.counts[i] - earlier.counts[i]
	}
	return difference
}

// Count returns the number of latencies in the snapshot.
func (s latencySnapshot) Count() uint64 {
	total := uint64(0)
	for _, count := range s.counts {
		total += count
	}
	return total
}

// Percentile returns the upper bound of the bucket holding the quantile q in (0, 1] of the snapshot's latencies,
// or 0 for an empty snapshot. A q of 1 gives the maximum to within one bucket's width.
func (s latencySnapshot) Percentile(q float64) time.Duration {
	total := s.Count()
	if total == 0 {
		return 0
	}
	target := uint64(math.Ceil(q * float64(total)))
	seen := uint64(0)
	for i, count := range s.counts {
		seen += count
		if seen >= target {
			return latencyBucketUpperBound(i)
		}
	}
	return latencyBucketUpperBound(latencyBucketCount - 1)
}

// latencyBucket returns the index of the bucket that counts latency. Bucket 0 holds latencies below
// latencyHistogramFloor, and bucket i above it holds [floor * growth^(i-1), floor * growth^i).
func latencyBucket(latency time.Duration) int {
	if latency < latencyHistogramFloor {
		return 0
	}
	bucket := 1 + int(math.Log(float64(latency)/float64(latencyHistogramFloor))/logBucketGrowth)
	return min(bucket, latencyBucketCount-1)
}

// latencyBucketUpperBound returns the upper bound of bucket i.
func latencyBucketUpperBound(i int) time.Duration {
	return time.Duration(float64(latencyHistogramFloor) * math.Pow(latencyBucketGrowth, float64(i)))
}
