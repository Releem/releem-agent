package querycollect

import (
	"math"
	"sort"
)

// Histogram grid of performance_schema (MySQL 8.0+): bucket 0 is [0, 10us),
// bucket i >= 1 starts at 10us * 10^((i-1)/50), 450 buckets, the last one is
// open-ended. Using the same grid lets eBPF histograms and deltas of
// events_statements_histogram_global be merged by adding counts.
const (
	HistogramBuckets = 450
	HistogramGrid    = "pfs450"
)

// bucketLowPs holds the lower bound of each bucket in picoseconds.
var bucketLowPs = func() [HistogramBuckets]uint64 {
	var b [HistogramBuckets]uint64
	for i := 1; i < HistogramBuckets; i++ {
		b[i] = uint64(1e7 * math.Pow(10, float64(i-1)/50))
	}
	return b
}()

// BucketIndex returns the bucket of a duration in nanoseconds.
func BucketIndex(durationNs uint64) int {
	ps := durationNs * 1000
	if durationNs > math.MaxUint64/1000 {
		ps = math.MaxUint64
	}
	// Largest i with bucketLowPs[i] <= ps.
	i := sort.Search(HistogramBuckets, func(i int) bool { return bucketLowPs[i] > ps }) - 1
	if i < 0 {
		return 0
	}
	return i
}

// BucketUpperUs returns the upper bound of bucket i in microseconds
// (+Inf for the last bucket).
func BucketUpperUs(i int) float64 {
	if i >= HistogramBuckets-1 {
		return math.Inf(1)
	}
	return float64(bucketLowPs[i+1]) / 1e6
}

// sparseHist is a cumulative histogram keyed by bucket index.
type sparseHist map[uint16]uint64

func (h sparseHist) add(durationNs uint64) {
	h[uint16(BucketIndex(durationNs))]++
}

// export converts bucket indexes to strings for JSON.
func (h sparseHist) export() map[string]uint64 {
	out := make(map[string]uint64, len(h))
	for k, v := range h {
		out[itoa(int(k))] = v
	}
	return out
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [8]byte
	n := len(b)
	for i > 0 {
		n--
		b[n] = byte('0' + i%10)
		i /= 10
	}
	return string(b[n:])
}

// Quantile estimates quantile q (0..1) in microseconds from a sparse
// histogram by interpolating inside the bucket.
func Quantile(h map[uint16]uint64, q float64) float64 {
	var total uint64
	for _, v := range h {
		total += v
	}
	if total == 0 {
		return 0
	}
	keys := make([]int, 0, len(h))
	for k := range h {
		keys = append(keys, int(k))
	}
	sort.Ints(keys)
	rank := q * float64(total)
	var seen float64
	for _, k := range keys {
		c := float64(h[uint16(k)])
		if seen+c >= rank {
			low := float64(bucketLowPs[k]) / 1e6
			high := BucketUpperUs(k)
			if math.IsInf(high, 1) {
				return low
			}
			return low + (high-low)*(rank-seen)/c
		}
		seen += c
	}
	return float64(bucketLowPs[keys[len(keys)-1]]) / 1e6
}
