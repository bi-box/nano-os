package rtun

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func testToken(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return b
}

type testEnv struct {
	srv      *Server
	ctrlAddr string
	pubAddr  string
}

func startServer(t *testing.T, token []byte, maxStreams int) *testEnv {
	t.Helper()
	srv := &Server{
		Token:       token,
		ControlAddr: "127.0.0.1:0",
		PublicAddr:  "127.0.0.1:0",
		MaxStreams:  maxStreams,
	}
	if err := srv.Listen(); err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
		<-done
	})
	return &testEnv{srv: srv, ctrlAddr: srv.ControlListenAddr(), pubAddr: srv.PublicListenAddr()}
}

func runClient(t *testing.T, token []byte, serverAddr, targetAddr string) *Client {
	t.Helper()
	cl := &Client{
		ServerAddr: serverAddr,
		TargetAddr: targetAddr,
		Token:      token,
		MinBackoff: 30 * time.Millisecond,
		MaxBackoff: 150 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cl.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Errorf("client Run did not stop after cancel")
		}
	})
	return cl
}

func waitCond(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitClient(t *testing.T, env *testEnv) {
	t.Helper()
	waitCond(t, 3*time.Second, "client connected", env.srv.HasClient)
}

func dialPublic(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial public %s: %v", addr, err)
	}
	tc := c.(*net.TCPConn)
	t.Cleanup(func() { _ = tc.Close() })
	return tc
}

// echoTarget echoes everything back and closes after the peer half-closes.
func echoTarget(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen target: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	return ln.Addr().String()
}

// livePrefixTarget answers each newline-terminated line with prefix+line and
// keeps the connection open until the peer closes it.
func livePrefixTarget(t *testing.T, prefix string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen target: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if line != "" {
						if _, werr := c.Write([]byte(prefix + line)); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

// requestResponseTarget reads until EOF, then replies with "pong:"+data.
func requestResponseTarget(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen target: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				data, err := io.ReadAll(c)
				if err != nil {
					return
				}
				_, _ = c.Write(append([]byte("pong:"), data...))
			}(c)
		}
	}()
	return ln.Addr().String()
}

// uploadTarget reads until EOF and returns the sha256 hex digest.
func uploadTarget(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen target: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				h := sha256.New()
				if _, err := io.Copy(h, c); err != nil {
					return
				}
				_, _ = fmt.Fprintf(c, "%x", h.Sum(nil))
			}(c)
		}
	}()
	return ln.Addr().String()
}

// downloadTarget writes the given payload and closes.
func downloadTarget(t *testing.T, payload []byte) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen target: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write(payload)
			}(c)
		}
	}()
	return ln.Addr().String()
}

func currentSession(srv *Server) *session {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.cur
}

func TestHandshakeRejectsWrongTokenAndBadMagic(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 0)

	// Wrong token: server must reject and close.
	c1, err := net.DialTimeout("tcp", env.ctrlAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial control: %v", err)
	}
	_ = c1.SetDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := clientHandshake(c1, testToken(t)); err == nil {
		t.Fatal("expected handshake failure with wrong token")
	}
	_ = c1.Close()
	if env.srv.HasClient() {
		t.Fatal("server must not register a client with a bad token")
	}

	// Bad magic.
	c2, err := net.DialTimeout("tcp", env.ctrlAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial control: %v", err)
	}
	_ = c2.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c2.Write([]byte("BAD\n")); err != nil {
		t.Fatalf("write magic: %v", err)
	}
	buf := make([]byte, 1)
	if _, err := c2.Read(buf); err == nil {
		t.Fatal("expected connection close after bad magic")
	}
	_ = c2.Close()

	// A valid client must still be accepted afterwards.
	echo := echoTarget(t)
	runClient(t, tok, env.ctrlAddr, echo)
	waitClient(t, env)
}

func TestSingleStreamEcho(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 0)
	echo := echoTarget(t)
	runClient(t, tok, env.ctrlAddr, echo)
	waitClient(t, env)

	c := dialPublic(t, env.pubAddr)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	msg := []byte("hello nano reverse tunnel")
	if _, err := c.Write(msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("echo mismatch: %q", got)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatalf("close write: %v", err)
	}
	if n, err := c.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("expected EOF after half-close, got n=%d err=%v", n, err)
	}
}

