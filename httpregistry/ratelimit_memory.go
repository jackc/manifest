package httpregistry

import (
	"container/heap"
	"context"
	"sync"
	"time"
)

// memoryMaxBuckets bounds the buckets a memoryStore holds. A bucket that has
// refilled is the same as no bucket, so only buckets still refilling count.
const memoryMaxBuckets = 100_000

// memoryStore keeps token buckets in this process's memory. It forgets a
// bucket once it has refilled, and when full it rejects requests for new
// buckets rather than forget one that is still refilling, which would reset
// its allowance. A heap ordered by refill time makes forgetting cost
// O(log n) a bucket, so the store never scans its buckets.
type memoryStore struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	byFull  bucketHeap
	max     int
	now     func() time.Time
}

type tokenBucket struct {
	key    string
	tokens float64
	last   time.Time
	full   time.Time // when tokens reaches burst without further requests
	index  int       // position in byFull
}

func newMemoryStore() *memoryStore {
	return &memoryStore{buckets: map[string]*tokenBucket{}, max: memoryMaxBuckets, now: time.Now}
}

func (s *memoryStore) Allow(_ context.Context, bucket string, limit int, per time.Duration, burst int) (time.Duration, error) {
	perToken := float64(per) / float64(limit) // nanoseconds for one token to refill
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.forget(now)
	b := s.buckets[bucket]
	if b == nil {
		if len(s.buckets) >= s.max {
			// A slot opens when the first bucket refills; forget left
			// only buckets that refill after now.
			return s.byFull[0].full.Sub(now), nil
		}
		b = &tokenBucket{key: bucket, tokens: float64(burst), last: now, full: now}
		s.buckets[bucket] = b
		heap.Push(&s.byFull, b)
	} else if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = min(float64(burst), b.tokens+float64(elapsed)/perToken)
		b.last = now
	}
	if b.tokens < 1 {
		// At least 1ns, since zero would admit the request.
		return max(1, time.Duration((1-b.tokens)*perToken)), nil
	}
	b.tokens--
	b.full = now.Add(time.Duration((float64(burst) - b.tokens) * perToken))
	heap.Fix(&s.byFull, b.index)
	return 0, nil
}

// forget removes the buckets that have refilled by now.
func (s *memoryStore) forget(now time.Time) {
	for len(s.byFull) > 0 && !now.Before(s.byFull[0].full) {
		b := heap.Pop(&s.byFull).(*tokenBucket)
		delete(s.buckets, b.key)
	}
}

// bucketHeap orders buckets by refill time, earliest first.
type bucketHeap []*tokenBucket

func (h bucketHeap) Len() int           { return len(h) }
func (h bucketHeap) Less(i, j int) bool { return h[i].full.Before(h[j].full) }
func (h bucketHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *bucketHeap) Push(x any) {
	b := x.(*tokenBucket)
	b.index = len(*h)
	*h = append(*h, b)
}

func (h *bucketHeap) Pop() any {
	old := *h
	b := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return b
}
