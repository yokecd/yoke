package cache

import (
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLruCache(t *testing.T) {
	t.Run("zero capacity cache", func(t *testing.T) {
		cache := MakeLRU[string, string](0)
		cache.Insert("hello", "world")
		_, ok := cache.Find("hello")
		require.False(t, ok)
		require.Equal(t, 0, cache.Length())
	})

	t.Run("finding updates order", func(t *testing.T) {
		cache := MakeLRU[string, int](3)
		cache.Insert("a", 1)
		cache.Insert("b", 2)
		cache.Insert("c", 3)

		require.Equal(t, []int{3, 2, 1}, slices.Collect(cache.Values()))

		_, ok := cache.Find("b")
		require.True(t, ok)

		require.Equal(t, []int{2, 3, 1}, slices.Collect(cache.Values()))
	})

	t.Run("capacity is respected", func(t *testing.T) {
		cache := MakeLRU[string, int](3)
		cache.Insert("a", 1)
		cache.Insert("b", 2)
		cache.Insert("c", 3)
		cache.Insert("d", 4)
		cache.Insert("e", 5)

		require.Equal(t, 3, cache.Length())
		require.Equal(t, []int{5, 4, 3}, slices.Collect(cache.Values()))
	})

	t.Run("empty cache", func(t *testing.T) {
		cache := MakeLRU[string, int](3)
		require.Equal(t, 0, cache.Length())
		require.Empty(t, slices.Collect(cache.Values()))
	})

	t.Run("find miss", func(t *testing.T) {
		cache := MakeLRU[string, int](3)
		cache.Insert("a", 1)
		value, ok := cache.Find("missing")
		require.False(t, ok)
		require.Equal(t, 0, value)
		require.Equal(t, []int{1}, slices.Collect(cache.Values()))
	})

	t.Run("find head keeps order", func(t *testing.T) {
		cache := MakeLRU[string, int](3)
		cache.Insert("a", 1)
		cache.Insert("b", 2)
		_, ok := cache.Find("b")
		require.True(t, ok)
		require.Equal(t, []int{2, 1}, slices.Collect(cache.Values()))
	})

	t.Run("find tail moves to front", func(t *testing.T) {
		cache := MakeLRU[string, int](3)
		cache.Insert("a", 1)
		cache.Insert("b", 2)
		cache.Insert("c", 3)
		_, ok := cache.Find("a")
		require.True(t, ok)
		require.Equal(t, []int{1, 3, 2}, slices.Collect(cache.Values()))
	})

	t.Run("evicts least recently found", func(t *testing.T) {
		cache := MakeLRU[string, int](3)
		cache.Insert("a", 1)
		cache.Insert("b", 2)
		cache.Insert("c", 3)
		cache.Find("a")
		cache.Insert("d", 4)
		require.Equal(t, []int{4, 1, 3}, slices.Collect(cache.Values()))
	})

	t.Run("find middle then evict", func(t *testing.T) {
		cache := MakeLRU[string, int](3)
		cache.Insert("a", 1)
		cache.Insert("b", 2)
		cache.Insert("c", 3)
		cache.Find("b")
		cache.Insert("d", 4)
		require.Equal(t, []int{4, 2, 3}, slices.Collect(cache.Values()))
	})

	t.Run("capacity of one", func(t *testing.T) {
		cache := MakeLRU[string, int](1)
		cache.Insert("a", 1)
		cache.Insert("b", 2)
		require.Equal(t, []int{2}, slices.Collect(cache.Values()))
	})

	t.Run("negative capacity", func(t *testing.T) {
		cache := MakeLRU[string, int](-1)
		cache.Insert("a", 1)
		require.Equal(t, 0, cache.Length())
	})

	t.Run("insert existing key updates value", func(t *testing.T) {
		cache := MakeLRU[string, int](3)
		cache.Insert("a", 1)
		cache.Insert("a", 2)
		require.Equal(t, []int{2}, slices.Collect(cache.Values()))
	})

	t.Run("iteration stops early", func(t *testing.T) {
		cache := MakeLRU[string, int](3)
		cache.Insert("a", 1)
		cache.Insert("b", 2)
		var got []int
		for v := range cache.Values() {
			got = append(got, v)
			break
		}
		require.Equal(t, []int{2}, got)
	})
}

func TestLruConcurrentAccess(t *testing.T) {
	const (
		workers = 8
		keys    = 16
		rounds  = 200
	)

	cache := MakeLRU[int, int](keys)

	// Every value encodes its key so a write landing on the wrong node is detectable.
	value := func(key, round int) int { return key*1_000_000 + round }

	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for round := range rounds {
				shared := round % keys              // all workers race on the same new key
				distinct := (worker + round) % keys // workers spread over distinct keys
				cache.Insert(shared, value(shared, round))
				cache.Insert(distinct, value(distinct, round))
				cache.Find((round * 7) % keys)
				for k, v := range cache.All() {
					cache.Find(k) // calling back into the lru while iterating must not deadlock
					_ = v
				}
				for range cache.Values() {
				}
				assert.LessOrEqual(t, cache.Length(), keys)
			}
		})
	}
	wg.Wait()

	seen := map[int]bool{}
	for k, v := range cache.All() {
		require.False(t, seen[k], "duplicate key %d", k)
		seen[k] = true
		require.Equal(t, k, v/1_000_000, "key %d holds a value written for another key", k)
	}
	require.Len(t, seen, keys)
	require.Equal(t, keys, cache.Length())
}
