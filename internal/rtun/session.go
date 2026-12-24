package rtun

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// smallChunkCopy: DATA payloads smaller than this are copied out of the
	// pooled 16 KiB buffer into an exact-size slice, so a peer sending many
	// tiny frames cannot pin a 16 KiB buffer per byte of window.
	smallChunkCopy = 1024
	// maxQueuedChunks bounds the number of queued inbound chunks per stream.
	maxQueuedChunks = 4096
)

var (
	errSessionClosed  = errors.New("rtun: session closed")
	errTooManyStreams = errors.New("rtun: too many streams")
)

type session struct {
	conn net.Conn
	br   *bufio.Reader
	bw   *bufio.Writer

	isClient   bool
	maxStreams int
	onOpen     func(*stream)
	logf       func(string, ...any)

	writeMu  sync.Mutex
	writeErr error
	enc      cipher.AEAD
	dec      cipher.AEAD
	sendSeq  uint64
	recvSeq  uint64
	encBuf   []byte // guarded by writeMu

	mu      sync.Mutex
	streams map[uint32]*stream
	nextID  uint32
	closed  bool

	closeOnce sync.Once
	done      chan struct{}
	errMu     sync.Mutex
	err       error

	lastRecv atomic.Int64
}

func newSession(conn net.Conn, isClient bool, sendKey, recvKey []byte, maxStreams int, onOpen func(*stream), logf func(string, ...any)) (*session, error) {
	if maxStreams <= 0 {
		maxStreams = DefaultMaxStreams
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	encBlock, err := aes.NewCipher(sendKey)
	if err != nil {
		return nil, fmt.Errorf("rtun: send key: %w", err)
	}
	enc, err := cipher.NewGCM(encBlock)
	if err != nil {
		return nil, fmt.Errorf("rtun: send gcm: %w", err)
	}
	decBlock, err := aes.NewCipher(recvKey)
	if err != nil {
		return nil, fmt.Errorf("rtun: recv key: %w", err)
	}
	dec, err := cipher.NewGCM(decBlock)
	if err != nil {
		return nil, fmt.Errorf("rtun: recv gcm: %w", err)
	}
	return &session{
		conn:       conn,
		br:         bufio.NewReaderSize(conn, 32<<10),
		bw:         bufio.NewWriterSize(conn, 32<<10),
		isClient:   isClient,
		maxStreams: maxStreams,
		onOpen:     onOpen,
		logf:       logf,
		streams:    make(map[uint32]*stream),
		done:       make(chan struct{}),
		enc:        enc,
		dec:        dec,
		encBuf:     make([]byte, frameHeaderSize, frameHeaderSize+maxFrameCipher),
	}, nil
}

func (s *session) start() {
	s.lastRecv.Store(time.Now().UnixNano())
	go s.keepalive()
	go s.readLoop()
}

func (s *session) errString() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

func (s *session) isClosed() bool {
	s.mu.Lock()
	c := s.closed
	s.mu.Unlock()
	return c
}

func (s *session) close(err error) {
	s.closeOnce.Do(func() {
		s.errMu.Lock()
		s.err = err
		s.errMu.Unlock()

		s.mu.Lock()
		s.closed = true
		streams := make([]*stream, 0, len(s.streams))
		for _, st := range s.streams {
			streams = append(streams, st)
		}
		s.streams = make(map[uint32]*stream)
		s.mu.Unlock()

		_ = s.conn.Close()
		for _, st := range streams {
			st.abort()
		}
		close(s.done)
	})
}

func (s *session) keepalive() {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			if time.Since(time.Unix(0, s.lastRecv.Load())) > sessionIdleTimeout {
				s.close(errors.New("rtun: session idle timeout"))
				return
			}
			if err := s.sendFrame(framePing, 0, 0, nil); err != nil {
				return
			}
		}
	}
}

