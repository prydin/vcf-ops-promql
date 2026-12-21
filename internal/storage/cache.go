package storage

import (
	"context"
	"sync"
	"time"
)

// loadTimeout limits a load, which outlives a caller that gives up.
const loadTimeout = 2 * time.Minute

// cache keeps values for a while, and loads each key only once at a time. The
// zero value is ready to use.
type cache[T any] struct {
	mu      sync.Mutex
	entries map[string]*entry[T]
}

// entry's other fields are set before done is closed.
type entry[T any] struct {
	done    chan struct{}
	val     T
	err     error
	expires time.Time
}

func (e *entry[T]) stale(now time.Time) bool {
	select {
	case <-e.done:
		return e.err != nil || now.After(e.expires)
	default:
		return false
	}
}

// get returns the cached value or loads it, and tells seen, if set, which. Callers must not change the value.
func (c *cache[T]) get(ctx context.Context, key string, ttl time.Duration, seen func(hit bool), load func(context.Context) (T, error)) (T, error) {
	c.mu.Lock()
	now := time.Now()
	e := c.entries[key]
	miss := e == nil || e.stale(now)
	if seen != nil {
		seen(!miss)
	}
	if miss {
		if c.entries == nil {
			c.entries = map[string]*entry[T]{}
		}
		for k, old := range c.entries {
			if old.stale(now) {
				delete(c.entries, k)
			}
		}
		e = &entry[T]{done: make(chan struct{})}
		c.entries[key] = e
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loadTimeout)
			defer cancel()
			e.val, e.err = load(ctx)
			e.expires = time.Now().Add(ttl)
			close(e.done)
		}()
	}
	c.mu.Unlock()
	select {
	case <-e.done:
		return e.val, e.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
