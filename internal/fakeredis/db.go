package fakeredis

import (
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// entry is one keyspace value. Exactly one of the typed fields is used.
type entry struct {
	typ    string
	str    string
	list   []string
	hash   map[string]string
	set    map[string]struct{}
	zset   map[string]float64
	stream []streamEntry
	// hll backs PFADD/PFCOUNT. Real Redis stores a HyperLogLog inside a
	// string, so the entry's declared type stays "string" and only this
	// hidden register set knows about the cardinality.
	hll    map[string]struct{}
	expiry time.Time // zero means no expiry
}

type streamEntry struct {
	id     string
	fields []string // flattened field, value pairs, preserving insertion order
}

type db struct {
	mu   sync.Mutex
	keys map[string]*entry

	hits, misses, expired int64

	lastSample time.Time
	lastCmds   int64
	cmds       int64
	streamSeq  int64
}

func newDB() *db {
	return &db{keys: map[string]*entry{}, lastSample: time.Now()}
}

func (d *db) size() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.keys)
}

func (d *db) counts() (keys, expires int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, e := range d.keys {
		keys++
		if !e.expiry.IsZero() {
			expires++
		}
	}
	return
}

// bytes is a rough size estimate; enough to make the memory panel move.
func (d *db) bytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	var n int64 = 1 << 19 // baseline overhead
	for k, e := range d.keys {
		n += int64(len(k)) + 64
		n += int64(len(e.str))
		for _, v := range e.list {
			n += int64(len(v)) + 16
		}
		for f, v := range e.hash {
			n += int64(len(f)+len(v)) + 32
		}
		for m := range e.set {
			n += int64(len(m)) + 16
		}
		for m := range e.zset {
			n += int64(len(m)) + 24
		}
		for _, s := range e.stream {
			n += int64(len(s.id)) + 32
			for _, f := range s.fields {
				n += int64(len(f))
			}
		}
	}
	return n
}

func (d *db) opsPerSec() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	elapsed := time.Since(d.lastSample).Seconds()
	if elapsed < 1 {
		return 0
	}
	rate := int64(float64(d.cmds-d.lastCmds) / elapsed)
	d.lastSample = time.Now()
	d.lastCmds = d.cmds
	return rate
}

// expireSweep drops keys whose TTL has passed, mimicking active expiry.
func (d *db) expireSweep() {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	for k, e := range d.keys {
		if !e.expiry.IsZero() && now.After(e.expiry) {
			delete(d.keys, k)
			d.expired++
		}
	}
}

// get returns a live entry, or nil, counting the hit or miss.
func (d *db) get(key string) *entry {
	e, ok := d.keys[key]
	if !ok {
		d.misses++
		return nil
	}
	if !e.expiry.IsZero() && time.Now().After(e.expiry) {
		delete(d.keys, key)
		d.expired++
		d.misses++
		return nil
	}
	d.hits++
	return e
}

// upsert fetches an entry of the wanted type, creating it if absent. It
// returns nil when an existing key holds a different type.
func (d *db) upsert(key, typ string) *entry {
	if e, ok := d.keys[key]; ok {
		if !e.expiry.IsZero() && time.Now().After(e.expiry) {
			delete(d.keys, key)
		} else if e.typ != typ {
			return nil
		} else {
			return e
		}
	}
	e := &entry{typ: typ}
	switch typ {
	case "hash":
		e.hash = map[string]string{}
	case "set":
		e.set = map[string]struct{}{}
	case "zset":
		e.zset = map[string]float64{}
	}
	d.keys[key] = e
	return e
}

const wrongType = "WRONGTYPE Operation against a key holding the wrong kind of value"

