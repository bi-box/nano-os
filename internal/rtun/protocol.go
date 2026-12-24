// Package rtun implements a self-contained reverse TCP tunnel for NanoEngine.
//
// A client behind NAT (or without a public IPv4 address) keeps one
// authenticated, multiplexed connection to a server that has a public IPv4
// address. Every TCP connection accepted on the server's public listener is
// forwarded as an independent stream over that connection to a target on the
// client side. It replaces frpc / ssh -R with a pure standard library binary
// that keeps a handful of goroutines and a bounded per-stream memory budget.
//
// Wire protocol "NR1":
//
//	client -> server: "NR1\n"
//	server -> client: 32-byte nonce S
//	client -> server: 32-byte nonce C || HMAC-SHA256(token, "NR1 client\x00" || S || C)
//	server -> client: HMAC-SHA256(token, "NR1 server\x00" || C || S)
//
// The handshake gives mutual authentication and fresh nonces. Both sides then
// derive two directional AES-256 keys from the shared token and the nonces:
//
//	K(c->s) = HMAC-SHA256(token, "NR1 key c2s\x00" || S || C)
//	K(s->c) = HMAC-SHA256(token, "NR1 key s2c\x00" || C || S)
//
// Every frame is encrypted with AES-256-GCM (12-byte nonce = 64-bit per
// direction frame counter, AAD = the 12-byte frame header):
//
//	+--------+--------+--------+----------------+----------------+
//	| type   | flags  | rsv(2) | streamID (u32) | ctLen (u32)    | 12-byte header (plaintext, AAD)
//	+--------+--------+--------+----------------+----------------+
//	| AES-256-GCM ciphertext (ctLen = plaintext length + 16 tag)  |
//	+-------------------------------------------------------------+
//
// Frame types: OPEN (server -> client), DATA, FIN (half-close), RST (abort),
// WINDOW (credit increment, 4-byte big-endian payload), PING, PONG.
// Every stream starts with a 128 KiB receive window; the receiver returns
// credit with WINDOW frames after writing bytes to the local socket, which
// bounds per-stream buffering to the window size regardless of socket speed.
package rtun

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	protocolMagic = "NR1\n"
	nonceSize     = 32
	macSize       = 32
	gcmTagSize    = 16
	aeadNonceSize = 12

	frameHeaderSize = 12
	maxFramePayload = 16 << 10
	maxFrameCipher  = maxFramePayload + gcmTagSize

	// initialStreamWindow is the per-stream, per-direction receive window.
	// Worst case buffered payload is MaxStreams * initialStreamWindow.
	initialStreamWindow   = 128 << 10
	windowUpdateThreshold = initialStreamWindow / 4

	// DefaultMaxStreams bounds concurrent forwarded connections.
	DefaultMaxStreams = 32

	handshakeTimeout   = 10 * time.Second
	writeTimeout       = 15 * time.Second
	pingInterval       = 15 * time.Second
	sessionIdleTimeout = 45 * time.Second

	// minTokenLen / maxTokenLen bound the raw shared secret length.
	minTokenLen = 16
	maxTokenLen = 64
)

type frameType uint8

const (
	frameOpen frameType = 1 + iota
	frameData
	frameFin
	frameRst
	frameWindow
	framePing
	framePong
)

func (t frameType) String() string {
	switch t {
	case frameOpen:
		return "OPEN"
	case frameData:
		return "DATA"
	case frameFin:
		return "FIN"
	case frameRst:
		return "RST"
	case frameWindow:
		return "WINDOW"
	case framePing:
		return "PING"
	case framePong:
		return "PONG"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", uint8(t))
	}
}

// frameBuf is a pooled frame buffer big enough for the largest ciphertext.
// Pooling keeps the data hot path at zero allocations per frame.
type frameBuf [maxFrameCipher]byte

var frameBufPool = sync.Pool{
	New: func() any { return new(frameBuf) },
}

func getBuf() *frameBuf { return frameBufPool.Get().(*frameBuf) }
func putBuf(b *frameBuf) {
	if b != nil {
		frameBufPool.Put(b)
	}
}

func encodeFrameHeader(dst []byte, typ frameType, flags uint8, streamID uint32, ctLen int) {
	dst[0] = byte(typ)
	dst[1] = flags
	dst[2] = 0
	dst[3] = 0
	binary.BigEndian.PutUint32(dst[4:8], streamID)
	binary.BigEndian.PutUint32(dst[8:12], uint32(ctLen))
}

// handshakeMAC derives an HMAC-SHA256 tag/key bound to a role label and two
// 32-byte nonces.
func handshakeMAC(token []byte, label string, first, second []byte) []byte {
	m := hmac.New(sha256.New, token)
	m.Write([]byte("NR1 "))
	m.Write([]byte(label))
	m.Write([]byte{0})
	m.Write(first)
	m.Write(second)
	return m.Sum(nil)
}

