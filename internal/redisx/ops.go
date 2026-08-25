package redisx

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/AkshayJaitly/redis-lab/internal/resp"
)

func itoa(i int) string { return strconv.Itoa(i) }

// KeyInfo is the summary shown for one row of the key browser.
type KeyInfo struct {
	Key      string `json:"key"`
	Type     string `json:"type"`
	TTL      int64  `json:"ttl"`      // seconds; -1 no expiry, -2 missing
	Encoding string `json:"encoding"` // OBJECT ENCODING, best effort
	Size     int64  `json:"size"`     // element count, or byte length for strings
}

// ScanPage is one cursor step of the key browser.
type ScanPage struct {
	Cursor string    `json:"cursor"`
	Keys   []KeyInfo `json:"keys"`
	Done   bool      `json:"done"`
}

// Scan walks the keyspace one SCAN step at a time and decorates each key with
// its type, TTL and size. Cursor "0" starts a fresh walk.
func (c *Client) Scan(ctx context.Context, cursor, match, typ string, count int) (ScanPage, error) {
	if cursor == "" {
		cursor = "0"
	}
	if count <= 0 {
		count = 100
	}
	args := []string{"SCAN", cursor, "COUNT", itoa(count)}
	if match != "" {
		args = append(args, "MATCH", match)
	}
	if typ != "" {
		args = append(args, "TYPE", typ)
	}

	v, err := c.Do(ctx, args...)
	if err != nil {
		return ScanPage{}, err
	}
	if len(v.Elems) != 2 {
		return ScanPage{}, fmt.Errorf("scan: unexpected reply shape")
	}

	next := v.Elems[0].Text()
	names := v.Elems[1].Strings()

	page := ScanPage{Cursor: next, Done: next == "0", Keys: make([]KeyInfo, 0, len(names))}
	for _, k := range names {
		page.Keys = append(page.Keys, c.describe(ctx, k))
	}
	return page, nil
}

// describe collects the per-key metadata the browser shows. Individual probe
// failures degrade to zero values rather than failing the whole page.
func (c *Client) describe(ctx context.Context, key string) KeyInfo {
	info := KeyInfo{Key: key, Type: "none", TTL: -2}

	if v, err := c.Do(ctx, "TYPE", key); err == nil {
		info.Type = v.Text()
	}
	if v, err := c.Do(ctx, "TTL", key); err == nil {
		info.TTL = v.Int
	}
	if v, err := c.Do(ctx, "OBJECT", "ENCODING", key); err == nil {
		info.Encoding = v.Text()
	}

	sizeCmd := map[string]string{
		"string": "STRLEN",
		"list":   "LLEN",
		"set":    "SCARD",
		"zset":   "ZCARD",
		"hash":   "HLEN",
		"stream": "XLEN",
	}[info.Type]
	if sizeCmd != "" {
		if v, err := c.Do(ctx, sizeCmd, key); err == nil {
			info.Size = v.Int
		}
	}
	return info
}

// KeyValue is the full detail view of a single key.
type KeyValue struct {
	KeyInfo
	// Exactly one of these is populated, based on Type.
	String    string            `json:"string,omitempty"`
	List      []string          `json:"list,omitempty"`
	Set       []string          `json:"set,omitempty"`
	Hash      map[string]string `json:"hash,omitempty"`
	ZSet      []ZMember         `json:"zset,omitempty"`
	Stream    []StreamEntry     `json:"stream,omitempty"`
	Truncated bool              `json:"truncated"`
}

// ZMember is one sorted-set entry.
type ZMember struct {
	Member string  `json:"member"`
	Score  float64 `json:"score"`
}

// StreamEntry is one stream record.
type StreamEntry struct {
	ID     string            `json:"id"`
	Fields map[string]string `json:"fields"`
}

// Get loads a key's value, capping collections at limit elements.
func (c *Client) Get(ctx context.Context, key string, limit int) (KeyValue, error) {
	if limit <= 0 {
		limit = 500
	}
	kv := KeyValue{KeyInfo: c.describe(ctx, key)}
	if kv.Type == "none" {
		return kv, fmt.Errorf("key %q does not exist", key)
	}
	kv.Truncated = kv.Size > int64(limit)
	last := itoa(limit - 1)

	switch kv.Type {
	case "string":
		v, err := c.Do(ctx, "GET", key)
		if err != nil {
			return kv, err
		}
		kv.String = v.Text()

	case "list":
		v, err := c.Do(ctx, "LRANGE", key, "0", last)
		if err != nil {
			return kv, err
		}
		kv.List = v.Strings()

	case "set":
		v, err := c.Do(ctx, "SRANDMEMBER", key, itoa(limit))
		if err != nil {
			return kv, err
		}
		kv.Set = v.Strings()
		sort.Strings(kv.Set)

	case "hash":
		v, err := c.Do(ctx, "HGETALL", key)
		if err != nil {
			return kv, err
		}
		kv.Hash = pairsToMap(v)

	case "zset":
		v, err := c.Do(ctx, "ZRANGE", key, "0", last, "WITHSCORES")
		if err != nil {
			return kv, err
		}
		flat := v.Strings()
		for i := 0; i+1 < len(flat); i += 2 {
			score, _ := strconv.ParseFloat(flat[i+1], 64)
			kv.ZSet = append(kv.ZSet, ZMember{Member: flat[i], Score: score})
		}

	case "stream":
		v, err := c.Do(ctx, "XRANGE", key, "-", "+", "COUNT", itoa(limit))
		if err != nil {
			return kv, err
		}
		for _, e := range v.Elems {
			if len(e.Elems) != 2 {
				continue
			}
			kv.Stream = append(kv.Stream, StreamEntry{
				ID:     e.Elems[0].Text(),
				Fields: pairsToMap(e.Elems[1]),
			})
		}
	}
	return kv, nil
}

// pairsToMap folds a flat or RESP3-map reply into a Go map.
func pairsToMap(v resp.Value) map[string]string {
	flat := v.Strings()
	m := make(map[string]string, len(flat)/2)
	for i := 0; i+1 < len(flat); i += 2 {
		m[flat[i]] = flat[i+1]
	}
	return m
}

// ServerInfo is the dashboard summary parsed out of INFO.
type ServerInfo struct {
	Raw      map[string]string            `json:"raw"`
	Sections map[string]map[string]string `json:"sections"`
	Keyspace map[string]int64             `json:"keyspace"`
}

// Info runs INFO and parses the "field:value" body into sections.
func (c *Client) Info(ctx context.Context, section string) (ServerInfo, error) {
	args := []string{"INFO"}
	if section != "" {
		args = append(args, section)
	}
	v, err := c.Do(ctx, args...)
	if err != nil {
		return ServerInfo{}, err
	}

	out := ServerInfo{
		Raw:      map[string]string{},
		Sections: map[string]map[string]string{},
		Keyspace: map[string]int64{},
	}
	current := "default"
	for _, line := range strings.Split(v.Text(), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			current = strings.ToLower(strings.TrimSpace(line[1:]))
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		out.Raw[field] = value
		if out.Sections[current] == nil {
			out.Sections[current] = map[string]string{}
		}
		out.Sections[current][field] = value

		// db0:keys=12,expires=3,avg_ttl=0
		if strings.HasPrefix(field, "db") {
			for _, part := range strings.Split(value, ",") {
				k, val, ok := strings.Cut(part, "=")
				if ok && k == "keys" {
					n, _ := strconv.ParseInt(val, 10, 64)
					out.Keyspace[field] = n
				}
			}
		}
	}
	return out, nil
}
