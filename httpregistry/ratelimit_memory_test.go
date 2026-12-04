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
	s.sweep(now)
	require.Len(t, s.buckets, 1)
	require.Contains(t, s.buckets, "a")
	now = now.Add(5 * time.Second)
	s.sweep(now)
	require.Empty(t, s.buckets)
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
	require.Zero(t, allow("b"))
	require.Equal(t, time.Minute, allow("c"), "a full store rejects new buckets rather than reset one")
	require.Equal(t, time.Minute, allow("a"), "existing buckets keep their state")
	now = now.Add(time.Minute)
	require.Zero(t, allow("c"), "refilled buckets are forgotten to make room")
	require.Len(t, s.buckets, 1)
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