//nolint:gocyclo // a command dispatch table is inherently a long switch
func (d *db) exec(name string, args []string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cmds++

	switch name {

	// --- generic ---
	case "SET":
		if len(args) < 2 {
			return errorf("ERR wrong number of arguments for 'set'")
		}
		e := &entry{typ: "string", str: args[1]}
		for i := 2; i < len(args); i++ {
			switch strings.ToUpper(args[i]) {
			case "EX":
				if i+1 < len(args) {
					n, _ := strconv.Atoi(args[i+1])
					e.expiry = time.Now().Add(time.Duration(n) * time.Second)
					i++
				}
			case "PX":
				if i+1 < len(args) {
					n, _ := strconv.Atoi(args[i+1])
					e.expiry = time.Now().Add(time.Duration(n) * time.Millisecond)
					i++
				}
			}
		}
		d.keys[args[0]] = e
		return simple("OK")

	case "GET":
		e := d.get(args[0])
		if e == nil {
			return nullBulk()
		}
		if e.typ != "string" {
			return errorf(wrongType)
		}
		return bulk(e.str)

	case "APPEND":
		e := d.upsert(args[0], "string")
		if e == nil {
			return errorf(wrongType)
		}
		e.str += args[1]
		return integer(int64(len(e.str)))

	case "STRLEN":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		return integer(int64(len(e.str)))

	case "INCR", "DECR", "INCRBY", "DECRBY":
		delta := int64(1)
		if strings.HasSuffix(name, "BY") {
			n, err := strconv.ParseInt(args[1], 10, 64)
			if err != nil {
				return errorf("ERR value is not an integer or out of range")
			}
			delta = n
		}
		if strings.HasPrefix(name, "DECR") {
			delta = -delta
		}
		e := d.upsert(args[0], "string")
		if e == nil {
			return errorf(wrongType)
		}
		cur := int64(0)
		if e.str != "" {
			n, err := strconv.ParseInt(e.str, 10, 64)
			if err != nil {
				return errorf("ERR value is not an integer or out of range")
			}
			cur = n
		}
		cur += delta
		e.str = strconv.FormatInt(cur, 10)
		return integer(cur)

	case "DEL", "UNLINK":
		var n int64
		for _, k := range args {
			if _, ok := d.keys[k]; ok {
				delete(d.keys, k)
				n++
			}
		}
		return integer(n)

	case "EXISTS":
		var n int64
		for _, k := range args {
			if d.get(k) != nil {
				n++
			}
		}
		return integer(n)

	case "TYPE":
		e := d.get(args[0])
		if e == nil {
			return simple("none")
		}
		return simple(e.typ)

	case "TTL", "PTTL":
		e := d.get(args[0])
		if e == nil {
			return integer(-2)
		}
		if e.expiry.IsZero() {
			return integer(-1)
		}
		left := time.Until(e.expiry)
		if name == "PTTL" {
			return integer(left.Milliseconds())
		}
		return integer(int64(left.Seconds()))

	case "EXPIRE", "PEXPIRE":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		n, _ := strconv.Atoi(args[1])
		unit := time.Second
		if name == "PEXPIRE" {
			unit = time.Millisecond
		}
		e.expiry = time.Now().Add(time.Duration(n) * unit)
		return integer(1)

	case "PERSIST":
		e := d.get(args[0])
		if e == nil || e.expiry.IsZero() {
			return integer(0)
		}
		e.expiry = time.Time{}
		return integer(1)

	case "RENAME":
		e := d.get(args[0])
		if e == nil {
			return errorf("ERR no such key")
		}
		delete(d.keys, args[0])
		d.keys[args[1]] = e
		return simple("OK")

	case "KEYS":
		var out []string
		for _, k := range sortedKeys(d.keys) {
			if matchGlob(args[0], k) {
				out = append(out, k)
			}
		}
		return bulkArray(out)

	case "RANDOMKEY":
		ks := sortedKeys(d.keys)
		if len(ks) == 0 {
			return nullBulk()
		}
		return bulk(ks[time.Now().UnixNano()%int64(len(ks))])

	case "OBJECT":
		if len(args) >= 2 && strings.EqualFold(args[0], "ENCODING") {
			e := d.get(args[1])
			if e == nil {
				return nullBulk()
			}
			return bulk(encodingOf(e))
		}
		return errorf("ERR unsupported OBJECT subcommand")

	case "SCAN":
		return d.scan(args)

	case "FLUSHDB", "FLUSHALL":
		d.keys = map[string]*entry{}
		return simple("OK")

	// --- lists ---
	case "RPUSH", "LPUSH":
		e := d.upsert(args[0], "list")
		if e == nil {
			return errorf(wrongType)
		}
		for _, v := range args[1:] {
			if name == "RPUSH" {
				e.list = append(e.list, v)
			} else {
				e.list = append([]string{v}, e.list...)
			}
		}
		return integer(int64(len(e.list)))

	case "LPOP", "RPOP":
		e := d.get(args[0])
		if e == nil || len(e.list) == 0 {
			return nullBulk()
		}
		var v string
		if name == "LPOP" {
			v, e.list = e.list[0], e.list[1:]
		} else {
			v, e.list = e.list[len(e.list)-1], e.list[:len(e.list)-1]
		}
		if len(e.list) == 0 {
			delete(d.keys, args[0])
		}
		return bulk(v)

	case "LLEN":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		return integer(int64(len(e.list)))

	case "LINDEX":
		e := d.get(args[0])
		if e == nil {
			return nullBulk()
		}
		i, _ := strconv.Atoi(args[1])
		if i < 0 {
			i += len(e.list)
		}
		if i < 0 || i >= len(e.list) {
			return nullBulk()
		}
		return bulk(e.list[i])

	case "LRANGE":
		e := d.get(args[0])
		if e == nil {
			return array()
		}
		start, stop := rangeBounds(args[1], args[2], len(e.list))
		if start > stop {
			return array()
		}
		return bulkArray(e.list[start : stop+1])

	// --- hashes ---
	case "HSET", "HMSET":
		e := d.upsert(args[0], "hash")
		if e == nil {
			return errorf(wrongType)
		}
		var added int64
		for i := 1; i+1 < len(args); i += 2 {
			if _, ok := e.hash[args[i]]; !ok {
				added++
			}
			e.hash[args[i]] = args[i+1]
		}
		if name == "HMSET" {
			return simple("OK")
		}
		return integer(added)

	case "HGET":
		e := d.get(args[0])
		if e == nil {
			return nullBulk()
		}
		v, ok := e.hash[args[1]]
		if !ok {
			return nullBulk()
		}
		return bulk(v)

	case "HGETALL":
		e := d.get(args[0])
		if e == nil {
			return array()
		}
		var out []string
		for _, f := range sortedKeys(e.hash) {
			out = append(out, f, e.hash[f])
		}
		return bulkArray(out)

	case "HKEYS":
		e := d.get(args[0])
		if e == nil {
			return array()
		}
		return bulkArray(sortedKeys(e.hash))

	case "HVALS":
		e := d.get(args[0])
		if e == nil {
			return array()
		}
		var out []string
		for _, f := range sortedKeys(e.hash) {
			out = append(out, e.hash[f])
		}
		return bulkArray(out)

	case "HLEN":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		return integer(int64(len(e.hash)))

	case "HDEL":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		var n int64
		for _, f := range args[1:] {
			if _, ok := e.hash[f]; ok {
				delete(e.hash, f)
				n++
			}
		}
		return integer(n)

	case "HEXISTS":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		if _, ok := e.hash[args[1]]; ok {
			return integer(1)
		}
		return integer(0)

	// --- sets ---
	case "SADD":
		e := d.upsert(args[0], "set")
		if e == nil {
			return errorf(wrongType)
		}
		var n int64
		for _, m := range args[1:] {
			if _, ok := e.set[m]; !ok {
				e.set[m] = struct{}{}
				n++
			}
		}
		return integer(n)

	case "SREM":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		var n int64
		for _, m := range args[1:] {
			if _, ok := e.set[m]; ok {
				delete(e.set, m)
				n++
			}
		}
		return integer(n)

	case "SMEMBERS", "SRANDMEMBER":
		e := d.get(args[0])
		if e == nil {
			return array()
		}
		members := sortedKeys(e.set)
		if name == "SRANDMEMBER" && len(args) > 1 {
			if n, err := strconv.Atoi(args[1]); err == nil && n >= 0 && n < len(members) {
				members = members[:n]
			}
		}
		return bulkArray(members)

	case "SCARD":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		return integer(int64(len(e.set)))

	case "SISMEMBER":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		if _, ok := e.set[args[1]]; ok {
			return integer(1)
		}
		return integer(0)

	// --- sorted sets ---
	case "ZADD":
		e := d.upsert(args[0], "zset")
		if e == nil {
			return errorf(wrongType)
		}
		var n int64
		for i := 1; i+1 < len(args); i += 2 {
			score, err := strconv.ParseFloat(args[i], 64)
			if err != nil {
				return errorf("ERR value is not a valid float")
			}
			if _, ok := e.zset[args[i+1]]; !ok {
				n++
			}
			e.zset[args[i+1]] = score
		}
		return integer(n)

	case "ZSCORE":
		e := d.get(args[0])
		if e == nil {
			return nullBulk()
		}
		s, ok := e.zset[args[1]]
		if !ok {
			return nullBulk()
		}
		return bulk(strconv.FormatFloat(s, 'g', -1, 64))

	case "ZCARD":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		return integer(int64(len(e.zset)))

	case "ZREM":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		var n int64
		for _, m := range args[1:] {
			if _, ok := e.zset[m]; ok {
				delete(e.zset, m)
				n++
			}
		}
		return integer(n)

	case "ZRANGE", "ZREVRANGE":
		e := d.get(args[0])
		if e == nil {
			return array()
		}
		ordered := sortByScore(e.zset)
		if name == "ZREVRANGE" {
			reverse(ordered)
		}
		start, stop := rangeBounds(args[1], args[2], len(ordered))
		if start > stop {
			return array()
		}
		withScores := len(args) > 3 && strings.EqualFold(args[len(args)-1], "WITHSCORES")
		var out []string
		for _, m := range ordered[start : stop+1] {
			out = append(out, m)
			if withScores {
				out = append(out, strconv.FormatFloat(e.zset[m], 'g', -1, 64))
			}
		}
		return bulkArray(out)

	// --- streams ---
	case "XADD":
		e := d.upsert(args[0], "stream")
		if e == nil {
			return errorf(wrongType)
		}
		d.streamSeq++
		id := args[1]
		if id == "*" {
			id = strconv.FormatInt(time.Now().UnixMilli(), 10) + "-" + strconv.FormatInt(d.streamSeq, 10)
		}
		e.stream = append(e.stream, streamEntry{id: id, fields: append([]string(nil), args[2:]...)})
		return bulk(id)

	case "XLEN":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		return integer(int64(len(e.stream)))

	case "XRANGE":
		e := d.get(args[0])
		if e == nil {
			return array()
		}
		items := make([]string, 0, len(e.stream))
		for _, s := range e.stream {
			items = append(items, array(bulk(s.id), bulkArray(s.fields)))
		}
		return array(items...)

	// --- probabilistic ---
	case "PFADD":
		e := d.upsert(args[0], "string")
		if e == nil {
			return errorf(wrongType)
		}
		if e.hll == nil {
			e.hll = map[string]struct{}{}
		}
		var added int64
		for _, m := range args[1:] {
			if _, ok := e.hll[m]; !ok {
				e.hll[m] = struct{}{}
				added = 1
			}
		}
		// The string body is opaque to clients but must not be empty, so
		// STRLEN and OBJECT ENCODING report something plausible.
		e.str = "HYLL" + strconv.Itoa(len(e.hll))
		return integer(added)

	case "PFCOUNT":
		e := d.get(args[0])
		if e == nil {
			return integer(0)
		}
		return integer(int64(len(e.hll)))
	}

	return errorf("ERR unknown command '%s'", name)
}

