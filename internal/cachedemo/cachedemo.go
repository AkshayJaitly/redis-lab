// Package cachedemo implements the cache-aside pattern against a deliberately
// slow origin, so the explorer can show what Redis is actually buying you.
//
// The origin stands in for a database that takes a few hundred milliseconds to
// answer. Every read goes through Cache.Fetch, which looks in Redis first and
// only falls through to the origin on a miss, writing the result back with a
// TTL. The latency difference between those two paths is the entire point.
package cachedemo

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/AkshayJaitly/redis-lab/internal/redisx"
)

// Record is one row in the simulated catalogue.
type Record struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Category string  `json:"category"`
	Price    float64 `json:"price"`
	Stock    int     `json:"stock"`
}

// Origin is the slow backing store Redis sits in front of.
type Origin struct {
	delay   time.Duration
	records map[string]Record

	mu      sync.Mutex
	queries int64
}

// NewOrigin builds the demo catalogue. delay is the artificial latency each
// query pays, standing in for a real database round trip.
func NewOrigin(delay time.Duration) *Origin {
	rows := []Record{
		{"1", "Mechanical keyboard", "peripherals", 149.00, 42},
		{"2", "27-inch monitor", "displays", 379.50, 13},
		{"3", "USB-C dock", "peripherals", 89.99, 87},
		{"4", "Noise-cancelling headphones", "audio", 279.00, 25},
		{"5", "Standing desk", "furniture", 620.00, 6},
		{"6", "Ergonomic chair", "furniture", 445.00, 9},
		{"7", "4K webcam", "video", 119.95, 54},
		{"8", "Desk lamp", "lighting", 64.00, 120},
	}

	byID := make(map[string]Record, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	return &Origin{delay: delay, records: byID}
}

// Query returns a record after paying the origin's latency cost. It respects
// context cancellation so a client that gives up does not pin a goroutine.
func (o *Origin) Query(ctx context.Context, id string) (Record, time.Duration, error) {
	// A little jitter keeps the numbers from looking synthetic.
	wait := o.delay + time.Duration(rand.Int63n(int64(o.delay/4)))

	start := time.Now()
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return Record{}, time.Since(start), ctx.Err()
	}

	o.mu.Lock()
	o.queries++
	o.mu.Unlock()

	rec, ok := o.records[id]
	if !ok {
		return Record{}, time.Since(start), fmt.Errorf("no record with id %q", id)
	}
	return rec, time.Since(start), nil
}

// Queries reports how many times the origin has actually been hit.
func (o *Origin) Queries() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.queries
}

// All returns the catalogue in a stable order, for the UI's record list.
func (o *Origin) All() []Record {
	out := make([]Record, 0, len(o.records))
	for _, r := range o.records {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := strconv.Atoi(out[i].ID)
		b, _ := strconv.Atoi(out[j].ID)
		return a < b
	})
	return out
}

// Cache reads through Redis to the origin.
type Cache struct {
	rdb    *redisx.Client
	origin *Origin
	prefix string

	mu           sync.Mutex
	hits, misses int64
	hitNanos     int64
	missNanos    int64
}

// New wires a cache in front of origin. Every key it writes is namespaced with
// prefix so the demo can invalidate exactly its own keys and nothing else.
func New(rdb *redisx.Client, origin *Origin, prefix string) *Cache {
	if prefix == "" {
		prefix = "cachedemo:product:"
	}
	return &Cache{rdb: rdb, origin: origin, prefix: prefix}
}

// Client exposes the underlying Redis client, so tests can reach past the
// cache to tamper with what it stored.
func (c *Cache) Client() *redisx.Client { return c.rdb }

// Prefix reports the key namespace the demo owns.
func (c *Cache) Prefix() string { return c.prefix }

// Origin exposes the backing store, for listing records.
func (c *Cache) Origin() *Origin { return c.origin }

func (c *Cache) key(id string) string { return c.prefix + id }

// Result describes one read, and where it was served from.
type Result struct {
	Hit      bool    `json:"hit"`
	Key      string  `json:"key"`
	Record   Record  `json:"record"`
	TotalMs  float64 `json:"total_ms"`
	OriginMs float64 `json:"origin_ms"`
	TTL      int64   `json:"ttl"`
	At       int64   `json:"at"`
}

