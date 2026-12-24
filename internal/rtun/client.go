package rtun

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"time"
)

// Client keeps an authenticated tunnel connection to a Server and forwards
// every stream opened by the server to TargetAddr on the local network.
type Client struct {
	ServerAddr  string
	TargetAddr  string
	Token       []byte
	MaxStreams  int
	DialTimeout time.Duration // local target dial timeout (default 10s)
	MinBackoff  time.Duration // reconnect backoff floor (default 1s)
	MaxBackoff  time.Duration // reconnect backoff ceiling (default 30s)
	Logf        func(string, ...any)
}

func (c *Client) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

// Run connects and reconnects forever with exponential backoff and jitter
// until ctx is cancelled. It returns nil on graceful cancellation.
func (c *Client) Run(ctx context.Context) error {
	if len(c.Token) == 0 {
		return errors.New("rtun: client token is required")
	}
	if c.ServerAddr == "" || c.TargetAddr == "" {
		return errors.New("rtun: server and target addresses are required")
	}
	minB := c.MinBackoff
	if minB <= 0 {
		minB = time.Second
	}
	maxB := c.MaxBackoff
	if maxB <= 0 {
		maxB = 30 * time.Second
	}
	if maxB < minB {
		maxB = minB
	}
	backoff := minB
	for {
		if ctx.Err() != nil {
			return nil
		}
		started := time.Now()
		sess, err := c.connect(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			c.logf("rtun: connect to %s failed: %v", c.ServerAddr, err)
		} else {
			c.logf("rtun: connected to %s, forwarding to %s", c.ServerAddr, c.TargetAddr)
			select {
			case <-ctx.Done():
				sess.close(ctx.Err())
				return nil
			case <-sess.done:
			}
			if ctx.Err() != nil {
				return nil
			}
			c.logf("rtun: disconnected from %s: %v", c.ServerAddr, sess.errString())
			if time.Since(started) > 30*time.Second {
				backoff = minB
			}
		}
		d := backoff*3/4 + time.Duration(rand.Int64N(int64(backoff/2)+1))
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxB {
			backoff = maxB
		}
	}
}

// handshakeDeadline bounds the tunnel handshake by both the fixed handshake
// timeout and any earlier caller context deadline.
func handshakeDeadline(ctx context.Context) time.Time {
	d := time.Now().Add(handshakeTimeout)
	if cd, ok := ctx.Deadline(); ok && cd.Before(d) {
		d = cd
	}
	return d
}

func (c *Client) connect(ctx context.Context) (*session, error) {
	d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", c.ServerAddr)
	if err != nil {
		return nil, err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	sendKey, recvKey, err := clientHandshakeUntil(conn, c.Token, handshakeDeadline(ctx))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	sess, err := newSession(conn, true, sendKey, recvKey, c.MaxStreams, c.onOpen, c.logf)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	sess.start()
	return sess, nil
}

func (c *Client) onOpen(st *stream) {
	go func() {
		timeout := c.DialTimeout
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		d := net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second}
		conn, err := d.Dial("tcp", c.TargetAddr)
		if err != nil {
			c.logf("rtun: dial target %s for stream %d failed: %v", c.TargetAddr, st.id, err)
			_ = st.sess.sendFrame(frameRst, 0, st.id, nil)
			st.abort()
			return
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(15 * time.Second)
		}
		st.attach(conn)
	}()
}