// serverHandshake authenticates a tunnel client. It returns the AES-256 keys
// for server->client (send) and client->server (recv) traffic.
func serverHandshake(conn net.Conn, token []byte) (sendKey, recvKey []byte, err error) {
	if len(token) == 0 {
		return nil, nil, errors.New("rtun: empty token")
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	defer conn.SetDeadline(time.Time{})

	var magic [len(protocolMagic)]byte
	if _, err := io.ReadFull(conn, magic[:]); err != nil {
		return nil, nil, fmt.Errorf("read magic: %w", err)
	}
	if string(magic[:]) != protocolMagic {
		return nil, nil, errors.New("bad protocol magic")
	}
	var s [nonceSize]byte
	if _, err := rand.Read(s[:]); err != nil {
		return nil, nil, fmt.Errorf("nonce: %w", err)
	}
	if _, err := conn.Write(s[:]); err != nil {
		return nil, nil, fmt.Errorf("write nonce: %w", err)
	}
	var resp [nonceSize + macSize]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return nil, nil, fmt.Errorf("read client auth: %w", err)
	}
	c := resp[:nonceSize]
	gotMAC := resp[nonceSize:]
	wantMAC := handshakeMAC(token, "client", s[:], c)
	if subtle.ConstantTimeCompare(gotMAC, wantMAC) != 1 {
		return nil, nil, errors.New("authentication failed")
	}
	authS := handshakeMAC(token, "server", c, s[:])
	if _, err := conn.Write(authS); err != nil {
		return nil, nil, fmt.Errorf("write server auth: %w", err)
	}
	return handshakeMAC(token, "key s2c", c, s[:]), handshakeMAC(token, "key c2s", s[:], c), nil
}

func clientHandshake(conn net.Conn, token []byte) (sendKey, recvKey []byte, err error) {
	return clientHandshakeUntil(conn, token, time.Now().Add(handshakeTimeout))
}

// clientHandshakeUntil authenticates the server and derives the same two
// directional AES-256 keys. sendKey is for client->server traffic.
func clientHandshakeUntil(conn net.Conn, token []byte, deadline time.Time) (sendKey, recvKey []byte, err error) {
	if len(token) == 0 {
		return nil, nil, errors.New("rtun: empty token")
	}
	_ = conn.SetDeadline(deadline)
	defer conn.SetDeadline(time.Time{})

	if _, err := conn.Write([]byte(protocolMagic)); err != nil {
		return nil, nil, fmt.Errorf("write magic: %w", err)
	}
	var s [nonceSize]byte
	if _, err := io.ReadFull(conn, s[:]); err != nil {
		return nil, nil, fmt.Errorf("read server nonce: %w", err)
	}
	var c [nonceSize]byte
	if _, err := rand.Read(c[:]); err != nil {
		return nil, nil, fmt.Errorf("nonce: %w", err)
	}
	authC := handshakeMAC(token, "client", s[:], c[:])
	if _, err := conn.Write(append(c[:], authC...)); err != nil {
		return nil, nil, fmt.Errorf("write client auth: %w", err)
	}
	var authS [macSize]byte
	if _, err := io.ReadFull(conn, authS[:]); err != nil {
		return nil, nil, fmt.Errorf("read server auth: %w", err)
	}
	want := handshakeMAC(token, "server", c[:], s[:])
	if subtle.ConstantTimeCompare(authS[:], want) != 1 {
		return nil, nil, errors.New("server authentication failed")
	}
	return handshakeMAC(token, "key c2s", s[:], c[:]), handshakeMAC(token, "key s2c", c[:], s[:]), nil
}

// GenerateToken returns a fresh 32-byte random token encoded as base64url.
func GenerateToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// ParseToken decodes a base64url (or base64) token and validates its length.
func ParseToken(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty token")
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		b, err = base64.StdEncoding.DecodeString(s)
	}
	if err != nil {
		return nil, errors.New("token is not valid base64url")
	}
	if len(b) < minTokenLen || len(b) > maxTokenLen {
		return nil, fmt.Errorf("token must decode to %d..%d bytes, got %d", minTokenLen, maxTokenLen, len(b))
	}
	return b, nil
}

// WriteTokenFile writes a generated token to path with 0600 permissions via
// an atomic rename, creating the parent directory with 0700 if needed.
func WriteTokenFile(path, token string) error {
	if _, err := ParseToken(token); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// LoadTokenFile reads and validates a token file.
func LoadTokenFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseToken(string(b))
}

// RedactToken returns a short non-reversible fingerprint safe for logs.
func RedactToken(token []byte) string {
	if len(token) == 0 {
		return "(empty)"
	}
	sum := sha256.Sum256(token)
	return fmt.Sprintf("sha256:%x…(%dB)", sum[:4], len(token))
}