func (s *session) sendFrame(typ frameType, flags uint8, streamID uint32, payload []byte) error {
	if len(payload) > maxFramePayload {
		return fmt.Errorf("rtun: payload %d exceeds frame limit %d", len(payload), maxFramePayload)
	}
	s.writeMu.Lock()
	if s.writeErr != nil {
		err := s.writeErr
		s.writeMu.Unlock()
		return err
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	var hdr [frameHeaderSize]byte
	encodeFrameHeader(hdr[:], typ, flags, streamID, len(payload)+gcmTagSize)
	var nonce [aeadNonceSize]byte
	binary.BigEndian.PutUint64(nonce[4:], s.sendSeq)
	s.sendSeq++
	ct := s.enc.Seal(s.encBuf[:frameHeaderSize], nonce[:], payload, hdr[:])
	copy(ct[:frameHeaderSize], hdr[:])
	_, err := s.bw.Write(ct)
	if err == nil {
		err = s.bw.Flush()
	}
	if err != nil {
		s.writeErr = err
	}
	s.writeMu.Unlock()
	if err != nil {
		s.close(err)
	}
	return err
}

func (s *session) readFrame() (frameType, uint8, uint32, *frameBuf, int, error) {
	var hdr [frameHeaderSize]byte
	if _, err := io.ReadFull(s.br, hdr[:]); err != nil {
		return 0, 0, 0, nil, 0, err
	}
	typ := frameType(hdr[0])
	flags := hdr[1]
	id := binary.BigEndian.Uint32(hdr[4:8])
	ctLen := int(binary.BigEndian.Uint32(hdr[8:12]))
	if ctLen < gcmTagSize || ctLen > maxFrameCipher {
		return 0, 0, 0, nil, 0, fmt.Errorf("rtun: frame ciphertext length %d out of range", ctLen)
	}
	buf := getBuf()
	if _, err := io.ReadFull(s.br, buf[:ctLen]); err != nil {
		putBuf(buf)
		return 0, 0, 0, nil, 0, err
	}
	var nonce [aeadNonceSize]byte
	binary.BigEndian.PutUint64(nonce[4:], s.recvSeq)
	plain, err := s.dec.Open(buf[:0], nonce[:], buf[:ctLen], hdr[:])
	if err != nil {
		putBuf(buf)
		return 0, 0, 0, nil, 0, fmt.Errorf("rtun: frame authentication failed: %w", err)
	}
	s.recvSeq++
	return typ, flags, id, buf, len(plain), nil
}

func (s *session) readLoop() {
	for {
		typ, _, id, buf, n, err := s.readFrame()
		if err != nil {
			s.close(err)
			return
		}
		s.lastRecv.Store(time.Now().UnixNano())
		switch typ {
		case frameOpen:
			putBuf(buf)
			if !s.isClient {
				s.close(errors.New("rtun: protocol error: OPEN received by server"))
				return
			}
			s.handleOpen(id)
		case frameData:
			s.handleData(id, buf, n)
		case frameFin:
			putBuf(buf)
			s.handleFin(id)
		case frameRst:
			putBuf(buf)
			s.handleRst(id)
		case frameWindow:
			if n != 4 {
				putBuf(buf)
				s.close(fmt.Errorf("rtun: protocol error: WINDOW payload %d", n))
				return
			}
			inc := binary.BigEndian.Uint32(buf[:4])
			putBuf(buf)
			if inc == 0 || inc > initialStreamWindow {
				s.close(fmt.Errorf("rtun: protocol error: WINDOW increment %d", inc))
				return
			}
			s.handleWindow(id, int(inc))
		case framePing:
			var err error
			if n > 0 {
				err = s.sendFrame(framePong, 0, 0, buf[:n])
				putBuf(buf)
			} else {
				putBuf(buf)
				err = s.sendFrame(framePong, 0, 0, nil)
			}
			if err != nil {
				return
			}
		case framePong:
			putBuf(buf)
		default:
			putBuf(buf)
			s.close(fmt.Errorf("rtun: protocol error: unknown frame type %d", uint8(typ)))
			return
		}
	}
}

func (s *session) addStream(st *stream) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if _, dup := s.streams[st.id]; dup {
		return false
	}
	if s.maxStreams > 0 && len(s.streams) >= s.maxStreams {
		return false
	}
	s.streams[st.id] = st
	return true
}

func (s *session) removeStream(id uint32) {
	s.mu.Lock()
	delete(s.streams, id)
	s.mu.Unlock()
}

func (s *session) getStream(id uint32) *stream {
	s.mu.Lock()
	st := s.streams[id]
	s.mu.Unlock()
	return st
}

func (s *session) streamCount() int {
	s.mu.Lock()
	n := len(s.streams)
	s.mu.Unlock()
	return n
}

func (s *session) handleOpen(id uint32) {
	if id == 0 {
		s.close(errors.New("rtun: protocol error: OPEN stream 0"))
		return
	}
	st := newStream(s, id, nil)
	if !s.addStream(st) {
		if err := s.sendFrame(frameRst, 0, id, nil); err != nil {
			return
		}
		return
	}
	st.start()
	if s.onOpen != nil {
		s.onOpen(st)
	}
}

func (s *session) handleData(id uint32, buf *frameBuf, n int) {
	if n == 0 || buf == nil {
		putBuf(buf)
		return
	}
	st := s.getStream(id)
	if st == nil {
		putBuf(buf)
		return
	}
	if !st.pushInbound(buf, n) {
		s.logf("rtun: stream %d exceeded receive window/queue, resetting", id)
		if err := s.sendFrame(frameRst, 0, id, nil); err != nil {
			return
		}
		st.abort()
	}
}

