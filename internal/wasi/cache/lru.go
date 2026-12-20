package cache

import (
	"iter"
	"sync"
)

type node[K comparable, T any] struct {
	key   K
	value T
	next  *node[K, T]
	prev  *node[K, T]
}

type LRU[K comparable, T any] struct {
	sync.Mutex
	head     *node[K, T]
	capacity int
}

func MakeLRU[K comparable, T any](capacity int) *LRU[K, T] {
	return &LRU[K, T]{capacity: capacity}
}

func (lru *LRU[K, T]) Insert(key K, value T) {
	if lru.capacity < 1 {
		return
	}

	lru.Lock()
	defer lru.Unlock()

	if _, ok := lru.findLocked(key); ok {
		lru.head.value = value
		return
	}

	head := &node[K, T]{key: key, value: value}
	if lru.head != nil {
		lru.head.prev = head
		head.next = lru.head
	}
	lru.head = head

	var count int
	for node := range lru.nodes() {
		count++
		if count == lru.capacity {
			node.next = nil
			return
		}
	}
}

func (lru *LRU[K, T]) All() iter.Seq2[K, T] {
	return func(yield func(K, T) bool) {
		// Snapshot under the lock and yield without it so callers may call back into the lru.
		lru.Lock()
		var snapshot []node[K, T]
		for node := range lru.nodes() {
			snapshot = append(snapshot, *node)
		}
		lru.Unlock()

		for _, node := range snapshot {
			if !yield(node.key, node.value) {
				return
			}
		}
	}
}

func (lru *LRU[K, T]) Values() iter.Seq[T] {
	return func(yield func(T) bool) {
		for _, value := range lru.All() {
			if !yield(value) {
				return
			}
		}
	}
}

func (lru *LRU[K, T]) Length() int {
	lru.Lock()
	defer lru.Unlock()

	var count int
	for range lru.nodes() {
		count++
	}
	return count
}

func (lru *LRU[K, T]) nodes() iter.Seq[*node[K, T]] {
	return func(yield func(*node[K, T]) bool) {
		for current := lru.head; current != nil; current = current.next {
			if !yield(current) {
				return
			}
		}
	}
}

func (lru *LRU[K, T]) Find(key K) (value T, ok bool) {
	lru.Lock()
	defer lru.Unlock()

	return lru.findLocked(key)
}

// findLocked is Find for callers that already hold the lock.
func (lru *LRU[K, T]) findLocked(key K) (value T, ok bool) {
	for node := range lru.nodes() {
		if node.key != key {
			continue
		}
		if node == lru.head {
			return node.value, true
		}
		if node.prev != nil {
			node.prev.next = node.next
		}
		if node.next != nil {
			node.next.prev = node.prev
		}
		node.prev = nil
		node.next = lru.head
		lru.head.prev = node
		lru.head = node
		return node.value, true
	}

	return
}
