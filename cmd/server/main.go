// Command server runs the redis-lab explorer: a JSON API over a live Redis
// instance plus the single-page UI that drives it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AkshayJaitly/redis-lab/docs"
	"github.com/AkshayJaitly/redis-lab/internal/api"
	"github.com/AkshayJaitly/redis-lab/internal/cachedemo"
	"github.com/AkshayJaitly/redis-lab/internal/fakeredis"
	"github.com/AkshayJaitly/redis-lab/internal/redisx"
	"github.com/AkshayJaitly/redis-lab/web"
)

// version is stamped at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "redis-lab:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		listen   = flag.String("listen", env("LISTEN", ":8080"), "HTTP listen address")
		addr     = flag.String("redis", env("REDIS_ADDR", "127.0.0.1:6379"), "Redis address host:port")
		user     = flag.String("user", env("REDIS_USERNAME", ""), "Redis ACL username")
		pass     = flag.String("password", env("REDIS_PASSWORD", ""), "Redis password")
		db       = flag.Int("db", envInt("REDIS_DB", 0), "Redis database index")
		useTLS   = flag.Bool("tls", env("REDIS_TLS", "") != "", "connect with TLS")
		skipVfy  = flag.Bool("tls-skip-verify", false, "skip TLS certificate verification")
		modeFlag = flag.String("mode", env("MODE", "readwrite"), "command policy: readonly, readwrite or unrestricted")
		pool     = flag.Int("pool", envInt("POOL_SIZE", 8), "max pooled connections")
		seed     = flag.Bool("seed", false, "write a demo dataset, then exit")
		originMs = flag.Int("origin-latency", envInt("ORIGIN_LATENCY_MS", 320), "simulated origin latency for the cache demo, in ms")
		demo     = flag.Bool("demo", false, "run against an in-process fake Redis, pre-seeded (no server needed)")
	)
	flag.Parse()

	mode, err := redisx.ParseMode(*modeFlag)
	if err != nil {
		return err
	}

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if *demo {
		fake, err := fakeredis.Start("127.0.0.1:0")
		if err != nil {
			return fmt.Errorf("start demo server: %w", err)
		}
		defer fake.Close()
		*addr, *pass, *user, *db = fake.Addr(), "", "", 0
		log.Info("demo mode: in-process fake redis", "addr", fake.Addr())
	}

	rdb := redisx.New(redisx.Options{
		Addr:          *addr,
		Username:      *user,
		Password:      *pass,
		DB:            *db,
		UseTLS:        *useTLS,
		TLSSkipVerify: *skipVfy,
		PoolSize:      *pool,
	})
	defer rdb.Close()

	if *demo {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := seedDemoData(ctx, rdb, log); err != nil {
			cancel()
			return err
		}
		cancel()
	}

	if *seed {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return seedDemoData(ctx, rdb, log)
	}

	// A failed probe is a warning, not a fatal: the server should still come
	// up so the UI can show the connection error.
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 3*time.Second)
	if latency, err := rdb.Ping(probeCtx); err != nil {
		log.Warn("redis unreachable at startup", "addr", *addr, "err", err)
	} else {
		log.Info("connected to redis", "addr", *addr, "db", *db, "latency", latency.Round(time.Microsecond))
	}
	cancelProbe()

	// The origin's latency is what makes the cache demo legible: a few hundred
	// milliseconds is a realistic uncached database read.
	demoCache := cachedemo.New(rdb, cachedemo.NewOrigin(time.Duration(*originMs)*time.Millisecond), "")

	srv := &http.Server{
		Addr:              *listen,
		Handler:           api.New(api.Config{Client: rdb, Mode: mode, Logger: log, Version: version, Cache: demoCache, Static: web.Files, Playground: docs.Files}),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "version", version, "addr", *listen, "mode", string(mode), "ui", "http://localhost"+portOf(*listen))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		return err
	case <-stop:
		log.Info("shutting down")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(ctx)
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return n
	}
	return def
}

// portOf turns a listen address into something clickable in the log line.
func portOf(listen string) string {
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		return listen[i:]
	}
	return ":" + listen
}