func TestLargeTransferBothDirections(t *testing.T) {
	payload := make([]byte, 2<<20)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand: %v", err)
	}
	want := sha256.Sum256(payload)

	t.Run("download target->public", func(t *testing.T) {
		tok := testToken(t)
		env := startServer(t, tok, 0)
		target := downloadTarget(t, payload)
		runClient(t, tok, env.ctrlAddr, target)
		waitClient(t, env)

		c := dialPublic(t, env.pubAddr)
		_ = c.SetDeadline(time.Now().Add(30 * time.Second))
		got, err := io.ReadAll(c)
		if err != nil {
			t.Fatalf("read all: %v", err)
		}
		if len(got) != len(payload) {
			t.Fatalf("length = %d, want %d", len(got), len(payload))
		}
		if sha256.Sum256(got) != want {
			t.Fatal("payload sha256 mismatch")
		}
	})

	t.Run("upload public->target", func(t *testing.T) {
		tok := testToken(t)
		env := startServer(t, tok, 0)
		target := uploadTarget(t)
		runClient(t, tok, env.ctrlAddr, target)
		waitClient(t, env)

		c := dialPublic(t, env.pubAddr)
		_ = c.SetDeadline(time.Now().Add(30 * time.Second))
		go func() {
			_, _ = c.Write(payload)
			_ = c.CloseWrite()
		}()
		got, err := io.ReadAll(c)
		if err != nil {
			t.Fatalf("read digest: %v", err)
		}
		wantHex := fmt.Sprintf("%x", want)
		if strings.TrimSpace(string(got)) != wantHex {
			t.Fatalf("target digest = %q, want %s", got, wantHex)
		}
	})
}

func TestHalfCloseRequestResponse(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 0)
	target := requestResponseTarget(t)
	runClient(t, tok, env.ctrlAddr, target)
	waitClient(t, env)

	c := dialPublic(t, env.pubAddr)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatalf("close write: %v", err)
	}
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read all: %v", err)
	}
	if string(got) != "pong:ping" {
		t.Fatalf("got %q, want %q", got, "pong:ping")
	}
}

func TestConcurrentStreams16(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 0)
	echo := echoTarget(t)
	runClient(t, tok, env.ctrlAddr, echo)
	waitClient(t, env)

	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte{byte('a' + i)}, 64<<10)
			c, err := net.DialTimeout("tcp", env.pubAddr, 5*time.Second)
			if err != nil {
				errs <- fmt.Errorf("stream %d dial: %w", i, err)
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(30 * time.Second))
			werr := make(chan error, 1)
			go func() {
				_, err := c.Write(payload)
				if err == nil {
					err = c.(*net.TCPConn).CloseWrite()
				}
				werr <- err
			}()
			got, err := io.ReadAll(c)
			if err != nil {
				errs <- fmt.Errorf("stream %d read: %w", i, err)
				return
			}
			if err := <-werr; err != nil {
				errs <- fmt.Errorf("stream %d write: %w", i, err)
				return
			}
			if !bytes.Equal(got, payload) {
				errs <- fmt.Errorf("stream %d mismatch: got %d bytes want %d", i, len(got), len(payload))
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	sess := currentSession(env.srv)
	waitCond(t, 3*time.Second, "all streams cleaned up", func() bool {
		return sess != nil && sess.streamCount() == 0
	})
}

