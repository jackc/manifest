package httpregistry

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMemoryStore(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := newMemoryStore()
	s.now = func() time.Time { return now }
	allow := func(bucket string) time.Duration {
		retry, err := s.Allow(context.Background(), bucket, 6, time.Minute, 2)
		require.NoError(t, err)
		return retry
	}

	require.Zero(t, allow("a"))
	require.Zero(t, allow("a"))
	require.Equal(t, 10*time.Second, allow("a"), "one token refills every 10s")
	now = now.Add(4 * time.Second)
	require.Equal(t, 6*time.Second, allow("a"))
	now = now.Add(6 * time.Second)
	require.Zero(t, allow("a"))
	require.Equal(t, 10*time.Second, allow("a"))
	require.Zero(t, allow("b"), "buckets are independent")

	// a is empty and b holds 1 of 2: a refills in 20s, b in 10s.
	now = now.Add(15 * time.Second)
	s.forget(now, 10)
	require.Len(t, s.buckets, 1)
	require.Contains(t, s.buckets, "a")
	now = now.Add(5 * time.Second)
	s.forget(now, 10)
	require.Empty(t, s.buckets)
	require.Empty(t, s.byFull)
}

func TestMemoryStoreFull(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := newMemoryStore()
	s.now = func() time.Time { return now }
	s.max = 2
	allow := func(bucket string) time.Duration {
		retry, err := s.Allow(context.Background(), bucket, 1, time.Minute, 1)
		require.NoError(t, err)
		return retry
	}
	require.Zero(t, allow("a"))
	now = now.Add(20 * time.Second)
	require.Zero(t, allow("b"))
	require.Equal(t, 40*time.Second, allow("c"), "a full store rejects new buckets rather than reset one, until the first refills")
	require.Equal(t, 40*time.Second, allow("a"), "existing buckets keep their state")
	now = now.Add(40 * time.Second)
	require.Zero(t, allow("c"), "refilled buckets are forgotten to make room")
	require.Len(t, s.buckets, 2)

	// The wait is the earliest refill, not the new bucket's rate.
	slow := func(bucket string) time.Duration {
		retry, err := s.Allow(context.Background(), bucket, 1, 24*time.Hour, 1)
		require.NoError(t, err)
		return retry
	}
	require.Equal(t, 20*time.Second, slow("d"))
}

func TestMemoryStoreHeapFollowsRefills(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := newMemoryStore()
	s.now = func() time.Time { return now }
	for i := range 50 {
		_, _ = s.Allow(context.Background(), string(rune('a'+i%26))+string(rune('a'+i/26)), 1+i%7, time.Minute, 1+i%3)
		now = now.Add(time.Duration(i%5) * time.Second)
	}
	for range 200 {
		now = now.Add(700 * time.Millisecond)
		s.forget(now, 1000)
		require.Len(t, s.byFull, len(s.buckets))
		for i, b := range s.byFull {
			require.Equal(t, i, b.index)
			require.True(t, now.Before(b.full), "every remaining bucket is still refilling")
			require.Same(t, b, s.buckets[b.key])
		}
	}
	require.Empty(t, s.buckets)
}

func TestMemoryStoreConcurrent(t *testing.T) {
	s := newMemoryStore()
	admitted := make(chan bool, 100)
	for range 100 {
		go func() {
			retry, _ := s.Allow(context.Background(), "x", 1, time.Hour, 10)
			admitted <- retry == 0
		}()
	}
	n := 0
	for range 100 {
		if <-admitted {
			n++
		}
	}
	require.Equal(t, 10, n)
}

func TestMemoryStoreForgetsInBatches(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := newMemoryStore()
	s.now = func() time.Time { return now }
	s.max = 100
	allow := func(bucket string) time.Duration {
		retry, err := s.Allow(context.Background(), bucket, 1, time.Second, 1)
		require.NoError(t, err)
		return retry
	}
	for i := range 100 {
		require.Zero(t, allow(string(rune(0x100+i))))
	}
	now = now.Add(time.Hour)
	require.Zero(t, allow(string(rune(0x100))), "an existing key")
	require.Len(t, s.buckets, 100-memoryForgetBatch, "one request forgets a bounded batch")
	require.Zero(t, allow("new"))
	require.Len(t, s.buckets, 100-2*memoryForgetBatch+1)

	// A full store reclaims a refilled slot for a new key.
	s = newMemoryStore()
	s.now = func() time.Time { return now }
	s.max = 2
	require.Zero(t, allow("a"))
	require.Zero(t, allow("b"))
	require.Equal(t, time.Second, allow("c"))
	now = now.Add(time.Second)
	require.Zero(t, allow("c"))
}

func TestMemoryStoreClampsRefill(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := newMemoryStore()
	s.now = func() time.Time { return now }
	century := 100 * 365 * 24 * time.Hour
	for range 3 {
		retry, err := s.Allow(context.Background(), "x", 1, century, 3)
		require.NoError(t, err)
		require.Zero(t, retry)
	}
	retry, err := s.Allow(context.Background(), "x", 1, century, 3)
	require.NoError(t, err)
	require.Positive(t, retry, "an overflowing refill must not reset the bucket")
}
