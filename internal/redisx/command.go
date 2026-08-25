package redisx

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Mode controls which commands the console is allowed to send.
type Mode string

const (
	// ModeReadOnly permits only commands that cannot mutate the keyspace.
	ModeReadOnly Mode = "readonly"
	// ModeReadWrite additionally permits writes, but still refuses the
	// administrative and mass-destruction commands.
	ModeReadWrite Mode = "readwrite"
	// ModeUnrestricted permits everything except commands that would hang the
	// connection, which are never useful over a request/response API.
	ModeUnrestricted Mode = "unrestricted"
)

// ParseMode validates a mode name coming from configuration.
func ParseMode(s string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(s))) {
	case ModeReadOnly:
		return ModeReadOnly, nil
	case ModeReadWrite, "":
		return ModeReadWrite, nil
	case ModeUnrestricted:
		return ModeUnrestricted, nil
	}
	return "", fmt.Errorf("unknown mode %q (want readonly, readwrite or unrestricted)", s)
}

// blocking commands would park the pooled connection until another client
// acted, so they are refused in every mode.
var blocking = set(
	"BLPOP", "BRPOP", "BLMOVE", "BRPOPLPUSH", "BLMPOP",
	"BZPOPMIN", "BZPOPMAX", "BZMPOP",
	"MONITOR", "SUBSCRIBE", "PSUBSCRIBE", "SSUBSCRIBE", "WAIT", "WAITAOF",
)

// dangerous commands are refused outside unrestricted mode: they either drop
// data wholesale or reconfigure the server.
var dangerous = set(
	"FLUSHALL", "FLUSHDB", "SHUTDOWN", "DEBUG", "MIGRATE", "RESET",
	"REPLICAOF", "SLAVEOF", "FAILOVER", "CLUSTER", "SWAPDB", "BGREWRITEAOF",
	"SCRIPT", "FUNCTION", "MODULE", "ACL", "SAVE", "BGSAVE", "LASTSAVE",
)

// readOnly lists the commands ModeReadOnly permits. Anything absent is
// treated as a write, so the list fails closed as Redis adds commands.
var readOnly = set(
	"GET", "GETRANGE", "STRLEN", "SUBSTR", "MGET", "EXISTS", "TYPE",
	"TTL", "PTTL", "EXPIRETIME", "PEXPIRETIME", "OBJECT", "RANDOMKEY",
	"KEYS", "SCAN", "DBSIZE", "TOUCH",
	"LRANGE", "LLEN", "LINDEX", "LPOS",
	"SMEMBERS", "SCARD", "SISMEMBER", "SMISMEMBER", "SRANDMEMBER",
	"SINTER", "SUNION", "SDIFF", "SINTERCARD", "SSCAN",
	"HGET", "HMGET", "HGETALL", "HKEYS", "HVALS", "HLEN", "HEXISTS",
	"HSTRLEN", "HSCAN", "HRANDFIELD",
	"ZRANGE", "ZRANGEBYSCORE", "ZRANGEBYLEX", "ZREVRANGE", "ZREVRANGEBYSCORE",
	"ZSCORE", "ZMSCORE", "ZCARD", "ZCOUNT", "ZRANK", "ZREVRANK", "ZLEXCOUNT",
	"ZSCAN", "ZRANDMEMBER", "ZDIFF", "ZINTER", "ZUNION", "ZINTERCARD",
	"XRANGE", "XREVRANGE", "XLEN", "XINFO", "XPENDING",
	"BITCOUNT", "BITPOS", "GETBIT", "PFCOUNT",
	"GEOPOS", "GEODIST", "GEOHASH", "GEOSEARCH",
	"JSON.GET", "JSON.MGET", "JSON.TYPE", "JSON.OBJLEN", "JSON.ARRLEN",
	"INFO", "PING", "ECHO", "TIME", "COMMAND", "CLIENT", "LOLWUT",
	"MEMORY", "LATENCY", "SLOWLOG", "DBSIZE", "HELLO",
)

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// ErrRefused reports a command rejected by the active mode.
type ErrRefused struct {
	Command string
	Mode    Mode
	Reason  string
}

func (e *ErrRefused) Error() string {
	return fmt.Sprintf("%s refused in %s mode: %s", e.Command, e.Mode, e.Reason)
}

// Check reports whether args may be sent under the given mode.
func Check(mode Mode, args []string) error {
	if len(args) == 0 {
		return errors.New("empty command")
	}
	name := strings.ToUpper(args[0])

	if blocking[name] {
		return &ErrRefused{name, mode, "blocking commands would stall the connection pool"}
	}
	// CONFIG GET is a useful read; CONFIG SET/RESETSTAT are not.
	if name == "CONFIG" {
		sub := ""
		if len(args) > 1 {
			sub = strings.ToUpper(args[1])
		}
		if sub != "GET" && mode != ModeUnrestricted {
			return &ErrRefused{"CONFIG " + sub, mode, "only CONFIG GET is allowed"}
		}
		if sub == "GET" {
			return nil
		}
	}

	switch mode {
	case ModeUnrestricted:
		return nil
	case ModeReadWrite:
		if dangerous[name] {
			return &ErrRefused{name, mode, "administrative or mass-delete command"}
		}
		return nil
	case ModeReadOnly:
		if !readOnly[name] {
			return &ErrRefused{name, mode, "server is running read-only"}
		}
		return nil
	}
	return fmt.Errorf("unknown mode %q", mode)
}

// Tokenize splits a console line into command arguments using redis-cli's
// quoting rules: double quotes support \n, \r, \t, \xHH and \" escapes; single
// quotes are literal except for \'.
func Tokenize(line string) ([]string, error) {
	var (
		args []string
		cur  strings.Builder
		open bool // a token is in progress
	)
	flush := func() {
		if open {
			args = append(args, cur.String())
			cur.Reset()
			open = false
		}
	}

	for i := 0; i < len(line); i++ {
		ch := line[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			flush()

		case ch == '"':
			open = true
			i++
			for ; i < len(line) && line[i] != '"'; i++ {
				if line[i] != '\\' || i+1 >= len(line) {
					cur.WriteByte(line[i])
					continue
				}
				i++
				switch line[i] {
				case 'n':
					cur.WriteByte('\n')
				case 'r':
					cur.WriteByte('\r')
				case 't':
					cur.WriteByte('\t')
				case 'b':
					cur.WriteByte('\b')
				case 'a':
					cur.WriteByte('\a')
				case 'x':
					if i+2 < len(line) {
						if b, err := strconv.ParseUint(line[i+1:i+3], 16, 8); err == nil {
							cur.WriteByte(byte(b))
							i += 2
							continue
						}
					}
					cur.WriteByte('x')
				default:
					cur.WriteByte(line[i])
				}
			}
			if i >= len(line) {
				return nil, errors.New("unbalanced double quote")
			}

		case ch == '\'':
			open = true
			i++
			for ; i < len(line) && line[i] != '\''; i++ {
				if line[i] == '\\' && i+1 < len(line) && line[i+1] == '\'' {
					i++
				}
				cur.WriteByte(line[i])
			}
			if i >= len(line) {
				return nil, errors.New("unbalanced single quote")
			}

		default:
			open = true
			cur.WriteByte(ch)
		}
	}
	flush()

	if len(args) == 0 {
		return nil, errors.New("empty command")
	}
	return args, nil
}
