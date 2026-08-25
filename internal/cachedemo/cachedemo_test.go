package cachedemo_test

import (
	"context"
	"testing"
	"time"

	"github.com/AkshayJaitly/redis-lab/internal/cachedemo"
	"github.com/AkshayJaitly/redis-lab/internal/fakeredis"
	"github.com/AkshayJaitly/redis-lab/internal/redisx"
)

// newCache wires a cache over a fake Redis with a fast origin, so the tests
// exercise the logic without paying a realistic latency.
func newCache(t *testing.T, originDelay time.Duration) *cachedemo.Cache {
	t.Helper()
	srv, err := fakeredis.Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("start fake redis: %v", err)
	}
	t.Cleanup(func() { srv.Close() })

	rdb := redisx.New(redisx.Options{Addr: srv.Addr()})
	t.Cleanup(func() { rdb.Close() })

	return cachedemo.New(rdb, cachedemo.NewOrigin(originDelay), "test:product:")
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestFirstReadMissesAndSecondHits(t *testing.T) {
	c, x := newCache(t, 40*time.Millisecond), ctx(t)

	first, err := c.Fetch(x, "1", 60)
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if first.Hit {
		t.Error("first read was a hit; the cache should have been cold")
	}
	if first.OriginMs <= 0 {
		t.Errorf("miss did not record origin time: %+v", first)
	}

	second, err := c.Fetch(x, "1", 60)
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if !second.Hit {
		t.Error("second read was a miss; the write-back did not take")
	}
	if second.Record.Name != first.Record.Name {
		t.Errorf("cached record differs: %q vs %q", second.Record.Name, first.Record.Name)
	}
}

func TestHitDoesNotTouchTheOrigin(t *testing.T) {
	c, x := newCache(t, 30*time.Millisecond), ctx(t)

	if _, err := c.Fetch(x, "2", 60); err != nil {
		t.Fatal(err)
	}
	before := c.Origin().Queries()

	for i := 0; i < 5; i++ {
		if _, err := c.Fetch(x, "2", 60); err != nil {
			t.Fatal(err)
		}
	}

	if after := c.Origin().Queries(); after != before {
		t.Errorf("origin was queried %d extra times during cache hits", after-before)
	}
}

func TestHitIsFasterThanMiss(t *testing.T) {
	c, x := newCache(t, 60*time.Millisecond), ctx(t)

	miss, err := c.Fetch(x, "3", 60)
	if err != nil {
		t.Fatal(err)
	}
	hit, err := c.Fetch(x, "3", 60)
	if err != nil {
		t.Fatal(err)
	}

	if hit.TotalMs >= miss.TotalMs {
		t.Errorf("hit (%.2fms) was not faster than miss (%.2fms)", hit.TotalMs, miss.TotalMs)
	}
}

func TestInvalidateForcesTheNextReadToMiss(t *testing.T) {
	c, x := newCache(t, 20*time.Millisecond), ctx(t)

	if _, err := c.Fetch(x, "4", 60); err != nil {
		t.Fatal(err)
	}
	removed, err := c.Invalidate(x, "4")
	if err != nil {
		t.Fatal(err)
	}
	if !removed {
		t.Fatal("Invalidate reported nothing removed")
	}

	again, err := c.Fetch(x, "4", 60)
	if err != nil {
		t.Fatal(err)
	}
	if again.Hit {
		t.Error("read after invalidation was a hit")
	}
}

func TestInvalidateAllClearsEveryEntry(t *testing.T) {
	c, x := newCache(t, 10*time.Millisecond), ctx(t)

	for _, rec := range c.Origin().All() {
		if _, err := c.Fetch(x, rec.ID, 60); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := c.InvalidateAll(x)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(len(c.Origin().All())); removed != want {
		t.Errorf("removed %d entries, want %d", removed, want)
	}

	entries, err := c.Entries(x)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Cached {
			t.Errorf("%s still cached after InvalidateAll", e.Record.ID)
		}
	}
}

func TestEntriesReportsTTL(t *testing.T) {
	c, x := newCache(t, 10*time.Millisecond), ctx(t)

	if _, err := c.Fetch(x, "5", 120); err != nil {
		t.Fatal(err)
	}

	entries, err := c.Entries(x)
	if err != nil {
		t.Fatal(err)
	}

	var found bool
	for _, e := range entries {
		if e.Record.ID != "5" {
			if e.Cached {
				t.Errorf("record %s should be cold", e.Record.ID)
			}
			continue
		}
		found = true
		if !e.Cached {
			t.Error("record 5 should be cached")
		}
		if e.TTL <= 0 || e.TTL > 120 {
			t.Errorf("TTL = %d, want 0 < ttl <= 120", e.TTL)
		}
	}
	if !found {
		t.Error("record 5 missing from Entries")
	}
}

func TestStatsTrackHitsAndMisses(t *testing.T) {
	c, x := newCache(t, 20*time.Millisecond), ctx(t)

	if _, err := c.Fetch(x, "6", 60); err != nil { // miss
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ { // three hits
		if _, err := c.Fetch(x, "6", 60); err != nil {
			t.Fatal(err)
		}
	}

	s := c.Stats()
	if s.Misses != 1 || s.Hits != 3 {
		t.Errorf("got %d hits / %d misses, want 3/1", s.Hits, s.Misses)
	}
	if want := 75.0; s.HitRate < want-0.1 || s.HitRate > want+0.1 {
		t.Errorf("hit rate = %.2f, want %.0f", s.HitRate, want)
	}
	if s.Speedup <= 1 {
		t.Errorf("speedup = %.2f, want > 1", s.Speedup)
	}
}

func TestUnknownRecordIsAnError(t *testing.T) {
	c := newCache(t, 10*time.Millisecond)
	if _, err := c.Fetch(ctx(t), "does-not-exist", 60); err == nil {
		t.Error("fetching an unknown id succeeded, want error")
	}
}

func TestCorruptCacheEntryFallsBackToTheOrigin(t *testing.T) {
	c, x := newCache(t, 20*time.Millisecond), ctx(t)

	// Warm it, then scribble over the cached JSON.
	if _, err := c.Fetch(x, "7", 60); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Client().Do(x, "SET", "test:product:7", "not json at all"); err != nil {
		t.Fatal(err)
	}

	res, err := c.Fetch(x, "7", 60)
	if err != nil {
		t.Fatalf("fetch over corrupt entry: %v", err)
	}
	if res.Hit {
		t.Error("an undecodable entry was reported as a hit")
	}
	if res.Record.ID != "7" {
		t.Errorf("recovered record = %+v, want id 7", res.Record)
	}
}