func TestMaxStreamsRejectsExtraConnections(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 2)
	echo := echoTarget(t)
	runClient(t, tok, env.ctrlAddr, echo)
	waitClient(t, env)
	sess := currentSession(env.srv)

	c1 := dialPublic(t, env.pubAddr)
	c2 := dialPublic(t, env.pubAddr)
	_ = c1.SetDeadline(time.Now().Add(5 * time.Second))
	_ = c2.SetDeadline(time.Now().Add(5 * time.Second))
	// Make sure both streams are registered and alive.
	for i, c := range []*net.TCPConn{c1, c2} {
		if _, err := c.Write([]byte{byte('0' + i)}); err != nil {
			t.Fatalf("write stream %d: %v", i, err)
		}
		b := make([]byte, 1)
		if _, err := io.ReadFull(c, b); err != nil {
			t.Fatalf("read stream %d: %v", i, err)
		}
	}
	waitCond(t, 2*time.Second, "2 active streams", func() bool { return sess.streamCount() == 2 })

	// Third connection must be closed immediately by the server.
	c3 := dialPublic(t, env.pubAddr)
	_ = c3.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c3.Read(make([]byte, 1)); err == nil {
		t.Fatal("third connection should have been closed")
	}
	if sess.streamCount() != 2 {
		t.Fatalf("stream count = %d, want 2", sess.streamCount())
	}

	// Close one stream; the next connection must succeed.
	_ = c1.Close()
	waitCond(t, 3*time.Second, "one stream released", func() bool { return sess.streamCount() <= 1 })
	c4 := dialPublic(t, env.pubAddr)
	_ = c4.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c4.Write([]byte("ok")); err != nil {
		t.Fatalf("write c4: %v", err)
	}
	got := make([]byte, 2)
	if _, err := io.ReadFull(c4, got); err != nil {
		t.Fatalf("read c4: %v", err)
	}
	if string(got) != "ok" {
		t.Fatalf("c4 echo = %q", got)
	}
}

func TestReconnectReplacesOldClient(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 0)
	targetA := livePrefixTarget(t, "A:")
	targetB := livePrefixTarget(t, "B:")

	runClient(t, tok, env.ctrlAddr, targetA)
	waitClient(t, env)
	s1 := currentSession(env.srv)

	c1 := dialPublic(t, env.pubAddr)
	_ = c1.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c1.Write([]byte("ping\n")); err != nil {
		t.Fatalf("write c1: %v", err)
	}
	buf := make([]byte, 7)
	if _, err := io.ReadFull(c1, buf); err != nil {
		t.Fatalf("read c1: %v", err)
	}
	if string(buf) != "A:ping\n" {
		t.Fatalf("c1 got %q", buf)
	}

	// Second client with the same token replaces the first.
	runClient(t, tok, env.ctrlAddr, targetB)
	waitCond(t, 5*time.Second, "session replaced", func() bool {
		s2 := currentSession(env.srv)
		return s2 != nil && s2 != s1
	})
	select {
	case <-s1.done:
	default:
		t.Fatal("old session was not closed on replacement")
	}

	// Old public connection must be torn down.
	_ = c1.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c1.Read(make([]byte, 1)); err == nil {
		t.Fatal("old public connection should have been closed")
	}

	// New public connections go to client B.
	c2 := dialPublic(t, env.pubAddr)
	_ = c2.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c2.Write([]byte("hi\n")); err != nil {
		t.Fatalf("write c2: %v", err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(c2, got); err != nil {
		t.Fatalf("read c2: %v", err)
	}
	if string(got) != "B:hi\n" {
		t.Fatalf("c2 got %q, want B:hi", got)
	}
}

func TestNoClientClosesPublicImmediately(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 0)

	start := time.Now()
	c := dialPublic(t, env.pubAddr)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected public connection to be closed without a client")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("public connection took %v to close", elapsed)
	}
}

func TestMalformedFrameClosesSession(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 0)

	rawDial := func() (net.Conn, []byte, []byte) {
		c, err := net.DialTimeout("tcp", env.ctrlAddr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial control: %v", err)
		}
		sk, rk, err := clientHandshake(c, tok)
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		return c, sk, rk
	}

	// Oversized ciphertext length.
	c1, _, _ := rawDial()
	_ = c1.SetDeadline(time.Now().Add(3 * time.Second))
	var hdr [frameHeaderSize]byte
	encodeFrameHeader(hdr[:], frameData, 0, 1, maxFrameCipher+1)
	if _, err := c1.Write(hdr[:]); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if _, err := c1.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected server to close session on oversized frame")
	}
	_ = c1.Close()

	// Valid AEAD frame with an unknown type.
	c2, sk2, rk2 := rawDial()
	_ = c2.SetDeadline(time.Now().Add(3 * time.Second))
	sess2, err := newSession(c2, true, sk2, rk2, 0, nil, nil)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	if err := sess2.sendFrame(frameType(99), 0, 0, nil); err != nil {
		t.Fatalf("send unknown frame: %v", err)
	}
	if _, err := c2.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected server to close session on unknown frame type")
	}
	_ = c2.Close()

	// Garbage ciphertext must fail AEAD authentication and close the session.
	c3, _, _ := rawDial()
	_ = c3.SetDeadline(time.Now().Add(3 * time.Second))
	encodeFrameHeader(hdr[:], frameData, 0, 1, 32)
	if _, err := c3.Write(hdr[:]); err != nil {
		t.Fatalf("write header: %v", err)
	}
	garbage := bytes.Repeat([]byte{0xAA}, 32)
	if _, err := c3.Write(garbage); err != nil {
		t.Fatalf("write garbage: %v", err)
	}
	if _, err := c3.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected server to close session on tampered ciphertext")
	}
	_ = c3.Close()

	// Server must still work with a valid client afterwards.
	echo := echoTarget(t)
	runClient(t, tok, env.ctrlAddr, echo)
	waitClient(t, env)
	c := dialPublic(t, env.pubAddr)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatalf("write: %v", err)
	}
	b := make([]byte, 1)
	if _, err := io.ReadFull(c, b); err != nil || b[0] != 'x' {
		t.Fatalf("echo after recovery: %v %q", err, b)
	}
}

