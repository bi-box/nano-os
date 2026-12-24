package s3

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Streaming authenticated encryption format for encrypted backups ("NCBK1"):
//   - Header: magic "NCBK1\n" (6B) || salt (16B) || noncePrefix (4B)
//   - Key = PBKDF2-HMAC-SHA256(pass, salt, 100000 iter, 32B)
//   - Nonce per frame = noncePrefix (4B) || bigEndian(seq) (8B)  -> unique per frame
//   - AAD per frame = bigEndian(seq) (8B) || eofFlag (1B: 1 on final frame, else 0)
//     Binding seq into AAD prevents frame reordering/removal; binding the EOF flag
//     and requiring a final flagged frame prevents tail-truncation attacks.
//   - Frame body on wire: uint32BE(ciphertextLen) || ciphertext+GCMTag
//   - Memory bound: at most one 256 KiB plaintext frame + one ciphertext frame.
const (
	encMagic     = "NCBK1\n"
	encSaltLen   = 16
	encNoncePref = 4
	encFrameSize = 256 * 1024 // 256 KiB plaintext per frame -> O(256 KiB) peak memory
	encIter      = 100_000
)

func deriveEncKey(pass string, salt []byte) ([]byte, error) {
	if pass == "" {
		return nil, errors.New("empty encryption key/passphrase")
	}
	return pbkdf2.Key(sha256.New, pass, salt, encIter, 32)
}

func encNonce(prefix []byte, seq uint64) []byte {
	var n [12]byte
	copy(n[:4], prefix)
	binary.BigEndian.PutUint64(n[4:], seq)
	return n[:]
}

func encAAD(seq uint64, eof byte) []byte {
	var aad [9]byte
	binary.BigEndian.PutUint64(aad[:8], seq)
	aad[8] = eof
	return aad[:]
}

// EncryptStream reads src in 256 KiB frames and writes a self-authenticating
// encrypted stream to dst. Passphrase is never written anywhere on disk.
func EncryptStream(dst io.Writer, src io.Reader, pass string) error {
	var salt [encSaltLen]byte
	var prefix [encNoncePref]byte
	if _, err := io.ReadFull(rand.Reader, salt[:]); err != nil {
		return err
	}
	if _, err := io.ReadFull(rand.Reader, prefix[:]); err != nil {
		return err
	}
	key, err := deriveEncKey(pass, salt[:])
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(dst, 32*1024)
	if _, err := bw.WriteString(encMagic); err != nil {
		return err
	}
	if _, err := bw.Write(salt[:]); err != nil {
		return err
	}
	if _, err := bw.Write(prefix[:]); err != nil {
		return err
	}

	br := bufio.NewReaderSize(src, 4096)
	plain := make([]byte, encFrameSize)
	ctBuf := make([]byte, 0, encFrameSize+gcm.Overhead())
	var hdr [4]byte
	var seq uint64
	for {
		n, rerr := io.ReadFull(br, plain)
		eofFlag := byte(0)
		switch {
		case errors.Is(rerr, io.EOF):
			// Stream completely empty: emit one authenticated empty EOF frame.
			n = 0
			eofFlag = 1
		case errors.Is(rerr, io.ErrUnexpectedEOF):
			// Final partial frame.
			eofFlag = 1
		case rerr != nil:
			return rerr
		default:
			// Full 256 KiB frame: peek 1 byte so an exact multiple of frame size
			// still marks its true last frame with eofFlag=1 (no trailing frame needed).
			if _, perr := br.Peek(1); errors.Is(perr, io.EOF) {
				eofFlag = 1
			} else if perr != nil {
				return perr
			}
		}

		ctBuf = gcm.Seal(ctBuf[:0], encNonce(prefix[:], seq), plain[:n], encAAD(seq, eofFlag))
		binary.BigEndian.PutUint32(hdr[:], uint32(len(ctBuf)))
		if _, err := bw.Write(hdr[:]); err != nil {
			return err
		}
		if _, err := bw.Write(ctBuf); err != nil {
			return err
		}
		seq++
		if eofFlag == 1 {
			return bw.Flush()
		}
	}
}

// DecryptStream decrypts a NCBK1 stream to dst, failing on wrong passphrase,
// any bit-flip corruption, frame reordering, tail truncation, or trailing bytes.
// Callers restoring files must stage into temporary files and rename only after
// DecryptStream returns nil (earlier frames are already authenticated and emitted).
func DecryptStream(dst io.Writer, src io.Reader, pass string) error {
	header := make([]byte, len(encMagic)+encSaltLen+encNoncePref)
	if _, err := io.ReadFull(src, header); err != nil {
		return errors.New("encrypted stream too short (bad header)")
	}
	if string(header[:len(encMagic)]) != encMagic {
		return errors.New("not a NanoEngine encrypted stream (bad magic)")
	}
	salt := header[len(encMagic) : len(encMagic)+encSaltLen]
	prefix := header[len(encMagic)+encSaltLen:]
	key, err := deriveEncKey(pass, salt)
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}

	var seq uint64
	maxCipher := encFrameSize + gcm.Overhead()
	ctBuf := make([]byte, maxCipher)
	plainBuf := make([]byte, 0, encFrameSize)
	bw := bufio.NewWriterSize(dst, 32*1024)
	for {
		var hdr [4]byte
		_, err := io.ReadFull(src, hdr[:])
		if errors.Is(err, io.EOF) {
			// Clean EOF without a final flagged frame = truncated stream!
			return errors.New("encrypted stream truncated (missing final authenticated frame)")
		}
		if err != nil {
			return err
		}
		ln := int(binary.BigEndian.Uint32(hdr[:]))
		if ln < gcm.Overhead() || ln > maxCipher {
			return fmt.Errorf("invalid frame length %d (corrupt header or stream)", ln)
		}
		if _, err := io.ReadFull(src, ctBuf[:ln]); err != nil {
			return errors.New("encrypted stream truncated inside frame")
		}
		// Try non-EOF flag first, then EOF flag (both authenticated).
		p1, err1 := gcm.Open(plainBuf[:0], encNonce(prefix, seq), ctBuf[:ln], encAAD(seq, 0))
		if err1 == nil {
			if _, werr := bw.Write(p1); werr != nil {
				return werr
			}
			seq++
			continue
		}
		p2, err2 := gcm.Open(plainBuf[:0], encNonce(prefix, seq), ctBuf[:ln], encAAD(seq, 1))
		if err2 != nil {
			return errors.New("frame authentication failed (wrong key, corruption, or reordering)")
		}
		if _, werr := bw.Write(p2); werr != nil {
			return werr
		}
		if err := bw.Flush(); err != nil {
			return err
		}
		// Final frame consumed: there must be no trailing bytes.
		var one [1]byte
		if _, rerr := io.ReadFull(src, one[:]); !errors.Is(rerr, io.EOF) {
			return errors.New("unexpected trailing bytes after final authenticated frame")
		}
		return nil
	}
}
