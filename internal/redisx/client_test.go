package redisx_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/AkshayJaitly/redis-lab/internal/fakeredis"
	"github.com/AkshayJaitly/redis-lab/internal/redisx"
)

// newClient starts a fake server and a client wired to it, both torn down
// when the test ends.
func newClient(t *testing.T) *redisx.Client {
	t.Helper()
	srv, err := fakeredis.Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("start fake redis: %v", err)
	}
	t.Cleanup(func() { srv.Close() })

	c := redisx.New(redisx.Options{Addr: srv.Addr(), PoolSize: 4})
	t.Cleanup(func() { c.Close() })
	return c
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestPing(t *testing.T) {
	c := newClient(t)
	if _, err := c.Ping(ctx(t)); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestSetGetRoundTrip(t *testing.T) {
	c, x := newClient(t), ctx(t)
	if _, err := c.Do(x, "SET", "greeting", "hello"); err != nil {
		t.Fatalf("SET: %v", err)
	}
	v, err := c.Do(x, "GET", "greeting")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	if v.Text() != "hello" {
		t.Errorf("GET = %q, want hello", v.Text())
	}
}

func TestErrorReplyBecomesGoError(t *testing.T) {
	c, x := newClient(t), ctx(t)
	if _, err := c.Do(x, "NOSUCHCOMMAND"); err == nil {
		t.Error("unknown command succeeded, want error")
	}
}

func TestGetTypedValues(t *testing.T) {
	c, x := newClient(t), ctx(t)
	seed := [][]string{
		{"SET", "s", "plain"},
		{"RPUSH", "l", "a", "b", "c"},
		{"HSET", "h", "f1", "v1", "f2", "v2"},
		{"SADD", "st", "x", "y"},
		{"ZADD", "z", "1", "low", "9", "high"},
		{"XADD", "stream", "*", "kind", "login"},
	}
	for _, args := range seed {
		if _, err := c.Do(x, args...); err != nil {
			t.Fatalf("seed %v: %v", args, err)
		}
	}

	t.Run("string", func(t *testing.T) {
		kv, err := c.Get(x, "s", 100)
		if err != nil || kv.Type != "string" || kv.String != "plain" {
			t.Fatalf("got %+v, err %v", kv, err)
		}
		if kv.Size != 5 {
			t.Errorf("Size = %d, want 5", kv.Size)
		}
	})

	t.Run("list", func(t *testing.T) {
		kv, err := c.Get(x, "l", 100)
		if err != nil || kv.Type != "list" {
			t.Fatalf("got %+v, err %v", kv, err)
		}
		if len(kv.List) != 3 || kv.List[0] != "a" || kv.List[2] != "c" {
			t.Errorf("List = %q", kv.List)
		}
	})

	t.Run("hash", func(t *testing.T) {
		kv, err := c.Get(x, "h", 100)
		if err != nil || kv.Hash["f1"] != "v1" || kv.Hash["f2"] != "v2" {
			t.Fatalf("got %+v, err %v", kv, err)
		}
	})

	t.Run("set", func(t *testing.T) {
		kv, err := c.Get(x, "st", 100)
		if err != nil || len(kv.Set) != 2 {
			t.Fatalf("got %+v, err %v", kv, err)
		}
	})

	t.Run("zset ordered by score", func(t *testing.T) {
		kv, err := c.Get(x, "z", 100)
		if err != nil || len(kv.ZSet) != 2 {
			t.Fatalf("got %+v, err %v", kv, err)
		}
		if kv.ZSet[0].Member != "low" || kv.ZSet[0].Score != 1 {
			t.Errorf("first member = %+v, want low/1", kv.ZSet[0])
		}
		if kv.ZSet[1].Member != "high" || kv.ZSet[1].Score != 9 {
			t.Errorf("second member = %+v, want high/9", kv.ZSet[1])
		}
	})

	t.Run("stream", func(t *testing.T) {
		kv, err := c.Get(x, "stream", 100)
		if err != nil || len(kv.Stream) != 1 {
			t.Fatalf("got %+v, err %v", kv, err)
		}
		if kv.Stream[0].Fields["kind"] != "login" {
			t.Errorf("Fields = %v", kv.Stream[0].Fields)
		}
	})
}

func TestGetMissingKey(t *testing.T) {
	c := newClient(t)
	if _, err := c.Get(ctx(t), "nope", 10); err == nil {
		t.Error("Get on missing key succeeded, want error")
	}
}

func TestScanPagesThroughKeyspace(t *testing.T) {
	c, x := newClient(t), ctx(t)
	const total = 25
	for i := 0; i < total; i++ {
		if _, err := c.Do(x, "SET", "k:"+string(rune('a'+i)), "v"); err != nil {
			t.Fatal(err)
		}
	}

	seen := map[string]bool{}
	cursor := "0"
	for steps := 0; steps < 50; steps++ {
		page, err := c.Scan(x, cursor, "", "", 10)
		if err != nil {
			t.Fatalf("Scan: %v", err)
		}
		for _, k := range page.Keys {
			seen[k.Key] = true
			if k.Type != "string" {
				t.Errorf("key %s has type %q, want string", k.Key, k.Type)
			}
		}
		if page.Done {
			break
		}
		cursor = page.Cursor
	}

	if len(seen) != total {
		t.Errorf("scanned %d distinct keys, want %d", len(seen), total)
	}
}

func TestScanMatchFilters(t *testing.T) {
	c, x := newClient(t), ctx(t)
	for _, k := range []string{"user:1", "user:2", "session:1"} {
		if _, err := c.Do(x, "SET", k, "v"); err != nil {
			t.Fatal(err)
		}
	}
	page, err := c.Scan(x, "0", "user:*", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Keys) != 2 {
		t.Errorf("matched %d keys, want 2: %+v", len(page.Keys), page.Keys)
	}
}

func TestTTLIsReported(t *testing.T) {
	c, x := newClient(t), ctx(t)
	if _, err := c.Do(x, "SET", "temp", "v", "EX", "100"); err != nil {
		t.Fatal(err)
	}
	kv, err := c.Get(x, "temp", 10)
	if err != nil {
		t.Fatal(err)
	}
	if kv.TTL <= 0 || kv.TTL > 100 {
		t.Errorf("TTL = %d, want 0 < ttl <= 100", kv.TTL)
	}
}

// Redis stores a HyperLogLog inside a string, so TYPE must not report "set"
// even though the fake tracks registers as a set internally.
func TestHyperLogLogReportsAsString(t *testing.T) {
	c, x := newClient(t), ctx(t)
	if _, err := c.Do(x, "PFADD", "visitors", "u1", "u2", "u3"); err != nil {
		t.Fatal(err)
	}

	kv, err := c.Get(x, "visitors", 10)
	if err != nil {
		t.Fatal(err)
	}
	if kv.Type != "string" {
		t.Errorf("TYPE = %q, want string", kv.Type)
	}

	count, err := c.Do(x, "PFCOUNT", "visitors")
	if err != nil {
		t.Fatal(err)
	}
	if count.Int != 3 {
		t.Errorf("PFCOUNT = %d, want 3", count.Int)
	}
}

func TestInfoParsesSections(t *testing.T) {
	info, err := newClient(t).Info(ctx(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if info.Raw["redis_version"] == "" {
		t.Error("redis_version missing from INFO")
	}
	if _, ok := info.Sections["memory"]; !ok {
		t.Errorf("memory section missing, have %v", keysOf(info.Sections))
	}
}

func TestPoolHandlesConcurrentCommands(t *testing.T) {
	c, x := newClient(t), ctx(t)
	var wg sync.WaitGroup
	errs := make(chan error, 50)

	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := c.Do(x, "INCR", "counter"); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent INCR: %v", err)
	}
	v, err := c.Do(x, "GET", "counter")
	if err != nil {
		t.Fatal(err)
	}
	if v.Text() != "50" {
		t.Errorf("counter = %s, want 50", v.Text())
	}
}

func TestDialFailureIsReported(t *testing.T) {
	c := redisx.New(redisx.Options{Addr: "127.0.0.1:1", DialTimeout: time.Second})
	defer c.Close()
	if _, err := c.Ping(ctx(t)); err == nil {
		t.Error("Ping to closed port succeeded, want error")
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
