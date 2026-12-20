package cache

import (
	"slices"
	"testing"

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