// Fetch reads a record through the cache. On a miss it queries the origin and
// writes the result back with the given TTL — the cache-aside pattern.
func (c *Cache) Fetch(ctx context.Context, id string, ttlSeconds int) (Result, error) {
	if ttlSeconds <= 0 {
		ttlSeconds = 60
	}
	key := c.key(id)
	start := time.Now()

	// 1. Look in the cache.
	v, err := c.rdb.Do(ctx, "GET", key)
	if err != nil {
		return Result{}, fmt.Errorf("cache read: %w", err)
	}

	if !v.Null && v.Text() != "" {
		var rec Record
		if jsonErr := json.Unmarshal([]byte(v.Text()), &rec); jsonErr == nil {
			ttl := int64(-1)
			if t, err := c.rdb.Do(ctx, "TTL", key); err == nil {
				ttl = t.Int
			}
			elapsed := time.Since(start)
			c.record(true, elapsed)
			return Result{
				Hit: true, Key: key, Record: rec,
				TotalMs: ms(elapsed), TTL: ttl, At: time.Now().UnixMilli(),
			}, nil
		}
		// A value we cannot decode is worse than no value: drop it and refill.
		_, _ = c.rdb.Do(ctx, "DEL", key)
	}

	// 2. Miss — pay the origin.
	rec, originTook, err := c.origin.Query(ctx, id)
	if err != nil {
		return Result{}, err
	}

	// 3. Write back with a TTL so the entry cannot go stale forever.
	payload, err := json.Marshal(rec)
	if err != nil {
		return Result{}, fmt.Errorf("encode record: %w", err)
	}
	if _, err := c.rdb.Do(ctx, "SET", key, string(payload), "EX", strconv.Itoa(ttlSeconds)); err != nil {
		return Result{}, fmt.Errorf("cache write: %w", err)
	}

	elapsed := time.Since(start)
	c.record(false, elapsed)
	return Result{
		Hit: false, Key: key, Record: rec,
		TotalMs: ms(elapsed), OriginMs: ms(originTook),
		TTL: int64(ttlSeconds), At: time.Now().UnixMilli(),
	}, nil
}

// Invalidate drops one record's cache entry.
func (c *Cache) Invalidate(ctx context.Context, id string) (bool, error) {
	v, err := c.rdb.Do(ctx, "DEL", c.key(id))
	if err != nil {
		return false, err
	}
	return v.Int > 0, nil
}

// InvalidateAll drops every key the demo owns, and only those.
func (c *Cache) InvalidateAll(ctx context.Context) (int64, error) {
	var removed int64
	for _, rec := range c.origin.All() {
		v, err := c.rdb.Do(ctx, "DEL", c.key(rec.ID))
		if err != nil {
			return removed, err
		}
		removed += v.Int
	}
	return removed, nil
}

// Entry is the cache state of one record, for the UI's list.
type Entry struct {
	Record Record `json:"record"`
	Cached bool   `json:"cached"`
	TTL    int64  `json:"ttl"`
}

// Entries reports which records are currently cached and for how much longer.
func (c *Cache) Entries(ctx context.Context) ([]Entry, error) {
	records := c.origin.All()
	out := make([]Entry, 0, len(records))
	for _, rec := range records {
		e := Entry{Record: rec, TTL: -2}
		v, err := c.rdb.Do(ctx, "TTL", c.key(rec.ID))
		if err != nil {
			return nil, err
		}
		e.TTL = v.Int
		e.Cached = v.Int != -2
		out = append(out, e)
	}
	return out, nil
}

// Stats summarises what the cache has saved so far.
type Stats struct {
	Hits          int64   `json:"hits"`
	Misses        int64   `json:"misses"`
	HitRate       float64 `json:"hit_rate"`
	AvgHitMs      float64 `json:"avg_hit_ms"`
	AvgMissMs     float64 `json:"avg_miss_ms"`
	Speedup       float64 `json:"speedup"`
	OriginQueries int64   `json:"origin_queries"`
	SavedMs       float64 `json:"saved_ms"`
}

// Stats returns a snapshot of the counters.
func (c *Cache) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()

	s := Stats{Hits: c.hits, Misses: c.misses, OriginQueries: c.origin.Queries()}
	total := c.hits + c.misses
	if total > 0 {
		s.HitRate = 100 * float64(c.hits) / float64(total)
	}
	if c.hits > 0 {
		s.AvgHitMs = ms(time.Duration(c.hitNanos / c.hits))
	}
	if c.misses > 0 {
		s.AvgMissMs = ms(time.Duration(c.missNanos / c.misses))
	}
	if s.AvgHitMs > 0 && s.AvgMissMs > 0 {
		s.Speedup = s.AvgMissMs / s.AvgHitMs
	}
	// Every hit is one origin round trip that never happened.
	s.SavedMs = float64(c.hits) * s.AvgMissMs
	return s
}

// Reset clears the demo's counters without touching the keyspace.
func (c *Cache) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hits, c.misses, c.hitNanos, c.missNanos = 0, 0, 0, 0
}

func (c *Cache) record(hit bool, took time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if hit {
		c.hits++
		c.hitNanos += took.Nanoseconds()
		return
	}
	c.misses++
	c.missNanos += took.Nanoseconds()
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
