package rtun

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// Server exposes a public TCP listener and forwards every accepted connection
// as a stream over the authenticated control connection of the most recent
// client. A newly authenticated client atomically replaces the previous one.
type Server struct {
	Token       []byte
	ControlAddr string
	PublicAddr  string
	MaxStreams  int
	Logf        func(string, ...any)

	controlLn net.Listener
	publicLn  net.Listener

	mu      sync.Mutex
	cur     *session
	closed  bool
	ctx     context.Context
	cancel  context.CancelFunc
	logOnce sync.Once
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// Listen binds the control and public listeners. Call Serve afterwards.
func (s *Server) Listen() error {
	if len(s.Token) == 0 {
		return errors.New("rtun: server token is required")
	}
	if s.ControlAddr == "" {
		s.ControlAddr = ":7443"
	}
	if s.PublicAddr == "" {
		s.PublicAddr = ":8080"
	}
	cln, err := net.Listen("tcp", s.ControlAddr)
	if err != nil {
		return fmt.Errorf("listen control %s: %w", s.ControlAddr, err)
	}
	pln, err := net.Listen("tcp", s.PublicAddr)
	if err != nil {
		_ = cln.Close()
		return fmt.Errorf("listen public %s: %w", s.PublicAddr, err)
	}
	s.controlLn = cln
	s.publicLn = pln
	return nil
}

// ControlAddr returns the bound control address (useful with ":0").
func (s *Server) ControlListenAddr() string {
	if s.controlLn == nil {
		return ""
	}
	return s.controlLn.Addr().String()
}

// PublicAddr returns the bound public address (useful with ":0").
func (s *Server) PublicListenAddr() string {
	if s.publicLn == nil {
		return ""
	}
	return s.publicLn.Addr().String()
}

// HasClient reports whether a tunnel client is currently connected.
func (s *Server) HasClient() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur != nil && !s.cur.isClosed()
}

// Serve runs both accept loops until ctx is cancelled or a listener fails.
func (s *Server) Serve(ctx context.Context) error {
	if s.controlLn == nil || s.publicLn == nil {
		if err := s.Listen(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.ctx = ctx
	s.cancel = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.Close()
	}()

	errCh := make(chan error, 2)
	go func() { errCh <- s.acceptControl() }()
	go func() { errCh <- s.acceptPublic() }()

	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		if err != nil {
			return err
		}
		return nil
	}
}

// Close stops listeners and drops the active client session.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cur := s.cur
	s.cur = nil
	cancel := s.cancel
	cln, pln := s.controlLn, s.publicLn
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if cln != nil {
		_ = cln.Close()
	}
	if pln != nil {
		_ = pln.Close()
	}
	if cur != nil {
		cur.close(errors.New("rtun: server closing"))
	}
	return nil
}

func (s *Server) acceptControl() error {
	sem := make(chan struct{}, 8)
	for {
		conn, err := s.controlLn.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		select {
		case sem <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		go func(c net.Conn) {
			defer func() { <-sem }()
			s.handleControl(c)
		}(conn)
	}
}

func (s *Server) acceptPublic() error {
	for {
		conn, err := s.publicLn.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go s.handlePublic(conn)
	}
}

func (s *Server) handleControl(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(15 * time.Second)
	}
	addr := "?"
	if ra := conn.RemoteAddr(); ra != nil {
		addr = ra.String()
	}
	sendKey, recvKey, err := serverHandshake(conn, s.Token)
	if err != nil {
		s.logf("rtun: rejected control connection from %s: %v", addr, err)
		_ = conn.Close()
		return
	}
	sess, err := newSession(conn, false, sendKey, recvKey, s.MaxStreams, nil, s.logf)
	if err != nil {
		s.logf("rtun: init session from %s failed: %v", addr, err)
		_ = conn.Close()
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		sess.close(errors.New("rtun: server closing"))
		return
	}
	old := s.cur
	s.cur = sess
	s.mu.Unlock()

	if old != nil {
		old.close(errors.New("rtun: replaced by a new client"))
		s.logf("rtun: client %s replaced the previous connection", addr)
	} else {
		s.logf("rtun: client connected from %s", addr)
	}
	sess.start()
	<-sess.done

	s.mu.Lock()
	if s.cur == sess {
		s.cur = nil
	}
	s.mu.Unlock()
	if err := sess.errString(); err != nil {
		s.logf("rtun: client %s disconnected: %v", addr, err)
	} else {
		s.logf("rtun: client %s disconnected", addr)
	}
}

func (s *Server) handlePublic(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(15 * time.Second)
	}
	s.mu.Lock()
	sess := s.cur
	s.mu.Unlock()
	if sess == nil || sess.isClosed() {
		_ = conn.Close()
		return
	}
	if err := sess.openStream(conn); err != nil {
		_ = conn.Close()
	}
}
