package native

import (
	"container/list"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultQueryVecCacheCapacity = 256
	defaultQueryVecCacheTTL      = 60 * time.Second
)

type queryVecCacheKey struct {
	spaceID   string
	dims      int
	queryHash [32]byte
}

func newQueryVecCacheKey(spaceID string, dims int, query string) queryVecCacheKey {
	return queryVecCacheKey{
		spaceID:   strings.Clone(spaceID),
		dims:      dims,
		queryHash: sha256.Sum256([]byte(query)),
	}
}

type queryVecEntry struct {
	key       queryVecCacheKey
	vector    []float32
	expiresAt time.Time
}

type queryVecFlightKey struct {
	queryVecCacheKey
	gen uint64
}

type queryVecFlight struct {
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
	done    chan struct{}
	vector  []float32
	err     error
}

type queryVecCache struct {
	mu       sync.Mutex
	lru      list.List
	entries  map[queryVecCacheKey]*list.Element
	inflight map[queryVecFlightKey]*queryVecFlight
	gen      uint64
	closed   bool
	wg       sync.WaitGroup

	capacity int
	ttl      time.Duration
	now      func() time.Time
	shutdown context.Context
}

func newQueryVecCache(capacity int, ttl time.Duration, now func() time.Time) *queryVecCache {
	if now == nil {
		now = time.Now
	}
	return &queryVecCache{
		entries:  make(map[queryVecCacheKey]*list.Element),
		inflight: make(map[queryVecFlightKey]*queryVecFlight),
		capacity: capacity,
		ttl:      ttl,
		now:      now,
		shutdown: context.Background(),
	}
}

func (c *queryVecCache) get(ctx context.Context, key queryVecCacheKey, load func(context.Context) ([]float32, error)) ([]float32, error) {
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	if c.closed || c.shutdown.Err() != nil {
		c.mu.Unlock()
		return nil, ErrEngineClosed
	}
	if element := c.entries[key]; element != nil {
		entry := element.Value.(queryVecEntry)
		if c.now().Before(entry.expiresAt) {
			c.lru.MoveToFront(element)
			c.mu.Unlock()
			return slices.Clone(entry.vector), nil
		}
		c.remove(element)
	}

	flightKey := queryVecFlightKey{key, c.gen}
	flight := c.inflight[flightKey]
	if flight == nil {
		sharedCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		stopShutdown := context.AfterFunc(c.shutdown, cancel)
		flight = &queryVecFlight{ctx: sharedCtx, cancel: cancel, done: make(chan struct{})}
		c.inflight[flightKey] = flight
		c.wg.Add(1)
		go c.load(flightKey, flight, stopShutdown, load)
	}
	flight.waiters++
	c.mu.Unlock()

	select {
	case <-ctx.Done():
	case <-flight.ctx.Done():
	case <-flight.done:
	}
	if err := ctx.Err(); err != nil {
		c.mu.Lock()
		if c.inflight[flightKey] == flight {
			flight.waiters--
			if flight.waiters == 0 {
				delete(c.inflight, flightKey)
				flight.cancel()
			}
		}
		c.mu.Unlock()
		return nil, err
	}
	select {
	case <-flight.done:
		return slices.Clone(flight.vector), flight.err
	default:
		return nil, flight.ctx.Err()
	}
}

var errQueryVecLoadAborted = errors.New("query embedding aborted")

func (c *queryVecCache) load(key queryVecFlightKey, flight *queryVecFlight, stopShutdown func() bool, load func(context.Context) ([]float32, error)) {
	defer c.wg.Done()
	defer stopShutdown()
	defer flight.cancel()
	defer func() {
		if p := recover(); p != nil {
			flight.err = fmt.Errorf("query embedding panicked: %v", p)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		defer close(flight.done)
		if c.inflight[key] != flight {
			return
		}
		delete(c.inflight, key)
		if err := flight.ctx.Err(); err != nil {
			flight.vector, flight.err = nil, err
		}
		if c.gen == key.gen && !c.closed && flight.err == nil && len(flight.vector) > 0 && c.capacity > 0 && c.ttl > 0 {
			entry := queryVecEntry{key.queryVecCacheKey, flight.vector, c.now().Add(c.ttl)}
			c.entries[entry.key] = c.lru.PushFront(entry)
			if c.lru.Len() > c.capacity {
				c.remove(c.lru.Back())
			}
		}
	}()
	flight.err = errQueryVecLoadAborted
	vector, err := load(flight.ctx)
	flight.vector, flight.err = slices.Clone(vector), err
}

func (c *queryVecCache) remove(element *list.Element) {
	delete(c.entries, element.Value.(queryVecEntry).key)
	c.lru.Remove(element)
}

func (c *queryVecCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clear()
}

func (c *queryVecCache) clear() {
	c.gen++
	clear(c.entries)
	c.lru.Init()
}

func (c *queryVecCache) Close() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.clear()
		for _, flight := range c.inflight {
			flight.cancel()
		}
	}
	c.mu.Unlock()
	c.wg.Wait()
}