// scan walks keys in sorted order, using the cursor as an index into that
// order. Stable enough for a browser, and it always terminates.
func (d *db) scan(args []string) string {
	cursor, err := strconv.Atoi(args[0])
	if err != nil || cursor < 0 {
		return errorf("ERR invalid cursor")
	}

	count, match, typ := 10, "*", ""
	for i := 1; i+1 < len(args); i += 2 {
		switch strings.ToUpper(args[i]) {
		case "COUNT":
			if n, err := strconv.Atoi(args[i+1]); err == nil {
				count = n
			}
		case "MATCH":
			match = args[i+1]
		case "TYPE":
			typ = args[i+1]
		}
	}

	all := sortedKeys(d.keys)
	if cursor > len(all) {
		cursor = len(all)
	}
	end := cursor + count
	if end > len(all) {
		end = len(all)
	}

	var out []string
	for _, k := range all[cursor:end] {
		if !matchGlob(match, k) {
			continue
		}
		if typ != "" && d.keys[k].typ != typ {
			continue
		}
		out = append(out, k)
	}

	next := "0"
	if end < len(all) {
		next = strconv.Itoa(end)
	}
	return array(bulk(next), bulkArray(out))
}

func encodingOf(e *entry) string {
	switch e.typ {
	case "string":
		if _, err := strconv.Atoi(e.str); err == nil {
			return "int"
		}
		if len(e.str) <= 44 {
			return "embstr"
		}
		return "raw"
	case "list":
		return "listpack"
	case "hash":
		if len(e.hash) <= 128 {
			return "listpack"
		}
		return "hashtable"
	case "set":
		return "listpack"
	case "zset":
		return "listpack"
	case "stream":
		return "stream"
	}
	return "unknown"
}

