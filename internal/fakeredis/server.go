// Package fakeredis is an in-process Redis stand-in that speaks RESP over TCP.
//
// It implements the subset of commands the explorer uses. Two jobs: it backs
// the client and API tests without a real server, and it powers the -demo flag
// so redis-lab can be run with nothing else installed.
package fakeredis

import (
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AkshayJaitly/redis-lab/internal/resp"
)

// Server is a listening fake Redis.
type Server struct {
	ln    net.Listener
	db    *db
	wg    sync.WaitGroup
	start time.Time

	mu     sync.Mutex
	closed bool
	cmds   int64
	conns  int64
}

// Start listens on addr ("127.0.0.1:0" picks a free port) and serves until Close.
func Start(addr string) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln, db: newDB(), start: time.Now()}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// Addr reports the bound address, useful when the port was chosen for us.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Close stops the listener and waits for in-flight connections.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	err := s.ln.Close()
	s.wg.Wait()
	return err
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if s.isClosed() {
				return
			}
			continue
		}
		s.mu.Lock()
		s.conns++
		s.mu.Unlock()

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer conn.Close()
			s.serveConn(conn)
		}()
	}
}

func (s *Server) serveConn(conn net.Conn) {
	rd := resp.NewReader(conn)
	for {
		v, err := rd.ReadValue()
		if err != nil {
			return // client hung up, or sent garbage
		}
		args := v.Strings()
		if len(args) == 0 {
			continue
		}

		s.mu.Lock()
		s.cmds++
		s.mu.Unlock()

		reply := s.dispatch(args)
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

func (s *Server) dispatch(args []string) string {
	name := strings.ToUpper(args[0])
	rest := args[1:]

	s.db.expireSweep()

	switch name {
	case "PING":
		if len(rest) == 1 {
			return bulk(rest[0])
		}
		return simple("PONG")
	case "ECHO":
		return needArgs(rest, 1, func() string { return bulk(rest[0]) })
	case "HELLO":
		return s.hello()
	case "SELECT", "CLIENT", "COMMAND":
		return simple("OK")
	case "INFO":
		return bulk(s.info())
	case "DBSIZE":
		return integer(int64(s.db.size()))
	case "TIME":
		now := time.Now()
		return array(bulk(strconv.FormatInt(now.Unix(), 10)), bulk(strconv.Itoa(now.Nanosecond()/1000)))
	case "CONFIG":
		return array() // CONFIG GET of anything: empty map is a valid answer
	}

	return s.db.exec(name, rest)
}

func (s *Server) hello() string {
	return respMap(
		bulk("server"), bulk("fakeredis"),
		bulk("version"), bulk("7.2.0"),
		bulk("proto"), integer(3),
		bulk("id"), integer(1),
		bulk("mode"), bulk("standalone"),
		bulk("role"), bulk("master"),
	)
}

func (s *Server) info() string {
	s.mu.Lock()
	cmds, conns := s.cmds, s.conns
	s.mu.Unlock()

	keys, expires := s.db.counts()
	var b strings.Builder
	fmt.Fprintf(&b, "# Server\r\nredis_version:7.2.0-fake\r\nredis_mode:standalone\r\nos:redis-lab\r\nuptime_in_seconds:%d\r\n", int(time.Since(s.start).Seconds()))
	fmt.Fprintf(&b, "\r\n# Clients\r\nconnected_clients:%d\r\nblocked_clients:0\r\n", conns)
	fmt.Fprintf(&b, "\r\n# Memory\r\nused_memory:%d\r\nused_memory_human:%.2fK\r\nused_memory_peak:%d\r\nmaxmemory:0\r\nmaxmemory_policy:noeviction\r\n",
		s.db.bytes(), float64(s.db.bytes())/1024, s.db.bytes())
	fmt.Fprintf(&b, "\r\n# Stats\r\ntotal_commands_processed:%d\r\ninstantaneous_ops_per_sec:%d\r\nkeyspace_hits:%d\r\nkeyspace_misses:%d\r\nexpired_keys:%d\r\nevicted_keys:0\r\nrejected_connections:0\r\n",
		cmds, s.db.opsPerSec(), s.db.hits, s.db.misses, s.db.expired)
	fmt.Fprintf(&b, "\r\n# Replication\r\nrole:master\r\nconnected_slaves:0\r\n")
	if keys > 0 {
		fmt.Fprintf(&b, "\r\n# Keyspace\r\ndb0:keys=%d,expires=%d,avg_ttl=0\r\n", keys, expires)
	}
	return b.String()
}

// --- reply encoders ---------------------------------------------------------

func simple(s string) string           { return "+" + s + "\r\n" }
func errorf(f string, a ...any) string { return "-" + fmt.Sprintf(f, a...) + "\r\n" }
func integer(n int64) string           { return ":" + strconv.FormatInt(n, 10) + "\r\n" }
func nullBulk() string                 { return "$-1\r\n" }

func bulk(s string) string {
	return "$" + strconv.Itoa(len(s)) + "\r\n" + s + "\r\n"
}

func array(items ...string) string {
	return "*" + strconv.Itoa(len(items)) + "\r\n" + strings.Join(items, "")
}

func respMap(kv ...string) string {
	return "%" + strconv.Itoa(len(kv)/2) + "\r\n" + strings.Join(kv, "")
}

func bulkArray(items []string) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = bulk(it)
	}
	return array(parts...)
}

func needArgs(args []string, n int, fn func() string) string {
	if len(args) < n {
		return errorf("ERR wrong number of arguments")
	}
	return fn()
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
