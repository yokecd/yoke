package cache

import (
	"context"
	"errors"
	"sync"

	"github.com/davidmdm/x/xsync"
)

type singleFlightGroup[T any] struct {
	flights xsync.Map[string, func() (T, error)]
}

func (group *singleFlightGroup[T]) Do(ctx context.Context, key string, fn func(ctx context.Context, key string) (T, error)) (value T, err error) {
	fetch, loaded := group.flights.LoadOrStore(key, sync.OnceValues(func() (T, error) {
		defer group.flights.Delete(key)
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
