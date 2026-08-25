// Package redisx is a small connection-pooled Redis client built directly on
// the resp package. It exists so redis-lab has zero third-party dependencies.
package redisx

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/AkshayJaitly/redis-lab/internal/resp"
)

// Options configures a Client.
type Options struct {
	Addr          string
	Username      string
	Password      string
	DB            int
	UseTLS        bool
	TLSSkipVerify bool
	DialTimeout   time.Duration
	ReadTimeout   time.Duration
	WriteTimeout  time.Duration
	PoolSize      int
}

func (o *Options) applyDefaults() {
	if o.Addr == "" {
		o.Addr = "127.0.0.1:6379"
	}
	if o.DialTimeout == 0 {
		o.DialTimeout = 5 * time.Second
	}
	if o.ReadTimeout == 0 {
		o.ReadTimeout = 10 * time.Second
	}
	if o.WriteTimeout == 0 {
		o.WriteTimeout = 5 * time.Second
	}
	if o.PoolSize <= 0 {
		o.PoolSize = 8
	}
}

// Client is a goroutine-safe pooled Redis client.
type Client struct {
	opt Options

	// slots bounds the number of live connections; a token is held for the
	// whole duration of a command, so it doubles as backpressure.
	slots chan struct{}

	mu     sync.Mutex
	idle   []*conn
	closed bool
}

type conn struct {
	nc net.Conn
	rd *resp.Reader
}

func (c *conn) close() { _ = c.nc.Close() }

// New creates a client. It does not dial; connections open lazily.
func New(opt Options) *Client {
	opt.applyDefaults()
	return &Client{
		opt:   opt,
		slots: make(chan struct{}, opt.PoolSize),
	}
}

// Addr reports the server address the client is configured for.
func (c *Client) Addr() string { return c.opt.Addr }

// DB reports the database index the client selects on connect.
func (c *Client) DB() int { return c.opt.DB }

// Close tears down every pooled connection.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for _, cn := range c.idle {
		cn.close()
	}
	c.idle = nil
	return nil
}

// Do sends one command and returns its reply. A RESP error reply is returned
// as a Go error so callers do not have to check twice.
func (c *Client) Do(ctx context.Context, args ...string) (resp.Value, error) {
	if len(args) == 0 {
		return resp.Value{}, errors.New("redisx: empty command")
	}

	select {
	case c.slots <- struct{}{}:
	case <-ctx.Done():
		return resp.Value{}, ctx.Err()
	}
	defer func() { <-c.slots }()

	cn, err := c.acquire(ctx)
	if err != nil {
		return resp.Value{}, err
	}

	v, err := c.roundTrip(ctx, cn, args)
	if err != nil {
		// A failed round trip leaves the stream in an unknown state.
		cn.close()
		return resp.Value{}, err
	}
	c.release(cn)

	if err := v.Err(); err != nil {
		return v, err
	}
	return v, nil
}

func (c *Client) roundTrip(ctx context.Context, cn *conn, args []string) (resp.Value, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = cn.nc.SetDeadline(dl)
	} else {
		_ = cn.nc.SetWriteDeadline(time.Now().Add(c.opt.WriteTimeout))
	}
	if err := resp.WriteCommand(cn.nc, args...); err != nil {
		return resp.Value{}, fmt.Errorf("write %s: %w", args[0], err)
	}
	if _, ok := ctx.Deadline(); !ok {
		_ = cn.nc.SetReadDeadline(time.Now().Add(c.opt.ReadTimeout))
	}
	v, err := cn.rd.ReadValue()
	if err != nil {
		return resp.Value{}, fmt.Errorf("read %s: %w", args[0], err)
	}
	return v, nil
}

func (c *Client) acquire(ctx context.Context) (*conn, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("redisx: client closed")
	}
	if n := len(c.idle); n > 0 {
		cn := c.idle[n-1]
		c.idle = c.idle[:n-1]
		c.mu.Unlock()
		return cn, nil
	}
	c.mu.Unlock()
	return c.dial(ctx)
}

func (c *Client) release(cn *conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || len(c.idle) >= c.opt.PoolSize {
		cn.close()
		return
	}
	c.idle = append(c.idle, cn)
}

func (c *Client) dial(ctx context.Context) (*conn, error) {
	d := net.Dialer{Timeout: c.opt.DialTimeout}
	var nc net.Conn
	var err error
	if c.opt.UseTLS {
		td := &tls.Dialer{NetDialer: &d, Config: &tls.Config{InsecureSkipVerify: c.opt.TLSSkipVerify}}
		nc, err = td.DialContext(ctx, "tcp", c.opt.Addr)
	} else {
		nc, err = d.DialContext(ctx, "tcp", c.opt.Addr)
	}
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", c.opt.Addr, err)
	}

	cn := &conn{nc: nc, rd: resp.NewReader(nc)}
	if err := c.handshake(ctx, cn); err != nil {
		cn.close()
		return nil, err
	}
	return cn, nil
}

// handshake negotiates RESP3 and authenticates. Servers older than 6.0 reject
// HELLO, so we fall back to the classic AUTH command.
func (c *Client) handshake(ctx context.Context, cn *conn) error {
	hello := []string{"HELLO", "3"}
	if c.opt.Password != "" {
		user := c.opt.Username
		if user == "" {
			user = "default"
		}
		hello = append(hello, "AUTH", user, c.opt.Password)
	}

	v, err := c.roundTrip(ctx, cn, hello)
	if err != nil {
		return err
	}
	if v.IsError() {
		// Pre-6.0 server, or HELLO disabled. Authenticate the old way.
		if c.opt.Password != "" {
			auth := []string{"AUTH", c.opt.Password}
			if c.opt.Username != "" {
				auth = []string{"AUTH", c.opt.Username, c.opt.Password}
			}
			av, err := c.roundTrip(ctx, cn, auth)
			if err != nil {
				return err
			}
			if err := av.Err(); err != nil {
				return fmt.Errorf("auth: %w", err)
			}
		}
	}

	if c.opt.DB != 0 {
		sv, err := c.roundTrip(ctx, cn, []string{"SELECT", itoa(c.opt.DB)})
		if err != nil {
			return err
		}
		if err := sv.Err(); err != nil {
			return fmt.Errorf("select %d: %w", c.opt.DB, err)
		}
	}
	return nil
}

// Ping round-trips a PING, reporting the latency.
func (c *Client) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	if _, err := c.Do(ctx, "PING"); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}
