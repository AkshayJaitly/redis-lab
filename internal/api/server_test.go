package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/AkshayJaitly/redis-lab/internal/api"
	"github.com/AkshayJaitly/redis-lab/internal/fakeredis"
	"github.com/AkshayJaitly/redis-lab/internal/redisx"
)

func newServer(t *testing.T, mode redisx.Mode) (*httptest.Server, *redisx.Client) {
	t.Helper()
	fake, err := fakeredis.Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("start fake redis: %v", err)
	}
	t.Cleanup(func() { fake.Close() })

	rdb := redisx.New(redisx.Options{Addr: fake.Addr()})
	t.Cleanup(func() { rdb.Close() })

	h := api.New(api.Config{
		Client: rdb,
		Mode:   mode,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts, rdb
}

func getJSON(t *testing.T, ts *httptest.Server, path string, into any) int {
	t.Helper()
	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	if into != nil {
		if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}
	return resp.StatusCode
}

func exec(t *testing.T, ts *httptest.Server, command string, into any) int {
	t.Helper()
	body := strings.NewReader(`{"command":` + strconv.Quote(command) + `}`)
	resp, err := http.Post(ts.URL+"/api/exec", "application/json", body)
	if err != nil {
		t.Fatalf("POST /api/exec: %v", err)
	}
	defer resp.Body.Close()
	if into != nil {
		if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
			t.Fatalf("decode exec: %v", err)
		}
	}
	return resp.StatusCode
}

func TestHealth(t *testing.T) {
	ts, _ := newServer(t, redisx.ModeReadWrite)

	var got struct {
		OK   bool   `json:"ok"`
		Mode string `json:"mode"`
	}
	if code := getJSON(t, ts, "/api/health", &got); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if !got.OK || got.Mode != "readwrite" {
		t.Errorf("got %+v", got)
	}
}

func TestExecRunsCommand(t *testing.T) {
	ts, _ := newServer(t, redisx.ModeReadWrite)

	var set struct{ Reply string }
	if code := exec(t, ts, `SET greeting "hello world"`, &set); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if set.Reply != "OK" {
		t.Errorf("SET reply = %q, want OK", set.Reply)
	}

	var get struct{ Reply string }
	exec(t, ts, "GET greeting", &get)
	if get.Reply != "hello world" {
		t.Errorf("GET reply = %q, want 'hello world'", get.Reply)
	}
}

func TestExecSurfacesRedisErrorAsResult(t *testing.T) {
	ts, _ := newServer(t, redisx.ModeReadWrite)

	var got struct {
		IsError bool   `json:"is_error"`
		Reply   string `json:"reply"`
	}
	// A bad command is a displayable reply, not a transport failure.
	if code := exec(t, ts, "NOSUCHCOMMAND", &got); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if !got.IsError || !strings.Contains(got.Reply, "unknown command") {
		t.Errorf("got %+v", got)
	}
}

func TestExecRefusesWriteInReadOnlyMode(t *testing.T) {
	ts, _ := newServer(t, redisx.ModeReadOnly)
	if code := exec(t, ts, "SET k v", nil); code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", code)
	}
	if code := exec(t, ts, "GET k", nil); code != http.StatusOK {
		t.Errorf("read status = %d, want 200", code)
	}
}

func TestExecRejectsUnparseableCommand(t *testing.T) {
	ts, _ := newServer(t, redisx.ModeReadWrite)
	if code := exec(t, ts, `SET k "unbalanced`, nil); code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", code)
	}
}

func TestKeysListsSeededKeys(t *testing.T) {
	ts, rdb := newServer(t, redisx.ModeReadWrite)
	for _, k := range []string{"a", "b", "c"} {
		if _, err := rdb.Do(context.Background(), "SET", k, "v"); err != nil {
			t.Fatal(err)
		}
	}

	var page redisx.ScanPage
	if code := getJSON(t, ts, "/api/keys?count=100", &page); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(page.Keys) != 3 {
		t.Errorf("got %d keys, want 3: %+v", len(page.Keys), page.Keys)
	}
	if !page.Done {
		t.Error("Done = false, want true after a full page")
	}
}

func TestKeyDetail(t *testing.T) {
	ts, rdb := newServer(t, redisx.ModeReadWrite)
	if _, err := rdb.Do(context.Background(), "HSET", "user:1", "name", "Ada"); err != nil {
		t.Fatal(err)
	}

	var kv redisx.KeyValue
	if code := getJSON(t, ts, "/api/key?key=user:1", &kv); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if kv.Type != "hash" || kv.Hash["name"] != "Ada" {
		t.Errorf("got %+v", kv)
	}
}

func TestKeyDetailMissing(t *testing.T) {
	ts, _ := newServer(t, redisx.ModeReadWrite)
	if code := getJSON(t, ts, "/api/key?key=absent", nil); code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", code)
	}
	if code := getJSON(t, ts, "/api/key", nil); code != http.StatusBadRequest {
		t.Errorf("status without key param = %d, want 400", code)
	}
}

func TestDeleteKeyHonoursMode(t *testing.T) {
	ts, rdb := newServer(t, redisx.ModeReadWrite)
	if _, err := rdb.Do(context.Background(), "SET", "doomed", "v"); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/key?key=doomed", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	if code := getJSON(t, ts, "/api/key?key=doomed", nil); code != http.StatusNotFound {
		t.Errorf("key still present, status = %d", code)
	}
}

func TestDeleteKeyRefusedInReadOnly(t *testing.T) {
	ts, _ := newServer(t, redisx.ModeReadOnly)
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/key?key=x", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
}

func TestStats(t *testing.T) {
	ts, rdb := newServer(t, redisx.ModeReadWrite)
	if _, err := rdb.Do(context.Background(), "SET", "k", "v"); err != nil {
		t.Fatal(err)
	}

	var stats struct {
		Version   string `json:"version"`
		TotalKeys int64  `json:"total_keys"`
	}
	if code := getJSON(t, ts, "/api/stats", &stats); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if stats.Version == "" {
		t.Error("version empty")
	}
	if stats.TotalKeys != 1 {
		t.Errorf("total_keys = %d, want 1", stats.TotalKeys)
	}
}