func TestSmallWritesFlowControl(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 0)
	echo := echoTarget(t)
	runClient(t, tok, env.ctrlAddr, echo)
	waitClient(t, env)

	c := dialPublic(t, env.pubAddr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	const n = 5000
	payload := make([]byte, n)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	werr := make(chan error, 1)
	go func() {
		for _, b := range payload {
			if _, err := c.Write([]byte{b}); err != nil {
				werr <- err
				return
			}
		}
		werr <- c.CloseWrite()
	}()
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read all: %v", err)
	}
	if err := <-werr; err != nil {
		t.Fatalf("write: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("1-byte stream mismatch: got %d bytes want %d", len(got), len(payload))
	}
}

func TestDialTargetFailureResetsStream(t *testing.T) {
	// Reserve a port then close it so the target refuses connections.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadAddr := ln.Addr().String()
	_ = ln.Close()

	tok := testToken(t)
	env := startServer(t, tok, 0)
	runClient(t, tok, env.ctrlAddr, deadAddr)
	waitClient(t, env)

	c := dialPublic(t, env.pubAddr)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected public connection to be closed when target dial fails")
	}
	if !env.srv.HasClient() {
		t.Fatal("client session should survive a failed target dial")
	}
	sess := currentSession(env.srv)
	waitCond(t, 2*time.Second, "failed stream cleaned up", func() bool { return sess.streamCount() == 0 })
}

// startSniffProxy forwards TCP to upstream and records everything the client
// sends, so tests can assert that tunnel payloads are never visible on wire.
func startSniffProxy(t *testing.T, upstream string) (string, func() []byte) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var captured bytes.Buffer
	go func() {
		for {
			down, err := ln.Accept()
			if err != nil {
				return
			}
			go func(down net.Conn) {
				defer down.Close()
				up, err := net.DialTimeout("tcp", upstream, 2*time.Second)
				if err != nil {
					return
				}
				defer up.Close()
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = io.Copy(down, up)
					if tc, ok := down.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
				}()
				buf := make([]byte, 4096)
				for {
					n, rerr := down.Read(buf)
					if n > 0 {
						mu.Lock()
						captured.Write(buf[:n])
						mu.Unlock()
						if _, werr := up.Write(buf[:n]); werr != nil {
							break
						}
					}
					if rerr != nil {
						if tc, ok := up.(*net.TCPConn); ok {
							_ = tc.CloseWrite()
						}
						break
					}
				}
				<-done
			}(down)
		}
	}()
	snapshot := func() []byte {
		mu.Lock()
		defer mu.Unlock()
		return append([]byte(nil), captured.Bytes()...)
	}
	return ln.Addr().String(), snapshot
}

func TestTrafficIsEncryptedOnWire(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 0)
	echo := echoTarget(t)
	proxyAddr, snapshot := startSniffProxy(t, env.ctrlAddr)
	runClient(t, tok, proxyAddr, echo)
	waitClient(t, env)

	c := dialPublic(t, env.pubAddr)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	marker := []byte("TOP-SECRET-PAYLOAD-MARKER-0123456789")
	if _, err := c.Write(marker); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len(marker))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, marker) {
		t.Fatalf("echo mismatch: %q", got)
	}

	wire := snapshot()
	if bytes.Contains(wire, marker) {
		t.Fatal("plaintext payload is visible on the wire (encryption missing)")
	}
	if bytes.Contains(wire, []byte("TOP-SECRET")) {
		t.Fatal("partial plaintext visible on the wire")
	}
	if !bytes.Contains(wire, []byte(protocolMagic)) {
		t.Fatal("expected NR1 protocol magic in captured handshake")
	}
}