func (s *session) handleFin(id uint32) {
	if st := s.getStream(id); st != nil {
		st.markRemoteFin()
	}
}

func (s *session) handleRst(id uint32) {
	if st := s.getStream(id); st != nil {
		st.abort()
	}
}

func (s *session) handleWindow(id uint32, inc int) {
	if st := s.getStream(id); st != nil {
		st.addWindow(inc)
	}
}

// openStream is called by the server for each accepted public connection.
func (s *session) openStream(conn net.Conn) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errSessionClosed
	}
	if s.maxStreams > 0 && len(s.streams) >= s.maxStreams {
		s.mu.Unlock()
		return errTooManyStreams
	}
	var id uint32
	for i := 0; i < 1<<20; i++ {
		s.nextID++
		if s.nextID == 0 {
			s.nextID = 1
		}
		if _, dup := s.streams[s.nextID]; !dup {
			id = s.nextID
			break
		}
	}
	if id == 0 {
		s.mu.Unlock()
		return errTooManyStreams
	}
	st := newStream(s, id, conn)
	s.streams[id] = st
	s.mu.Unlock()

	if err := s.sendFrame(frameOpen, 0, id, nil); err != nil {
		s.removeStream(id)
		st.abort()
		return err
	}
	st.start()
	return nil
}

// stream is one forwarded TCP connection. Two goroutines pump it:
// pumpOutbound reads the local socket and sends DATA/FIN to the peer;
// pumpInbound writes received DATA to the local socket and grants window.
type stream struct {
	id   uint32
	sess *session

	connReady chan struct{}
	conn      net.Conn // written before connReady is closed

	mu         sync.Mutex
	aborted    bool
	connClosed bool

	inMu     sync.Mutex
	inQueue  []inChunk
	inBytes  int
	inClosed bool
	inNotify chan struct{} // buffered(1)

	winMu     sync.Mutex
	winCond   *sync.Cond
	sendWin   int
	winClosed bool

	finSent atomic.Bool
	finRecv atomic.Bool

	outDone    atomic.Bool
	inDone     atomic.Bool
	finishOnce sync.Once
	closeOnce  sync.Once
	done       chan struct{}
}

type inChunk struct {
	data []byte
	buf  *frameBuf
}

func (c inChunk) release() {
	if c.buf != nil {
		putBuf(c.buf)
	}
}

func newStream(sess *session, id uint32, conn net.Conn) *stream {
	st := &stream{
		id:        id,
		sess:      sess,
		connReady: make(chan struct{}),
		inNotify:  make(chan struct{}, 1),
		sendWin:   initialStreamWindow,
		done:      make(chan struct{}),
	}
	st.winCond = sync.NewCond(&st.winMu)
	if conn != nil {
		st.conn = conn
		close(st.connReady)
	}
	return st
}

func (st *stream) start() {
	go st.pumpOutbound()
	go st.pumpInbound()
}

// attach binds the local socket after an asynchronous dial completes.
func (st *stream) attach(conn net.Conn) bool {
	st.mu.Lock()
	if st.aborted {
		st.mu.Unlock()
		_ = conn.Close()
		return false
	}
	st.conn = conn
	st.mu.Unlock()
	close(st.connReady)
	return true
}

func (st *stream) isAborted() bool {
	st.mu.Lock()
	a := st.aborted
	st.mu.Unlock()
	return a
}

func (st *stream) abort() {
	st.sess.removeStream(st.id)
	st.closeLocal()
}

func (st *stream) closeLocal() {
	st.closeOnce.Do(func() {
		st.mu.Lock()
		st.aborted = true
		conn := st.conn
		st.mu.Unlock()

		st.winMu.Lock()
		st.winClosed = true
		st.winCond.Broadcast()
		st.winMu.Unlock()

		st.inMu.Lock()
		st.inClosed = true
		for _, c := range st.inQueue {
			c.release()
		}
		st.inQueue = nil
		st.inBytes = 0
		st.inMu.Unlock()
		st.signalIn()

		if conn != nil {
			_ = conn.Close()
		}
		close(st.done)
	})
}

func (st *stream) signalIn() {
	select {
	case st.inNotify <- struct{}{}:
	default:
	}
}

func (st *stream) pushInbound(buf *frameBuf, n int) bool {
	var c inChunk
	if n < smallChunkCopy {
		small := make([]byte, n)
		copy(small, buf[:n])
		c.data = small
		putBuf(buf)
	} else {
		c.data = buf[:n]
		c.buf = buf
	}
	st.inMu.Lock()
	if st.inClosed || st.inBytes+n > initialStreamWindow || len(st.inQueue) >= maxQueuedChunks {
		st.inMu.Unlock()
		c.release()
		return false
	}
	st.inQueue = append(st.inQueue, c)
	st.inBytes += n
	st.inMu.Unlock()
	st.signalIn()
	return true
}