// rangeBounds resolves Redis's inclusive, negative-capable index pair.
func rangeBounds(startArg, stopArg string, n int) (int, int) {
	start, _ := strconv.Atoi(startArg)
	stop, _ := strconv.Atoi(stopArg)
	if start < 0 {
		start += n
	}
	if stop < 0 {
		stop += n
	}
	if start < 0 {
		start = 0
	}
	if stop >= n {
		stop = n - 1
	}
	if n == 0 || start >= n {
		return 1, 0 // empty range
	}
	return start, stop
}

func sortByScore(z map[string]float64) []string {
	out := sortedKeys(z)
	sort.SliceStable(out, func(i, j int) bool { return z[out[i]] < z[out[j]] })
	return out
}

func reverse(s []string) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}

// matchGlob implements Redis's glob-style pattern matching: * ? [chars] and \.
func matchGlob(pattern, s string) bool {
	if pattern == "*" || pattern == "" {
		return true
	}
	return globMatch(pattern, s)
}

func globMatch(p, s string) bool {
	pi, si := 0, 0
	star, mark := -1, 0

	for si < len(s) {
		switch {
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, si
			pi++
		case pi < len(p) && p[pi] == '?':
			pi++
			si++
		case pi < len(p) && p[pi] == '[':
			end := strings.IndexByte(p[pi:], ']')
			if end < 0 {
				return false
			}
			class := p[pi+1 : pi+end]
			negate := strings.HasPrefix(class, "^")
			if negate {
				class = class[1:]
			}
			if strings.ContainsRune(class, rune(s[si])) == negate {
				if star < 0 {
					return false
				}
				mark++
				pi, si = star+1, mark
				continue
			}
			pi += end + 1
			si++
		case pi < len(p) && (p[pi] == s[si] || (p[pi] == '\\' && pi+1 < len(p) && p[pi+1] == s[si])):
			if p[pi] == '\\' {
				pi++
			}
			pi++
			si++
		case star >= 0:
			mark++
			pi, si = star+1, mark
		default:
			return false
		}
	}

	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}