func TestClientCancelStopsAndDropsSession(t *testing.T) {
	tok := testToken(t)
	env := startServer(t, tok, 0)
	echo := echoTarget(t)
	cl := &Client{ServerAddr: env.ctrlAddr, TargetAddr: echo, Token: tok, MinBackoff: 30 * time.Millisecond, MaxBackoff: 100 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cl.Run(ctx) }()
	waitClient(t, env)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	waitCond(t, 3*time.Second, "server drops client", func() bool { return !env.srv.HasClient() })
}

func TestTokenFileAndParse(t *testing.T) {
	tok, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if len(tok) != 43 {
		t.Fatalf("token length = %d, want 43", len(tok))
	}
	raw, err := ParseToken(tok)
	if err != nil || len(raw) != 32 {
		t.Fatalf("ParseToken: len=%d err=%v", len(raw), err)
	}
	if _, err := ParseToken("short"); err == nil {
		t.Fatal("expected error for short token")
	}
	if _, err := ParseToken("!!!not-base64!!!"); err == nil {
		t.Fatal("expected error for invalid base64")
	}

	path := filepath.Join(t.TempDir(), "sub", "rtun.key")
	if err := WriteTokenFile(path, tok); err != nil {
		t.Fatalf("WriteTokenFile: %v", err)
	}
	got, err := LoadTokenFile(path)
	if err != nil {
		t.Fatalf("LoadTokenFile: %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatal("token roundtrip mismatch")
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Fatalf("token file mode = %o, want 600", perm)
		}
	}
	red := RedactToken(raw)
	if !strings.HasPrefix(red, "sha256:") || strings.Contains(red, tok) {
		t.Fatalf("bad redaction: %q", red)
	}
}

func TestFrameHeaderRoundTrip(t *testing.T) {
	var hdr [frameHeaderSize]byte
	encodeFrameHeader(hdr[:], frameWindow, 0, 0x01020304, 4)
	if frameType(hdr[0]) != frameWindow {
		t.Fatalf("type = %d", hdr[0])
	}
	if got := binary.BigEndian.Uint32(hdr[4:8]); got != 0x01020304 {
		t.Fatalf("streamID = %x", got)
	}
	if got := binary.BigEndian.Uint32(hdr[8:12]); got != 4 {
		t.Fatalf("length = %d", got)
	}
	if hdr[2] != 0 || hdr[3] != 0 {
		t.Fatal("reserved bytes must be zero")
	}
}

func BenchmarkEchoThroughput(b *testing.B) {
	tok := make([]byte, 32)
	_, _ = rand.Read(tok)
	srv := &Server{Token: tok, ControlAddr: "127.0.0.1:0", PublicAddr: "127.0.0.1:0"}
	if err := srv.Listen(); err != nil {
		b.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); _ = srv.Close() }()
	go func() { _ = srv.Serve(ctx) }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen target: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()

	cl := &Client{ServerAddr: srv.ControlListenAddr(), TargetAddr: ln.Addr().String(), Token: tok, MinBackoff: 20 * time.Millisecond}
	cctx, ccancel := context.WithCancel(ctx)
	defer ccancel()
	go func() { _ = cl.Run(cctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for !srv.HasClient() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	payload := make([]byte, 1<<20)
	_, _ = rand.Read(payload)
	conn, err := net.Dial("tcp", srv.PublicListenAddr())
	if err != nil {
		b.Fatalf("dial public: %v", err)
	}
	defer conn.Close()

	b.SetBytes(int64(len(payload)))
	got := make([]byte, len(payload))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		werr := make(chan error, 1)
		go func() {
			_, err := conn.Write(payload)
			werr <- err
		}()
		if _, err := io.ReadFull(conn, got); err != nil {
			b.Fatalf("read: %v", err)
		}
		if err := <-werr; err != nil {
			b.Fatalf("write: %v", err)
		}
	}
}
