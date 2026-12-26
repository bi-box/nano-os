package img

import (
	"bytes"
	"encoding/binary"
	"io"
)

// exifScanLimit bounds how many leading bytes we read when looking for the
// JPEG APP1 Exif segment. Real-world Exif blocks are far smaller (a few KiB),
// so 64 KiB is generous while keeping memory negligible on 64 MiB machines.
const exifScanLimit = 64 << 10

// parseExifOrientation returns the EXIF orientation tag (1..8) found in a JPEG
// byte stream, or 1 when the stream is not a JPEG / has no Exif / the tag is
// missing or invalid. It never panics on malformed input.
func parseExifOrientation(data []byte) int {
	seg := extractExifSegment(data)
	if seg == nil {
		return 1
	}
	// seg = FF E1 lenHi lenLo "Exif\0\0" <tiff...>
	if len(seg) < 4+6 {
		return 1
	}
	return parseTIFFOrientation(seg[10:])
}

// parseTIFFOrientation reads tag 0x0112 (Orientation) from IFD0 of a TIFF
// block (starting with "II"/"MM"). Returns 1 on any malformed data.
func parseTIFFOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(t[2:4]) != 42 {
		return 1
	}
	off := int(bo.Uint32(t[4:8]))
	if off < 8 || off+2 > len(t) {
		return 1
	}
	n := int(bo.Uint16(t[off : off+2]))
	// Each IFD entry is 12 bytes; bound the loop by remaining bytes.
	for i := 0; i < n; i++ {
		e := off + 2 + i*12
		if e+12 > len(t) {
			return 1
		}
		tag := bo.Uint16(t[e : e+2])
		if tag != 0x0112 {
			continue
		}
		typ := bo.Uint16(t[e+2 : e+4])
		cnt := bo.Uint32(t[e+4 : e+8])
		if typ != 3 || cnt < 1 { // SHORT
			return 1
		}
		v := int(bo.Uint16(t[e+8 : e+10]))
		if v >= 1 && v <= 8 {
			return v
		}
		return 1
	}
	return 1
}

// extractExifSegment walks JPEG markers and returns the raw APP1 Exif segment
// (including the FF E1 marker and length bytes) so it can be re-injected into a
// re-encoded JPEG. Returns nil when absent or malformed.
func extractExifSegment(data []byte) []byte {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return nil
	}
	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xFF {
			// Not aligned to a marker: malformed stream, stop scanning.
			return nil
		}
		// Skip fill bytes (0xFF padding).
		for pos+1 < len(data) && data[pos+1] == 0xFF {
			pos++
		}
		if pos+4 > len(data) {
			return nil
		}
		marker := data[pos+1]
		if marker == 0x00 {
			return nil
		}
		// Standalone markers without length.
		if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			pos += 2
			continue
		}
		if marker == 0xDA || marker == 0xD9 { // SOS / EOI: no more metadata segments
			return nil
		}
		segLen := int(data[pos+2])<<8 | int(data[pos+3])
		if segLen < 2 || pos+2+segLen > len(data) {
			return nil
		}
		payload := data[pos+4 : pos+2+segLen]
		if marker == 0xE1 && len(payload) >= 6 && bytes.Equal(payload[:6], []byte("Exif\x00\x00")) {
			return data[pos : pos+2+segLen]
		}
		pos += 2 + segLen
	}
	return nil
}

// exifInjectWriter inserts a raw APP1 Exif segment right after the JPEG SOI
// marker while streaming jpeg.Encode output to w. No full-output buffer is
// allocated, keeping memory flat regardless of output size.
type exifInjectWriter struct {
	w       io.Writer
	exif    []byte
	started bool
	head    [2]byte
	headN   int
}

func (e *exifInjectWriter) Write(p []byte) (int, error) {
	total := len(p)
	if e.started {
		return e.w.Write(p)
	}
	// Buffer until we have the first two bytes (SOI).
	for e.headN < 2 && len(p) > 0 {
		e.head[e.headN] = p[0]
		e.headN++
		p = p[1:]
	}
	if e.headN < 2 {
		return total, nil
	}
	e.started = true
	if e.head[0] != 0xFF || e.head[1] != 0xD8 {
		return 0, io.ErrUnexpectedEOF
	}
	if _, err := e.w.Write([]byte{0xFF, 0xD8}); err != nil {
		return 0, err
	}
	if len(e.exif) > 0 {
		if _, err := e.w.Write(e.exif); err != nil {
			return 0, err
		}
	}
	if len(p) > 0 {
		if _, err := e.w.Write(p); err != nil {
			return 0, err
		}
	}
	return total, nil
}

// Flush writes the buffered SOI when jpeg.Encode emitted fewer than 2 bytes in
// total (practically impossible, but keeps the writer total).
func (e *exifInjectWriter) Flush() error {
	if !e.started && e.headN == 2 {
		e.started = true
		if _, err := e.w.Write([]byte{0xFF, 0xD8}); err != nil {
			return err
		}
		if len(e.exif) > 0 {
			if _, err := e.w.Write(e.exif); err != nil {
				return err
			}
		}
	}
	return nil
}
