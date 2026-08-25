// Package api exposes the Redis explorer over HTTP as JSON.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AkshayJaitly/redis-lab/internal/cachedemo"
	"github.com/AkshayJaitly/redis-lab/internal/redisx"
)

// Server wires the HTTP routes to a Redis client.
type Server struct {
	rdb        *redisx.Client
	mode       redisx.Mode
	version    string
	log        *slog.Logger
	cache      *cachedemo.Cache
	static     fs.FS
	playground fs.FS
	mux        *http.ServeMux
}

// Config configures a Server.
type Config struct {
	Client *redisx.Client
	Mode   redisx.Mode
	Logger *slog.Logger
	// Version is reported by /api/health.
	Version string
	// Cache backs the cache-aside demo. Nil disables those routes.
	Cache *cachedemo.Cache
	// Static is the file system served at "/". Nil disables the UI.
	Static fs.FS
	// Playground is the static site served at "/playground/". Nil disables it.
	Playground fs.FS
}

// New builds the router.
func New(cfg Config) *Server {
	s := &Server{
		rdb:        cfg.Client,
		mode:       cfg.Mode,
		version:    cfg.Version,
		cache:      cfg.Cache,
		log:        cfg.Logger,
		static:     cfg.Static,
		playground: cfg.Playground,
		mux:        http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/info", s.handleInfo)
	s.mux.HandleFunc("GET /api/keys", s.handleKeys)
	s.mux.HandleFunc("GET /api/key", s.handleKey)
	s.mux.HandleFunc("DELETE /api/key", s.handleDeleteKey)
	s.mux.HandleFunc("POST /api/exec", s.handleExec)
	s.mux.HandleFunc("GET /api/stats", s.handleStats)

	if s.cache != nil {
		s.mux.HandleFunc("GET /api/cache/entries", s.handleCacheEntries)
		s.mux.HandleFunc("POST /api/cache/fetch", s.handleCacheFetch)
		s.mux.HandleFunc("DELETE /api/cache/entry", s.handleCacheInvalidate)
		s.mux.HandleFunc("POST /api/cache/flush", s.handleCacheFlush)
		s.mux.HandleFunc("POST /api/cache/reset", s.handleCacheReset)
	}

	if s.playground != nil {
		s.mux.Handle("/playground/", http.StripPrefix("/playground/", http.FileServer(http.FS(s.playground))))
	}
	if s.static != nil {
		s.mux.Handle("/", http.FileServer(http.FS(s.static)))
	}
}

// ServeHTTP applies logging and a request timeout around the router.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	s.mux.ServeHTTP(rec, r.WithContext(ctx))

	if strings.HasPrefix(r.URL.Path, "/api/") {
		s.log.Info("request",
			"method", r.Method, "path", r.URL.Path,
			"status", rec.status, "dur", time.Since(start).Round(time.Microsecond))
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// --- handlers ---------------------------------------------------------------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	latency, err := s.rdb.Ping(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok": false, "addr": s.rdb.Addr(), "error": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"version":    s.version,
		"addr":       s.rdb.Addr(),
		"db":         s.rdb.DB(),
		"mode":       string(s.mode),
		"latency_ms": float64(latency.Microseconds()) / 1000,
	})
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	info, err := s.rdb.Info(r.Context(), r.URL.Query().Get("section"))
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, err := s.rdb.Scan(r.Context(),
		q.Get("cursor"), q.Get("match"), q.Get("type"), atoiOr(q.Get("count"), 100))
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleKey(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if key == "" {
		writeError(w, http.StatusBadRequest, errors.New("missing key parameter"))
		return
	}
	kv, err := s.rdb.Get(r.Context(), key, atoiOr(r.URL.Query().Get("limit"), 500))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, kv)
}

func (s *Server) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if key == "" {
		writeError(w, http.StatusBadRequest, errors.New("missing key parameter"))
		return
	}
	if err := redisx.Check(s.mode, []string{"DEL", key}); err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	v, err := s.rdb.Do(r.Context(), "DEL", key)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": v.Int})
}

type execRequest struct {
	Command string `json:"command"`
}

