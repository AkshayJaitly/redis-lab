package main

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand"
	"strconv"
	"time"

	"github.com/AkshayJaitly/redis-lab/internal/redisx"
)

// seedDemoData writes one key of every type redis-lab can render, so the UI
// has something to show against a fresh server.
func seedDemoData(ctx context.Context, rdb *redisx.Client, log *slog.Logger) error {
	commands := [][]string{
		{"SET", "demo:string:greeting", "hello from redis-lab"},
		{"SET", "demo:string:counter", "0"},
		{"SET", "demo:string:session:abc123", `{"user":"akshay","role":"admin"}`, "EX", "3600"},

		{"DEL", "demo:list:queue"},
		{"RPUSH", "demo:list:queue", "job-1", "job-2", "job-3", "job-4"},

		{"DEL", "demo:hash:user:1"},
		{"HSET", "demo:hash:user:1", "name", "Ada Lovelace", "email", "ada@example.com", "plan", "pro"},

		{"DEL", "demo:set:tags"},
		{"SADD", "demo:set:tags", "go", "redis", "protocol", "cache", "gateway"},

		{"DEL", "demo:zset:leaderboard"},
		{"ZADD", "demo:zset:leaderboard", "980", "alice", "870", "bob", "1240", "carol", "610", "dan"},

		{"DEL", "demo:stream:events"},
		{"XADD", "demo:stream:events", "*", "type", "login", "user", "alice"},
		{"XADD", "demo:stream:events", "*", "type", "purchase", "user", "bob", "amount", "42.50"},
		{"XADD", "demo:stream:events", "*", "type", "logout", "user", "alice"},

		{"DEL", "demo:hll:visitors"},
		{"PFADD", "demo:hll:visitors", "u1", "u2", "u3", "u4", "u5"},
	}

	for _, args := range commands {
		if _, err := rdb.Do(ctx, args...); err != nil {
			return fmt.Errorf("seed %s: %w", args[0], err)
		}
	}

	// A spread of TTLs makes the expiry column in the browser interesting.
	for i := 0; i < 12; i++ {
		key := "demo:cache:page:" + strconv.Itoa(i)
		ttl := strconv.Itoa(60 + rand.Intn(3600))
		if _, err := rdb.Do(ctx, "SET", key, "cached body "+strconv.Itoa(i), "EX", ttl); err != nil {
			return fmt.Errorf("seed cache key: %w", err)
		}
	}

	log.Info("demo dataset written", "keys", len(commands)+12, "prefix", "demo:", "at", time.Now().Format(time.Kitchen))
	return nil
}