func (st *stream) popInbound() (inChunk, bool) {
	for {
		st.inMu.Lock()
		if len(st.inQueue) > 0 {
			c := st.inQueue[0]
			st.inQueue[0] = inChunk{}
			st.inQueue = st.inQueue[1:]
			st.inBytes -= len(c.data)
			if len(st.inQueue) == 0 {
				st.inQueue = nil
			}
			st.inMu.Unlock()
			return c, true
		}
		closed := st.inClosed
		st.inMu.Unlock()
		if closed {
			return inChunk{}, false
		}
		select {
		case <-st.inNotify:
		case <-st.done:
			return inChunk{}, false
		}
	}
}

func (st *stream) inEmpty() bool {
	st.inMu.Lock()
	empty := len(st.inQueue) == 0
	st.inMu.Unlock()
	return empty
}

func (st *stream) markRemoteFin() {
	st.finRecv.Store(true)
	st.inMu.Lock()
	st.inClosed = true
	st.inMu.Unlock()
	st.signalIn()
}

func (st *stream) markOutDone() {
	st.outDone.Store(true)
	st.checkFinish()
}

func (st *stream) markInDone() {
	st.inDone.Store(true)
	st.checkFinish()
}

func (st *stream) checkFinish() {
	if st.outDone.Load() && st.inDone.Load() {
		st.finishOnce.Do(func() {
			st.sess.removeStream(st.id)
			st.closeLocal()
		})
	}
}

func (st *stream) takeSendCredit(max int) int {
	st.winMu.Lock()
	for st.sendWin <= 0 && !st.winClosed {
		st.winCond.Wait()
	}
	if st.winClosed {
		st.winMu.Unlock()
		return 0
	}
	n := max
	if n > st.sendWin {
		n = st.sendWin
	}
	st.sendWin -= n
	st.winMu.Unlock()
	return n
}

func (st *stream) addWindow(inc int) {
	st.winMu.Lock()
	if !st.winClosed {
		st.sendWin += inc
		if st.sendWin > initialStreamWindow {
			st.sendWin = initialStreamWindow
		}
		st.winCond.Broadcast()
	}
	st.winMu.Unlock()
}

func (st *stream) grantWindow(n int) {
	if n <= 0 || n > initialStreamWindow {
		return
	}
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], uint32(n))
	_ = st.sess.sendFrame(frameWindow, 0, st.id, p[:])
}

func (st *stream) sendFIN() {
	if st.isAborted() {
		return
	}
	if st.finSent.Swap(true) {
		return
	}
	_ = st.sess.sendFrame(frameFin, 0, st.id, nil)
}

func (st *stream) sendRST() {
	if st.isAborted() {
		return
	}
	_ = st.sess.sendFrame(frameRst, 0, st.id, nil)
	st.abort()
}

func (st *stream) closeLocalWrite() {
	st.mu.Lock()
	conn := st.conn
	skip := st.aborted || st.connClosed
	if !skip {
		st.connClosed = true
	}
	st.mu.Unlock()
	if skip || conn == nil {
		return
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

func (st *stream) pumpOutbound() {
	defer st.markOutDone()

	select {
	case <-st.connReady:
	case <-st.done:
		return
	}
	if st.isAborted() {
		return
	}
	conn := st.conn
	buf := getBuf()
	defer putBuf(buf)

	for {
		n, rerr := conn.Read(buf[:maxFramePayload])
		if n > 0 {
			off := 0
			for off < n {
				got := st.takeSendCredit(n - off)
				if got <= 0 {
					return
				}
				if err := st.sess.sendFrame(frameData, 0, st.id, buf[off:off+got]); err != nil {
					st.abort()
					return
				}
				off += got
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				st.sendFIN()
			} else if !st.isAborted() {
				st.sendRST()
			}
			return
		}
	}
}

func (st *stream) pumpInbound() {
	defer st.markInDone()

	consumed := 0
	for {
		chunk, ok := st.popInbound()
		if !ok {
			if consumed > 0 && !st.isAborted() {
				st.grantWindow(consumed)
			}
			st.closeLocalWrite()
			return
		}
		select {
		case <-st.connReady:
		case <-st.done:
			chunk.release()
			return
		}
		if st.isAborted() {
			chunk.release()
			return
		}
		conn := st.conn
		_, werr := conn.Write(chunk.data)
		chunk.release()
		if werr != nil {
			st.sendRST()
			return
		}
		consumed += len(chunk.data)
		if consumed >= windowUpdateThreshold || st.inEmpty() {
			st.grantWindow(consumed)
			consumed = 0
		}
	}
}