type execResponse struct {
	Command  []string `json:"command"`
	Reply    string   `json:"reply"`
	Kind     string   `json:"kind"`
	IsError  bool     `json:"is_error"`
	Duration float64  `json:"duration_ms"`
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	var req execRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	args, err := redisx.Tokenize(req.Command)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := redisx.Check(s.mode, args); err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}

	start := time.Now()
	v, err := s.rdb.Do(r.Context(), args...)
	elapsed := float64(time.Since(start).Microseconds()) / 1000

	// A RESP error reply is a valid result to display, not a transport failure.
	if err != nil && !v.IsError() {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, execResponse{
		Command:  args,
		Reply:    v.String(),
		Kind:     string(rune(v.Kind)),
		IsError:  v.IsError(),
		Duration: elapsed,
	})
}

// handleStats returns the handful of INFO fields the dashboard charts.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	info, err := s.rdb.Info(r.Context(), "")
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}

	num := func(field string) float64 {
		f, _ := strconv.ParseFloat(info.Raw[field], 64)
		return f
	}
	var totalKeys int64
	for _, n := range info.Keyspace {
		totalKeys += n
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ts":                   time.Now().UnixMilli(),
		"version":              info.Raw["redis_version"],
		"mode":                 info.Raw["redis_mode"],
		"uptime_seconds":       num("uptime_in_seconds"),
		"connected_clients":    num("connected_clients"),
		"used_memory":          num("used_memory"),
		"used_memory_human":    info.Raw["used_memory_human"],
		"used_memory_peak":     num("used_memory_peak"),
		"maxmemory":            num("maxmemory"),
		"maxmemory_policy":     info.Raw["maxmemory_policy"],
		"ops_per_sec":          num("instantaneous_ops_per_sec"),
		"total_commands":       num("total_commands_processed"),
		"keyspace_hits":        num("keyspace_hits"),
		"keyspace_misses":      num("keyspace_misses"),
		"evicted_keys":         num("evicted_keys"),
		"expired_keys":         num("expired_keys"),
		"total_keys":           totalKeys,
		"keyspace":             info.Keyspace,
		"connected_slaves":     num("connected_slaves"),
		"rejected_connections": num("rejected_connections"),
	})
}

// --- cache-aside demo -------------------------------------------------------

// writeAllowed reports whether the demo may write to Redis under the active
// mode. Cache-aside is a read that repopulates, so it needs write permission.
func (s *Server) writeAllowed() error {
	return redisx.Check(s.mode, []string{"SET", s.cache.Prefix() + "x", "v"})
}

func (s *Server) handleCacheEntries(w http.ResponseWriter, r *http.Request) {
	entries, err := s.cache.Entries(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":  entries,
		"stats":    s.cache.Stats(),
		"prefix":   s.cache.Prefix(),
		"writable": s.writeAllowed() == nil,
	})
}

type cacheFetchRequest struct {
	ID  string `json:"id"`
	TTL int    `json:"ttl"`
}

func (s *Server) handleCacheFetch(w http.ResponseWriter, r *http.Request) {
	var req cacheFetchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.ID == "" {
		writeError(w, http.StatusBadRequest, errors.New("missing id"))
		return
	}
	if err := s.writeAllowed(); err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}

	result, err := s.cache.Fetch(r.Context(), req.ID, req.TTL)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": result, "stats": s.cache.Stats()})
}

func (s *Server) handleCacheInvalidate(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, errors.New("missing id parameter"))
		return
	}
	if err := s.writeAllowed(); err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	removed, err := s.cache.Invalidate(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": removed})
}

func (s *Server) handleCacheFlush(w http.ResponseWriter, r *http.Request) {
	if err := s.writeAllowed(); err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	removed, err := s.cache.InvalidateAll(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": removed})
}

func (s *Server) handleCacheReset(w http.ResponseWriter, _ *http.Request) {
	s.cache.Reset()
	writeJSON(w, http.StatusOK, map[string]any{"stats": s.cache.Stats()})
}

// --- helpers ----------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func atoiOr(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return def
}
