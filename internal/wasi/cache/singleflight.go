package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/davidmdm/x/xsync"
)

type singleFlightGroup[K comparable, T any] struct {
	flights xsync.Map[K, func() (T, error)]
}

func (group *singleFlightGroup[K, T]) Do(ctx context.Context, key K, fn func(ctx context.Context, key K) (T, error)) (value T, err error) {
	fetch, loaded := group.flights.LoadOrStore(key, sync.OnceValues(func() (value T, err error) {
		defer group.flights.Delete(key)
		defer func() {
			if e := recover(); e != nil {
				err = fmt.Errorf("singleflight panicked: %v", e)
			}
		}()
		return fn(ctx, key)
	}))

	if !loaded {
		return fetch()
	}

	type result struct {
		value T
		err   error
	}

	r := make(chan result, 1)

	go func() {
		value, err := fetch()
		r <- result{value, err}
	}()

	select {
	case <-ctx.Done():
		return value, context.Cause(ctx)
	case result := <-r:
		if errors.Is(result.err, context.Canceled) || errors.Is(result.err, context.DeadlineExceeded) {
			return group.Do(ctx, key, fn)
		}
		return result.value, result.err
	}
}
