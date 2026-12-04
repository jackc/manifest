package httpregistry

import (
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
// its allowance.
type memoryStore struct {
	mu        sync.Mutex
	buckets   map[string]*tokenBucket
	max       int
	nextSweep time.Time
	now       func() time.Time
}

type tokenBucket struct {
	tokens float64
	last   time.Time
	full   time.Time // when tokens reaches burst without further requests
}

func newMemoryStore() *memoryStore {
	return &memoryStore{buckets: map[string]*tokenBucket{}, max: memoryMaxBuckets, now: time.Now}
}

func (s *memoryStore) Allow(_ context.Context, bucket string, limit int, per time.Duration, burst int) (time.Duration, error) {
	perToken := float64(per) / float64(limit) // nanoseconds for one token to refill
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	b := s.buckets[bucket]
	if b == nil {
		if !now.Before(s.nextSweep) || len(s.buckets) >= s.max {
			s.sweep(now)
		}
		if len(s.buckets) >= s.max {
			return max(time.Second, time.Duration(perToken)), nil
		}
		b = &tokenBucket{tokens: float64(burst), last: now}
		s.buckets[bucket] = b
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
	return 0, nil
}

// sweep forgets the buckets that have refilled.
func (s *memoryStore) sweep(now time.Time) {
	for k, b := range s.buckets {
		if !now.Before(b.full) {
			delete(s.buckets, k)
		}
	}
	s.nextSweep = now.Add(time.Minute)
}
