package mp4

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
)

const maxMoofBoxBytes = 8 << 20 // legitimate moof boxes are a few KB

// Box is an immutable view over one MP4 box. Raw includes the header bytes.
type Box struct {
	Type   string
	Header int
	Raw    []byte
}

func (b Box) Payload() []byte {
	return b.Raw[b.Header:]
}

func (b Box) Children() ([]Box, error) {
	return ParseBoxes(b.Payload())
}

// ParseBoxes parses consecutive boxes from b. size==0 extends to end of b.
func ParseBoxes(b []byte) ([]Box, error) {
	var out []Box
	pos := 0
	for pos < len(b) {
		if len(b)-pos < 8 {
			return nil, fmt.Errorf("mp4: trailing %d bytes smaller than box header", len(b)-pos)
		}
		sz := uint64(binary.BigEndian.Uint32(b[pos : pos+4]))
		typ := string(b[pos+4 : pos+8])
		hdr := 8
		if sz == 1 {
			if len(b)-pos < 16 {
				return nil, errors.New("mp4: truncated 64-bit box header")
			}
			sz = binary.BigEndian.Uint64(b[pos+8 : pos+16])
			hdr = 16
		} else if sz == 0 {
			sz = uint64(len(b) - pos)
		}
		if sz < uint64(hdr) || sz > uint64(len(b)-pos) {
			return nil, fmt.Errorf("mp4: invalid box %s size %d at %d (remaining %d)", typ, sz, pos, len(b)-pos)
		}
		end := pos + int(sz)
		out = append(out, Box{Type: typ, Header: hdr, Raw: b[pos:end]})
		pos = end
	}
	return out, nil
}

func mustSingleBox(raw []byte) (Box, error) {
	bs, err := ParseBoxes(raw)
	if err != nil || len(bs) != 1 {
		return Box{}, fmt.Errorf("mp4: expected single box, got %d (err=%v)", len(bs), err)
	}
	return bs[0], nil
}

func findChild(b Box, typ string) (Box, bool, error) {
	ch, err := b.Children()
	if err != nil {
		return Box{}, false, err
	}
	for _, c := range ch {
		if c.Type == typ {
			return c, true, nil
		}
	}
	return Box{}, false, nil
}

func wrapBox(typ string, parts ...[]byte) []byte {
	size := 8
	for _, p := range parts {
		size += len(p)
	}
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], typ)
	off := 8
	for _, p := range parts {
		copy(out[off:], p)
		off += len(p)
	}
	return out
}

func copyRaw(b Box) []byte {
	return append([]byte(nil), b.Raw...)
}

// BuildInitSegment merges video init ftyp+moov and optional audio init moov into a single ftyp+moov.
// Video becomes track_ID 1, audio becomes track_ID 2; mvhd/mehd/tkhd durations are normalized,
// fragmented mdhd durations are zeroed, and fragmented elst segment_duration is normalized to 0
// per ISO/IEC 14496-12 §8.6.6 so strict players (e.g. Windows Media Foundation) never drop video.
func BuildInitSegment(vFTYP, vMoov, aMoov []byte, durationMs int64) ([]byte, error) {
	return buildInitSegment(vFTYP, vMoov, aMoov, durationMs, false)
}

func buildInitSegment(vFTYP, vMoov, aMoov []byte, durationMs int64, seeked bool) ([]byte, error) {
	vMoovBox, err := mustSingleBox(vMoov)
	if err != nil || vMoovBox.Type != "moov" {
		return nil, errors.New("mp4: invalid video moov")
	}
	var aMoovBox Box
	hasAudio := len(aMoov) > 0
	if hasAudio {
		aMoovBox, err = mustSingleBox(aMoov)
		if err != nil || aMoovBox.Type != "moov" {
			return nil, errors.New("mp4: invalid audio moov")
		}
	}

	vCh, err := vMoovBox.Children()
	if err != nil {
		return nil, err
	}
	var aCh []Box
	if hasAudio {
		aCh, err = aMoovBox.Children()
		if err != nil {
			return nil, err
		}
	}

	// Pre-scan timescales and fragmentation flags before rewriting any child box so
	// mvex/mehd and audio tkhd/elst always use the final movie timescale regardless of box order.
	mvhdTS := uint32(1000)
	var mvhdRaw []byte
	hasMvex := false
	for _, c := range vCh {
		switch c.Type {
		case "mvhd":
			mvhdRaw = copyRaw(c)
			if ts := parseMVHDTimescale(mvhdRaw); ts > 0 {
				mvhdTS = ts
			}
		case "mvex":
			hasMvex = true
		}
	}
	aMvhdTS := mvhdTS
	for _, c := range aCh {
		switch c.Type {
		case "mvhd":
			if ts := parseMVHDTimescale(c.Raw); ts > 0 {
				aMvhdTS = ts
			}
		case "mvex":
			hasMvex = true
		}
	}

	// Collect traks and mvex trex boxes per role.
	var vTraks, aTraks, others [][]byte
	trexByNewID := map[uint32][]byte{}
	var nonTrexMvex [][]byte

	mehdAdded := false
	collectMvex := func(mvex Box, forcedID uint32) error {
		ch, err := mvex.Children()
		if err != nil {
			return err
		}
		for _, c := range ch {
			switch c.Type {
			case "trex":
				cp := copyRaw(c)
				if len(cp) >= 16 {
					binary.BigEndian.PutUint32(cp[12:16], forcedID)
					if _, exists := trexByNewID[forcedID]; !exists {
						trexByNewID[forcedID] = cp
					}
				}
			case "mehd":
				if !mehdAdded {
					mehdAdded = true
					nonTrexMvex = append(nonTrexMvex, cpForNonTrex(c, durationMs > 0, durationMs, mvhdTS))
				}
			default:
				nonTrexMvex = appendUniqueRaw(nonTrexMvex, copyRaw(c))
			}
		}
		return nil
	}

	for _, c := range vCh {
		switch c.Type {
		case "trak":
			p, err := rewriteTrak(c, 1, mvhdTS, mvhdTS, durationMs, hasMvex, seeked)
			if err != nil {
				return nil, err
			}
			vTraks = append(vTraks, p)
		case "mvhd":
			// Handled in pre-scan.
		case "mvex":
			if err := collectMvex(c, 1); err != nil {
				return nil, err
			}
		default:
			others = append(others, copyRaw(c))
		}
	}
	if hasAudio {
		for _, c := range aCh {
			switch c.Type {
			case "trak":
				p, err := rewriteTrak(c, 2, aMvhdTS, mvhdTS, durationMs, hasMvex, seeked)
				if err != nil {
					return nil, err
				}
				aTraks = append(aTraks, p)
			case "mvex":
				if err := collectMvex(c, 2); err != nil {
					return nil, err
				}
			}
		}
	}

	mvhdOut := buildMVHD(mvhdRaw, mvhdTS, durationMs)
	parts := [][]byte{mvhdOut}
	parts = append(parts, vTraks...)
	parts = append(parts, aTraks...)
	var mvexParts [][]byte
	// Deterministic order: mehd (if any/synthesized), track 1 trex, track 2 trex, then any others.
	if !mehdAdded && hasMvex && durationMs > 0 {
		mvexParts = append(mvexParts, buildMEHD(durationMs, mvhdTS))
		mehdAdded = true
	}
	if t, ok := trexByNewID[1]; ok {
		mvexParts = append(mvexParts, t)
	}
	if t, ok := trexByNewID[2]; ok {
		mvexParts = append(mvexParts, t)
	}
	mvexParts = append(mvexParts, nonTrexMvex...)
	if len(mvexParts) > 0 {
		parts = append(parts, wrapBox("mvex", mvexParts...))
	}
	parts = append(parts, others...)
	moovOut := wrapBox("moov", parts...)

	vCodec := extractVideoSampleEntryType(vMoovBox)
	outFTYP := normalizeFTYPForCodec(vFTYP, vCodec)
	out := make([]byte, 0, len(outFTYP)+len(moovOut))
	out = append(out, outFTYP...)
	out = append(out, moovOut...)
	return out, nil
}

func min64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

func appendUniqueRaw(list [][]byte, b []byte) [][]byte {
	for _, x := range list {
		if string(x) == string(b) {
			return list
		}
	}
	return append(list, b)
}

func cpForNonTrex(c Box, patchDuration bool, durationMs int64, timescale uint32) []byte {
	cp := copyRaw(c)
	if c.Type == "mehd" && patchDuration {
		p := cp[8:]
		durUnits := uint64(durationMs) * uint64(timescale) / 1000
		if len(p) >= 12 && p[0] == 1 {
			binary.BigEndian.PutUint64(p[4:12], durUnits)
		} else if len(p) >= 8 && p[0] == 0 {
			binary.BigEndian.PutUint32(p[4:8], uint32(min64(durUnits, 0xFFFFFFFF)))
		}
	}
	return cp
}

func buildMEHD(durationMs int64, timescale uint32) []byte {
	durUnits := uint64(durationMs) * uint64(timescale) / 1000
	if durUnits > 0xFFFFFFFF {
		p := make([]byte, 12)
		p[0] = 1
		binary.BigEndian.PutUint64(p[4:12], durUnits)
		return wrapBox("mehd", p)
	}
	p := make([]byte, 8)
	p[0] = 0
	binary.BigEndian.PutUint32(p[4:8], uint32(durUnits))
	return wrapBox("mehd", p)
}

func rescaleDuration(v uint64, dstTS, srcTS uint32) uint64 {
	if v == 0 || srcTS == 0 || dstTS == 0 || dstTS == srcTS {
		return v
	}
	// Avoid uint64 overflow when v is large by splitting quotient + remainder.
	q := v / uint64(srcTS)
	r := v % uint64(srcTS)
	return q*uint64(dstTS) + (r*uint64(dstTS))/uint64(srcTS)
}

func buildDefaultFTYP() []byte {
	payload := make([]byte, 16)
	copy(payload[0:4], "iso6")
	binary.BigEndian.PutUint32(payload[4:8], 1)
	copy(payload[8:12], "iso6")
	copy(payload[12:16], "mp41")
	return wrapBox("ftyp", payload)
}

// parseMVHDTimescale extracts the movie timescale from an mvhd box (raw includes 8-byte header).
func parseMVHDTimescale(raw []byte) uint32 {
	if len(raw) < 8+20 {
		return 0
	}
	p := raw[8:]
	if p[0] == 1 {
		if len(p) < 24 {
			return 0
		}
		return binary.BigEndian.Uint32(p[20:24])
	}
	return binary.BigEndian.Uint32(p[12:16])
}

func buildMVHD(raw []byte, timescale uint32, durationMs int64) []byte {
	durUnits := uint64(durationMs) * uint64(timescale) / 1000
	if len(raw) > 16 {
		cp := copyRaw(Box{Raw: raw, Header: 8})
		p := cp[8:]
		if p[0] == 1 && len(p) >= 32 {
			if durationMs > 0 {
				binary.BigEndian.PutUint64(p[24:32], durUnits)
			}
		} else if len(p) >= 20 {
			if durationMs > 0 {
				binary.BigEndian.PutUint32(p[16:20], uint32(min64(durUnits, 0xFFFFFFFF)))
			}
		}
		if len(p) >= 4 {
			binary.BigEndian.PutUint32(p[len(p)-4:], 3) // next_track_ID
		}
		return cp
	}
	p := make([]byte, 100)
	p[0] = 0
	binary.BigEndian.PutUint32(p[12:16], timescale)
	binary.BigEndian.PutUint32(p[16:20], uint32(min64(durUnits, 0xFFFFFFFF)))
	binary.BigEndian.PutUint32(p[20:24], 0x00010000) // rate 1.0
	binary.BigEndian.PutUint16(p[24:26], 0x0100)     // volume 1.0
	mat := []uint32{0x00010000, 0, 0, 0, 0x00010000, 0, 0, 0, 0x40000000}
	for i, m := range mat {
		binary.BigEndian.PutUint32(p[36+i*4:40+i*4], m)
	}
	binary.BigEndian.PutUint32(p[96:100], 3)
	return wrapBox("mvhd", p)
}

func rewriteTrak(trak Box, newID uint32, srcMvhdTS, outMvhdTS uint32, durationMs int64, fragmented, seeked bool) ([]byte, error) {
	ch, err := trak.Children()
	if err != nil {
		return nil, err
	}
	var durUnits uint64
	if durationMs > 0 && outMvhdTS > 0 {
		durUnits = uint64(durationMs) * uint64(outMvhdTS) / 1000
	}
	var parts [][]byte
	for _, c := range ch {
		switch c.Type {
		case "tkhd":
			cp := copyRaw(c)
			p := cp[8:]
			if len(p) >= 36 && p[0] == 1 {
				binary.BigEndian.PutUint32(p[20:24], newID)
				if durationMs > 0 {
					binary.BigEndian.PutUint64(p[28:36], durUnits)
				} else if srcMvhdTS > 0 && srcMvhdTS != outMvhdTS {
					oldDur := binary.BigEndian.Uint64(p[28:36])
					binary.BigEndian.PutUint64(p[28:36], rescaleDuration(oldDur, outMvhdTS, srcMvhdTS))
				}
			} else if len(p) >= 24 && p[0] == 0 {
				binary.BigEndian.PutUint32(p[12:16], newID)
				if durationMs > 0 {
					binary.BigEndian.PutUint32(p[20:24], uint32(min64(durUnits, 0xFFFFFFFF)))
				} else if srcMvhdTS > 0 && srcMvhdTS != outMvhdTS {
					oldDur := uint64(binary.BigEndian.Uint32(p[20:24]))
					binary.BigEndian.PutUint32(p[20:24], uint32(min64(rescaleDuration(oldDur, outMvhdTS, srcMvhdTS), 0xFFFFFFFF)))
				}
			} else if len(p) >= 16 && p[0] == 0 {
				binary.BigEndian.PutUint32(p[12:16], newID)
			} else {
				return nil, errors.New("mp4: short tkhd")
			}
			parts = append(parts, cp)
		case "edts":
			if seeked {
				// After sidx seek + tfdt rebase to 0, original start-of-movie edit lists no longer apply.
				continue
			}
			if fragmented {
				parts = append(parts, normalizeEDTS(c, srcMvhdTS, outMvhdTS))
			} else {
				parts = append(parts, copyRaw(c))
			}
		case "mdia":
			if fragmented {
				parts = append(parts, rewriteMDIAZeroDuration(c))
			} else {
				parts = append(parts, copyRaw(c))
			}
		default:
			parts = append(parts, copyRaw(c))
		}
	}
	return wrapBox("trak", parts...), nil
}

// normalizeEDTS normalizes elst boxes for fragmented MP4 per ISO/IEC 14496-12 §8.6.6:
// - The final non-empty edit entry (media_time >= 0) must use segment_duration = 0 ("spans
//   all fragments"). Leaving a non-zero YouTube segment_duration causes Windows Media Foundation
//   to emit 0 video frames (EOF immediately) whenever mfra is absent or truncated, leaving audio only.
// - Any preceding non-zero segment_duration (e.g. empty edit with media_time == -1) is rescaled
//   from srcMvhdTS to outMvhdTS so cross-timescale audio/video tracks stay aligned.
func normalizeEDTS(edts Box, srcMvhdTS, outMvhdTS uint32) []byte {
	ch, err := edts.Children()
	if err != nil {
		return copyRaw(edts)
	}
	var parts [][]byte
	for _, c := range ch {
		if c.Type != "elst" {
			parts = append(parts, copyRaw(c))
			continue
		}
		cp := copyRaw(c)
		p := cp[c.Header:]
		if len(p) < 8 {
			parts = append(parts, cp)
			continue
		}
		ver := p[0]
		count := int(binary.BigEndian.Uint32(p[4:8]))
		if ver == 1 {
			if len(p) < 8+count*20 {
				parts = append(parts, cp)
				continue
			}
			for i := 0; i < count; i++ {
				off := 8 + i*20
				segDur := binary.BigEndian.Uint64(p[off : off+8])
				mediaTime := int64(binary.BigEndian.Uint64(p[off+8 : off+16]))
				if i == count-1 && mediaTime >= 0 {
					binary.BigEndian.PutUint64(p[off:off+8], 0)
				} else if segDur > 0 && srcMvhdTS > 0 && srcMvhdTS != outMvhdTS {
					binary.BigEndian.PutUint64(p[off:off+8], rescaleDuration(segDur, outMvhdTS, srcMvhdTS))
				}
			}
		} else {
			if len(p) < 8+count*12 {
				parts = append(parts, cp)
				continue
			}
			for i := 0; i < count; i++ {
				off := 8 + i*12
				segDur := uint64(binary.BigEndian.Uint32(p[off : off+4]))
				mediaTime := int32(binary.BigEndian.Uint32(p[off+4 : off+8]))
				if i == count-1 && mediaTime >= 0 {
					binary.BigEndian.PutUint32(p[off:off+4], 0)
				} else if segDur > 0 && srcMvhdTS > 0 && srcMvhdTS != outMvhdTS {
					binary.BigEndian.PutUint32(p[off:off+4], uint32(min64(rescaleDuration(segDur, outMvhdTS, srcMvhdTS), 0xFFFFFFFF)))
				}
			}
		}
		parts = append(parts, cp)
	}
	return wrapBox("edts", parts...)
}

// rewriteMDIAZeroDuration zeros mdhd.duration in fragmented MP4 tracks per ISO/IEC 14496-12 §8.8.1
// (samples live in moof fragments rather than moov stbl; leaving stale non-zero mdhd durations can
// confuse duration estimation after seeking or remuxing).
func rewriteMDIAZeroDuration(mdia Box) []byte {
	ch, err := mdia.Children()
	if err != nil {
		return copyRaw(mdia)
	}
	var parts [][]byte
	for _, c := range ch {
		if c.Type == "mdhd" {
			cp := copyRaw(c)
			p := cp[c.Header:]
			if len(p) >= 32 && p[0] == 1 {
				binary.BigEndian.PutUint64(p[24:32], 0)
			} else if len(p) >= 20 && p[0] == 0 {
				binary.BigEndian.PutUint32(p[16:20], 0)
			}
			parts = append(parts, cp)
		} else {
			parts = append(parts, copyRaw(c))
		}
	}
	return wrapBox("mdia", parts...)
}

// extractVideoSampleEntryType inspects moov -> trak -> mdia -> minf -> stbl -> stsd to return
// the first video sample entry fourcc (e.g. "avc1", "av01", "vp09", "hvc1", "hev1").
func extractVideoSampleEntryType(moov Box) string {
	trak, ok, err := findChild(moov, "trak")
	if err != nil || !ok {
		return ""
	}
	mdia, ok, err := findChild(trak, "mdia")
	if err != nil || !ok {
		return ""
	}
	minf, ok, err := findChild(mdia, "minf")
	if err != nil || !ok {
		return ""
	}
	stbl, ok, err := findChild(minf, "stbl")
	if err != nil || !ok {
		return ""
	}
	stsd, ok, err := findChild(stbl, "stsd")
	if err != nil || !ok {
		return ""
	}
	p := stsd.Payload()
	if len(p) < 16 {
		return ""
	}
	entries, err := ParseBoxes(p[8:])
	if err != nil || len(entries) == 0 {
		return ""
	}
	return entries[0].Type
}

func trackTimescale(moov Box) (uint32, error) {
	trak, ok, err := findChild(moov, "trak")
	if err != nil || !ok {
		return 0, errors.New("mp4: moov missing trak")
	}
	mdia, ok, err := findChild(trak, "mdia")
	if err != nil || !ok {
		return 0, errors.New("mp4: trak missing mdia")
	}
	mdhd, ok, err := findChild(mdia, "mdhd")
	if err != nil || !ok {
		return 0, errors.New("mp4: mdia missing mdhd")
	}
	p := mdhd.Payload()
	if len(p) < 16 {
		return 0, errors.New("mp4: short mdhd")
	}
	if p[0] == 1 {
		if len(p) < 24 {
			return 0, errors.New("mp4: short mdhd v1")
		}
		return binary.BigEndian.Uint32(p[20:24]), nil
	}
	return binary.BigEndian.Uint32(p[12:16]), nil
}

// isBoxType compares a 4-byte box type with a 4-char literal without allocating a string.
// boxName converts a box type to a string. Marked noinline so hot-path callers keep
// their boxHead values on the stack (passing typ[:] to fmt.Errorf would force an escape).
//
//go:noinline
func boxName(t [4]byte) string {
	return string(t[:])
}

func isBoxType(t [4]byte, s string) bool {
	return t[0] == s[0] && t[1] == s[1] && t[2] == s[2] && t[3] == s[3]
}

// boxHeader decodes an MP4 box header from the front of b.
// It returns the 4-byte type, header length (8 or 16) and total box size.
func boxHeader(b []byte) (typ [4]byte, hdr, size int, ok bool) {
	if len(b) < 8 {
		return typ, 0, 0, false
	}
	copy(typ[:], b[4:8])
	sz := uint64(binary.BigEndian.Uint32(b[0:4]))
	hdr = 8
	if sz == 1 {
		if len(b) < 16 {
			return typ, 0, 0, false
		}
		sz = binary.BigEndian.Uint64(b[8:16])
		hdr = 16
	} else if sz == 0 {
		sz = uint64(len(b))
	}
	if sz < uint64(hdr) || sz > uint64(len(b)) {
		return typ, 0, 0, false
	}
	return typ, hdr, int(sz), true
}

func patchFragmentHeadInto(dst, head []byte, trackID uint32, seq uint32, dtsShift uint64) ([]byte, error) {
	pos := 0
	patched := false
	for pos < len(head) {
		typ, _, size, ok := boxHeader(head[pos:])
		if !ok {
			return dst, fmt.Errorf("mp4: invalid box in fragment head at %d", pos)
		}
		raw := head[pos : pos+size]
		pos += size
		if isBoxType(typ, "moof") {
			var err error
			dst, err = patchMoofInto(dst, raw, trackID, seq, dtsShift)
			if err != nil {
				return dst, err
			}
			patched = true
		} else {
			dst = append(dst, raw...)
		}
	}
	if !patched {
		return dst, errors.New("mp4: fragment head has no moof")
	}
	return dst, nil
}

// patchMoofInto appends moof with mfhd.sequence_number=seq and normalized traf children to dst.
func patchMoofInto(dst, raw []byte, trackID uint32, seq uint32, dtsShift uint64) ([]byte, error) {
	_, hdr, size, ok := boxHeader(raw)
	if !ok {
		return dst, errors.New("mp4: invalid moof")
	}
	start := len(dst)
	dst = append(dst, 0, 0, 0, 0, 'm', 'o', 'o', 'f')
	body := raw[hdr:size]
	pos := 0
	for pos < len(body) {
		typ, chdr, csize, ok := boxHeader(body[pos:])
		if !ok {
			return dst, fmt.Errorf("mp4: invalid moof child at %d", pos)
		}
		child := body[pos : pos+csize]
		pos += csize
		switch {
		case isBoxType(typ, "mfhd"):
			if csize < chdr+8 {
				return dst, errors.New("mp4: short mfhd")
			}
			off := len(dst)
			dst = append(dst, child...)
			binary.BigEndian.PutUint32(dst[off+chdr+4:off+chdr+8], seq)
		case isBoxType(typ, "traf"):
			var err error
			dst, err = patchTrafInto(dst, child, trackID, dtsShift)
			if err != nil {
				return dst, err
			}
		default:
			dst = append(dst, child...)
		}
	}
	binary.BigEndian.PutUint32(dst[start:start+4], uint32(len(dst)-start))
	return dst, nil
}

// patchTrafInto appends traf with tfhd.track_ID=trackID and base-data-offset normalized to
// default-base-is-moof, adjusting trun.data_offset when the 8-byte base_data_offset is dropped.
func patchTrafInto(dst, raw []byte, trackID uint32, dtsShift uint64) ([]byte, error) {
	_, hdr, size, ok := boxHeader(raw)
	if !ok {
		return dst, errors.New("mp4: invalid traf")
	}
	body := raw[hdr:size]
	delta := 0
	pos := 0
	for pos < len(body) {
		typ, chdr, csize, ok := boxHeader(body[pos:])
		if !ok {
			return dst, fmt.Errorf("mp4: invalid traf child at %d", pos)
		}
		if isBoxType(typ, "tfhd") {
			p := body[pos+chdr : pos+csize]
			if len(p) < 8 {
				return dst, errors.New("mp4: short tfhd")
			}
			flags := uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
			if flags&0x000001 != 0 {
				if len(p) < 16 {
					return dst, errors.New("mp4: short tfhd with base-data-offset")
				}
				delta = -8
			}
			break
		}
		pos += csize
	}

	start := len(dst)
	dst = append(dst, 0, 0, 0, 0, 't', 'r', 'a', 'f')
	pos = 0
	for pos < len(body) {
		typ, chdr, csize, ok := boxHeader(body[pos:])
		if !ok {
			return dst, fmt.Errorf("mp4: invalid traf child at %d", pos)
		}
		child := body[pos : pos+csize]
		pos += csize
		switch {
		case isBoxType(typ, "tfhd"):
			p := child[chdr:]
			flags := uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
			newFlags := (flags &^ 0x000001) | 0x020000
			boxStart := len(dst)
			dst = append(dst, 0, 0, 0, 0, 't', 'f', 'h', 'd')
			dst = append(dst, p[:8]...)
			if flags&0x000001 != 0 {
				dst = append(dst, p[16:]...)
			} else {
				dst = append(dst, p[8:]...)
			}
			np := dst[boxStart+8:]
			binary.BigEndian.PutUint32(np[4:8], trackID)
			np[1] = byte(newFlags >> 16)
			np[2] = byte(newFlags >> 8)
			np[3] = byte(newFlags)
			binary.BigEndian.PutUint32(dst[boxStart:boxStart+4], uint32(len(dst)-boxStart))
		case isBoxType(typ, "trun"):
			boxStart := len(dst)
			dst = append(dst, child...)
			p := dst[boxStart+chdr:]
			if delta != 0 && len(p) >= 12 {
				flags := uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
				if flags&0x000001 != 0 {
					off := int32(binary.BigEndian.Uint32(p[8:12])) + int32(delta)
					binary.BigEndian.PutUint32(p[8:12], uint32(off))
				}
			}
		default:
			dst = append(dst, child...)
		}
	}
	if dtsShift > 0 {
		rebaseTFDTInto(dst[start+8:], dtsShift)
	}
	binary.BigEndian.PutUint32(dst[start:start+4], uint32(len(dst)-start))
	return dst, nil
}

// fragmentTimingBytes computes fragment pts (seconds), exact start DTS ticks, and next DTS
// directly over raw moof bytes without allocating Box slices.
func fragmentTimingBytes(moofRaw []byte, timescale uint32, fallbackDTS uint64) (ptsSec float64, startDTS uint64, nextDTS uint64) {
	startDTS = fallbackDTS
	ptsSec = float64(fallbackDTS) / float64(timescale)
	nextDTS = fallbackDTS
	_, hdr, size, ok := boxHeader(moofRaw)
	if !ok {
		return
	}
	var durUnits uint64
	hasTfdt := false
	var dtsVal uint64

	body := moofRaw[hdr:size]
	pos := 0
	for pos < len(body) {
		typ, chdr, csize, ok := boxHeader(body[pos:])
		if !ok {
			break
		}
		tbody := body[pos+chdr : pos+csize]
		pos += csize
		if !isBoxType(typ, "traf") {
			continue
		}
		var defaultDur uint32
		tpos := 0
		for tpos < len(tbody) {
			ttyp, thdr, tsize, ok := boxHeader(tbody[tpos:])
			if !ok {
				break
			}
			tp := tbody[tpos+thdr : tpos+tsize]
			tpos += tsize
			switch {
			case isBoxType(ttyp, "tfhd"):
				if len(tp) >= 8 {
					flags := uint32(tp[1])<<16 | uint32(tp[2])<<8 | uint32(tp[3])
					off := 8
					if flags&0x000001 != 0 {
						off += 8
					}
					if flags&0x000002 != 0 {
						off += 4
					}
					if flags&0x000008 != 0 && len(tp) >= off+4 {
						defaultDur = binary.BigEndian.Uint32(tp[off : off+4])
					}
				}
			case isBoxType(ttyp, "tfdt"):
				if len(tp) >= 8 {
					hasTfdt = true
					if tp[0] == 1 && len(tp) >= 12 {
						dtsVal = binary.BigEndian.Uint64(tp[4:12])
					} else {
						dtsVal = uint64(binary.BigEndian.Uint32(tp[4:8]))
					}
				}
			case isBoxType(ttyp, "trun"):
				if len(tp) < 8 {
					continue
				}
				flags := uint32(tp[1])<<16 | uint32(tp[2])<<8 | uint32(tp[3])
				count := binary.BigEndian.Uint32(tp[4:8])
				if flags&0x000100 != 0 {
					off := 8
					if flags&0x000001 != 0 {
						off += 4
					}
					if flags&0x000004 != 0 {
						off += 4
					}
					stride := 4
					if flags&0x000200 != 0 {
						stride += 4
					}
					if flags&0x000400 != 0 {
						stride += 4
					}
					if flags&0x000800 != 0 {
						stride += 4
					}
					var sum uint64
					okSum := true
					for i := uint32(0); i < count; i++ {
						if off+4 > len(tp) {
							okSum = false
							break
						}
						sum += uint64(binary.BigEndian.Uint32(tp[off : off+4]))
						off += stride
					}
					if okSum {
						durUnits += sum
						continue
					}
				}
				durUnits += uint64(count) * uint64(defaultDur)
			}
		}
	}
	if hasTfdt {
		startDTS = dtsVal
		ptsSec = float64(dtsVal) / float64(timescale)
		nextDTS = dtsVal + durUnits
	} else {
		startDTS = fallbackDTS
		nextDTS = fallbackDTS + durUnits
	}
	return
}

// --- Live streaming muxer ---

type Source struct {
	URL    string
	Header http.Header
}

type MuxOptions struct {
	Client     *http.Client
	Video      Source
	Audio      *Source // nil = video-only stream (rewritten cleanly)
	DurationMs int64
	StartSec   float64 // optional seek target using upstream DASH sidx box
}

type fragment struct {
	rawHead    []byte
	mdatHdr    []byte
	payloadLen int64
	ptsSec     float64
	dts        uint64
	ack        chan struct{}
}

type initMsg struct {
	ftyp      []byte
	moov      []byte
	actualPTS float64
	err       error
}

// logicalStream counts exact bytes consumed logically (wrapping a shared bufio.Reader).
// All header reads AND mdat payload copies MUST go through this struct.
type logicalStream struct {
	r   *bufio.Reader
	off int64
}

func (c *logicalStream) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.off += int64(n)
	return n, err
}

type trackStream struct {
	trackID   uint32
	timescale uint32
	nextDTS   uint64
	dtsShift  uint64
	ls        *logicalStream
	initCh    chan initMsg
	fragCh    chan *fragment
	cancel    context.CancelFunc

	// Per-track reusable buffers. At most one fragment is in flight at a time:
	// the track goroutine blocks on frag.ack before reading the next fragment,
	// so reusing these after ack is race-free and eliminates per-fragment churn.
	hdrBuf  [16]byte
	skipBuf [4096]byte
	moofBuf []byte
	frag    fragment
	ackCh   chan struct{}
}

func startTrack(parentCtx context.Context, client *http.Client, src Source, trackID uint32, seekSec float64) *trackStream {
	ctx, cancel := context.WithCancel(parentCtx)
	tr := &trackStream{
		trackID: trackID,
		initCh:  make(chan initMsg, 1),
		fragCh:  make(chan *fragment, 1),
		cancel:  cancel,
		ackCh:   make(chan struct{}, 1),
	}
	tr.frag.ack = tr.ackCh
	go tr.run(ctx, client, src, seekSec)
	return tr
}

type boxHead struct {
	typ       [4]byte
	hdrBytes  []byte
	payloadLn uint64
	knownLen  bool
}

// readBoxHead reads one box header into hdrBuf (must be >=16 bytes) without allocating.
func readBoxHead(ts *logicalStream, totalBytes int64, hdrBuf []byte) (boxHead, error) {
	startOff := ts.off
	h8 := hdrBuf[:8]
	if _, err := io.ReadFull(ts, h8); err != nil {
		return boxHead{}, err
	}
	sz := uint64(binary.BigEndian.Uint32(h8[0:4]))
	var typ [4]byte
	copy(typ[:], h8[4:8])
	hdr := h8
	if sz == 1 {
		h16 := hdrBuf[:16]
		if _, err := io.ReadFull(ts, h16[8:16]); err != nil {
			return boxHead{}, err
		}
		sz = binary.BigEndian.Uint64(h16[8:16])
		hdr = h16
	} else if sz == 0 {
		if totalBytes > startOff {
			sz = uint64(totalBytes - startOff)
		} else {
			return boxHead{typ: typ, hdrBytes: hdr, knownLen: false}, nil
		}
	}
	if sz < uint64(len(hdr)) {
		return boxHead{}, fmt.Errorf("mp4: box %s invalid size %d", boxName(typ), sz)
	}
	return boxHead{typ: typ, hdrBytes: hdr, payloadLn: sz - uint64(len(hdr)), knownLen: true}, nil
}

func (tr *trackStream) run(ctx context.Context, client *http.Client, src Source, seekSec float64) {
	defer close(tr.fragCh)
	defer tr.cancel()

	rr, totalBytes, err := OpenRangeReader(ctx, client, src.URL, src.Header, 0)
	if err != nil {
		tr.initCh <- initMsg{err: err}
		return
	}
	defer func() {
		if rr != nil {
			_ = rr.Close()
		}
	}()

	ts := &logicalStream{r: bufio.NewReaderSize(rr, 64*1024)}
	tr.ls = ts

	// Phase 1: collect ftyp + moov; skip sidx/free before moov.
	var ftypRaw, moovRaw []byte
	preBytes := uint64(0)
	for moovRaw == nil {
		bh, err := readBoxHead(ts, totalBytes, tr.hdrBuf[:])
		if err != nil {
			tr.initCh <- initMsg{err: fmt.Errorf("mp4: reading init boxes: %w", err)}
			return
		}
		if !bh.knownLen {
			tr.initCh <- initMsg{err: fmt.Errorf("mp4: box %s with size 0 before moov", boxName(bh.typ))}
			return
		}
		switch {
		case isBoxType(bh.typ, "ftyp"):
			if bh.payloadLn > 1<<20 {
				tr.initCh <- initMsg{err: errors.New("mp4: oversized ftyp")}
				return
			}
			body := make([]byte, bh.payloadLn)
			if _, err := io.ReadFull(ts, body); err != nil {
				tr.initCh <- initMsg{err: err}
				return
			}
			ftypRaw = append(append([]byte(nil), bh.hdrBytes...), body...)
		case isBoxType(bh.typ, "moov"):
			if bh.payloadLn > 32<<20 {
				tr.initCh <- initMsg{err: errors.New("mp4: oversized moov")}
				return
			}
			body := make([]byte, bh.payloadLn)
			if _, err := io.ReadFull(ts, body); err != nil {
				tr.initCh <- initMsg{err: err}
				return
			}
			moovRaw = append(append([]byte(nil), bh.hdrBytes...), body...)
		case isBoxType(bh.typ, "moof") || isBoxType(bh.typ, "mdat"):
			tr.initCh <- initMsg{err: fmt.Errorf("mp4: found %s before moov", boxName(bh.typ))}
			return
		default:
			preBytes += bh.payloadLn
			if preBytes > 16<<20 {
				tr.initCh <- initMsg{err: errors.New("mp4: too much data before moov")}
				return
			}
			if err := tr.discardN(ts, int64(bh.payloadLn)); err != nil {
				tr.initCh <- initMsg{err: err}
				return
			}
		}
	}

	moovBox, err := mustSingleBox(moovRaw)
	if err != nil {
		tr.initCh <- initMsg{err: err}
		return
	}
	tsScale, err := trackTimescale(moovBox)
	if err != nil || tsScale == 0 {
		tsScale = 1000
	}
	tr.timescale = tsScale

	var actualPTS float64
	if seekSec > 0 {
		// Look ahead for a Segment Index ('sidx') box right after moov (skipping styp/free/skip).
		for {
			bh, err := readBoxHead(ts, totalBytes, tr.hdrBuf[:])
			if err != nil || !bh.knownLen {
				break
			}
			if isBoxType(bh.typ, "sidx") && bh.payloadLn <= 1<<20 {
				body := make([]byte, bh.payloadLn)
				if _, rerr := io.ReadFull(ts, body); rerr == nil {
					if tbl, perr := parseSIDX(body, ts.off); perr == nil {
						if seg, ok := tbl.lookup(seekSec); ok && seg.offset > 0 {
							rr2, total2, oerr := OpenRangeReaderFrom(ctx, client, src.URL, src.Header, 0, seg.offset)
							if oerr == nil {
								_ = rr.Close()
								rr = rr2
								totalBytes = total2
								ts = &logicalStream{r: bufio.NewReaderSize(rr, 64*1024), off: seg.offset}
								tr.ls = ts
								tr.nextDTS = seg.dts
								tr.dtsShift = seg.dts
								actualPTS = seg.ptsSec
							}
						}
					}
				}
				break
			}
			if isBoxType(bh.typ, "moof") || isBoxType(bh.typ, "mdat") {
				// No sidx before media data: fall back to streaming from byte 0.
				rr2, total2, oerr := OpenRangeReader(ctx, client, src.URL, src.Header, 0)
				if oerr == nil {
					_ = rr.Close()
					rr = rr2
					totalBytes = total2
					ts = &logicalStream{r: bufio.NewReaderSize(rr, 64*1024)}
					tr.ls = ts
				}
				break
			}
			if bh.payloadLn > 1<<20 || tr.discardN(ts, int64(bh.payloadLn)) != nil {
				break
			}
		}
	}
	tr.initCh <- initMsg{ftyp: ftypRaw, moov: moovRaw, actualPTS: actualPTS}

	// Phase 2: stream [moof (+small boxes)] + mdat fragments one at a time with ack handshake.
	for {
		var moofRaw []byte
		// Find next moof, skipping styp/sidx/free between segments.
		for moofRaw == nil {
			bh, err := readBoxHead(ts, totalBytes, tr.hdrBuf[:])
			if errors.Is(err, io.EOF) {
				return // clean end of stream at fragment boundary
			}
			if err != nil {
				tr.reportStreamErr(fmt.Errorf("mp4: reading fragment box: %w", err))
				return
			}
			if isBoxType(bh.typ, "moof") {
				if !bh.knownLen || bh.payloadLn+uint64(len(bh.hdrBytes)) > maxMoofBoxBytes {
					tr.reportStreamErr(fmt.Errorf("mp4: oversized moof (%d bytes)", bh.payloadLn))
					return
				}
				total := int(bh.payloadLn) + len(bh.hdrBytes)
				if cap(tr.moofBuf) < total {
					tr.moofBuf = make([]byte, total)
				} else {
					tr.moofBuf = tr.moofBuf[:total]
				}
				copy(tr.moofBuf, bh.hdrBytes)
				if _, err := io.ReadFull(ts, tr.moofBuf[len(bh.hdrBytes):]); err != nil {
					tr.reportStreamErr(fmt.Errorf("mp4: truncated moof: %w", err))
					return
				}
				moofRaw = tr.moofBuf
			} else if isBoxType(bh.typ, "mdat") {
				tr.reportStreamErr(errors.New("mp4: mdat without preceding moof"))
				return
			} else {
				if !bh.knownLen {
					tr.reportStreamErr(fmt.Errorf("mp4: unknown length box %s between fragments", boxName(bh.typ)))
					return
				}
				if err := tr.discardN(ts, int64(bh.payloadLn)); err != nil {
					tr.reportStreamErr(err)
					return
				}
			}
		}

		typ, _, msz, ok := boxHeader(moofRaw)
		if !ok || !isBoxType(typ, "moof") || msz != len(moofRaw) {
			tr.reportStreamErr(errors.New("mp4: invalid moof box"))
			return
		}
		prevDTS := tr.nextDTS
		ptsSec, rawDTS, nextDTS := fragmentTimingBytes(moofRaw, tr.timescale, prevDTS)
		tr.nextDTS = nextDTS
		fragDTS := rawDTS
		if fragDTS >= tr.dtsShift {
			fragDTS -= tr.dtsShift
		} else {
			fragDTS = 0
		}

		head := moofRaw
		for {
			bh, err := readBoxHead(ts, totalBytes, tr.hdrBuf[:])
			if err != nil {
				tr.reportStreamErr(fmt.Errorf("mp4: expected mdat after moof: %w", err))
				return
			}
			if isBoxType(bh.typ, "mdat") {
				payloadLen := int64(bh.payloadLn)
				if !bh.knownLen {
					if totalBytes > ts.off {
						payloadLen = totalBytes - ts.off
					} else {
						tr.reportStreamErr(errors.New("mp4: mdat size 0 with unknown stream length"))
						return
					}
				}
				if payloadLen < 0 || payloadLen > 1<<40 {
					tr.reportStreamErr(fmt.Errorf("mp4: implausible mdat payload length %d", payloadLen))
					return
				}
				frag := &tr.frag
				frag.rawHead = head
				frag.mdatHdr = bh.hdrBytes
				frag.payloadLen = payloadLen
				frag.ptsSec = ptsSec
				frag.dts = fragDTS
				frag.ack = tr.ackCh
				select {
				case tr.fragCh <- frag:
				case <-ctx.Done():
					return
				}
				// Muxer reads payload from ts, then signals ack; strict happens-before.
				select {
				case <-frag.ack:
				case <-ctx.Done():
					return
				}
				break
			}
			// Tiny boxes between moof and mdat stay inside head so relative offsets stay unchanged.
			if !bh.knownLen || bh.payloadLn > 64<<10 ||
				(!isBoxType(bh.typ, "free") && !isBoxType(bh.typ, "skip") && !isBoxType(bh.typ, "sidx") && !isBoxType(bh.typ, "styp")) {
				tr.reportStreamErr(fmt.Errorf("mp4: unexpected box %s after moof before mdat", boxName(bh.typ)))
				return
			}
			start := len(head)
			need := start + len(bh.hdrBytes) + int(bh.payloadLn)
			if cap(head) < need {
				nb := make([]byte, need)
				copy(nb, head)
				head = nb
			} else {
				head = head[:need]
			}
			copy(head[start:], bh.hdrBytes)
			if _, err := io.ReadFull(ts, head[start+len(bh.hdrBytes):]); err != nil {
				tr.reportStreamErr(err)
				return
			}
		}
	}
}

// discardN skips n bytes from ts using a reusable per-track scratch buffer (zero allocations).
func (tr *trackStream) discardN(ts *logicalStream, n int64) error {
	for n > 0 {
		chunk := int64(len(tr.skipBuf))
		if n < chunk {
			chunk = n
		}
		nr, err := ts.Read(tr.skipBuf[:chunk])
		n -= int64(nr)
		if err != nil {
			if errors.Is(err, io.EOF) && n == 0 {
				return nil
			}
			return err
		}
	}
	return nil
}

func (tr *trackStream) reportStreamErr(err error) {
	// Surface fatal stream error via a sentinel fragment with rawHead==nil and ptsSec encoding error?
	// Cleaner: send a fragment whose mdatHdr is nil and rawHead nil is never valid -> handle via errFrag marker.
	tr.fragCh <- &fragment{ptsSec: -1, ack: nil, payloadLen: -1, rawHead: []byte(err.Error())}
}

func (tr *trackStream) nextFrag(ctx context.Context) (*fragment, error) {
	select {
	case f, ok := <-tr.fragCh:
		if !ok {
			return nil, io.EOF
		}
		if f.payloadLen == -1 && f.ack == nil {
			return nil, errors.New(string(f.rawHead))
		}
		return f, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (tr *trackStream) nextInit(ctx context.Context) (initMsg, error) {
	select {
	case m, ok := <-tr.initCh:
		if !ok {
			return initMsg{}, errors.New("mp4: track init channel closed unexpectedly")
		}
		return m, m.err
	case <-ctx.Done():
		return initMsg{}, ctx.Err()
	}
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// MuxSession holds a pre-initialized live fMP4 muxer whose video and optional audio init
// segments (ftyp+moov, plus optional sidx seek) have already been fetched and validated.
// Separating PrepareMux from WriteTo lets HTTP handlers reject upstream 403/5xx failures with
// an error status before committing HTTP 200 download headers.
type MuxSession struct {
	ctx        context.Context
	cancel     context.CancelFunc
	vTr        *trackStream
	aTr        *trackStream
	mergedInit []byte
}

// Close cancels upstream track goroutines and releases network resources. Safe to call repeatedly.
func (m *MuxSession) Close() {
	if m == nil {
		return
	}
	if m.vTr != nil {
		m.vTr.cancel()
	}
	if m.aTr != nil {
		m.aTr.cancel()
	}
	if m.cancel != nil {
		m.cancel()
	}
}

// PrepareMux opens the video (and optional audio) upstream sources, parses their init segments,
// performs optional sidx seeking, and builds the merged ftyp+moov header.
func PrepareMux(parentCtx context.Context, opt MuxOptions) (*MuxSession, error) {
	if opt.Video.URL == "" {
		return nil, errors.New("mp4: video source URL required")
	}
	client := opt.Client
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithCancel(parentCtx)

	vTr := startTrack(ctx, client, opt.Video, 1, opt.StartSec)
	var aTr *trackStream
	if opt.Audio != nil && opt.Audio.URL != "" && opt.StartSec <= 0 {
		aTr = startTrack(ctx, client, *opt.Audio, 2, 0)
	}
	fail := func(err error) (*MuxSession, error) {
		vTr.cancel()
		if aTr != nil {
			aTr.cancel()
		}
		cancel()
		return nil, err
	}

	vInit, err := vTr.nextInit(ctx)
	if err != nil {
		return fail(fmt.Errorf("video init: %w", err))
	}
	var aMoov []byte
	if opt.Audio != nil && opt.Audio.URL != "" {
		if aTr == nil {
			aSeek := opt.StartSec
			if vInit.actualPTS > 0 {
				aSeek = vInit.actualPTS
			}
			aTr = startTrack(ctx, client, *opt.Audio, 2, aSeek)
		}
		aInit, err := aTr.nextInit(ctx)
		if err != nil {
			return fail(fmt.Errorf("audio init: %w", err))
		}
		aMoov = aInit.moov
	}

	effDurMs := opt.DurationMs
	if effDurMs > 0 && vInit.actualPTS > 0 {
		rem := effDurMs - int64(vInit.actualPTS*1000)
		if rem > 0 {
			effDurMs = rem
		} else {
			effDurMs = 0
		}
	}
	mergedInit, err := buildInitSegment(vInit.ftyp, vInit.moov, aMoov, effDurMs, vInit.actualPTS > 0)
	if err != nil {
		return fail(err)
	}
	return &MuxSession{
		ctx:        ctx,
		cancel:     cancel,
		vTr:        vTr,
		aTr:        aTr,
		mergedInit: mergedInit,
	}, nil
}

// WriteTo streams the merged init segment, interleaved moof+mdat fragments, and trailing mfra
// index to out. It always cancels the underlying upstream tracks before returning.
func (m *MuxSession) WriteTo(ctx context.Context, out io.Writer) (int64, error) {
	defer m.Close()

	bw := bufio.NewWriterSize(out, 64*1024)
	cw := &countingWriter{w: bw}
	if _, err := cw.Write(m.mergedInit); err != nil {
		return cw.n, err
	}
	if err := bw.Flush(); err != nil {
		return cw.n, err
	}

	vTr, aTr := m.vTr, m.aTr
	var curV, curA *fragment
	vDone, aDone := false, false
	if aTr == nil {
		aDone = true
	}
	seq := uint32(1)
	copyBuf := make([]byte, 32*1024)
	var headBuf []byte
	const maxMFRAEntries = 10000
	var vMFRA, aMFRA []mfraEntry
	vFrags := 0

	writeExact := func(tr *trackStream, frag *fragment) error {
		var err error
		headBuf, err = patchFragmentHeadInto(headBuf[:0], frag.rawHead, tr.trackID, seq, tr.dtsShift)
		if err != nil {
			return err
		}
		moofOff := uint64(cw.n) + uint64(moofOffsetInHead(headBuf))
		if tr.trackID == 1 && len(vMFRA) < maxMFRAEntries {
			vMFRA = append(vMFRA, mfraEntry{timeTicks: frag.dts, moofOffset: moofOff})
		} else if tr.trackID == 2 && len(aMFRA) < maxMFRAEntries {
			aMFRA = append(aMFRA, mfraEntry{timeTicks: frag.dts, moofOffset: moofOff})
		}
		if _, err := cw.Write(headBuf); err != nil {
			return err
		}
		if _, err := cw.Write(frag.mdatHdr); err != nil {
			return err
		}
		remain := frag.payloadLen
		var copied int64
		for remain > 0 {
			n := int64(len(copyBuf))
			if remain < n {
				n = remain
			}
			nr, rerr := tr.ls.Read(copyBuf[:n])
			if nr > 0 {
				if _, werr := cw.Write(copyBuf[:nr]); werr != nil {
					return werr
				}
				copied += int64(nr)
				remain -= int64(nr)
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					break
				}
				return rerr
			}
		}
		if remain != 0 {
			return fmt.Errorf("mp4: short mdat payload: got %d bytes, expected %d", copied, frag.payloadLen)
		}
		return nil
	}

	for !vDone || !aDone {
		if curV == nil && !vDone {
			f, err := vTr.nextFrag(ctx)
			if errors.Is(err, io.EOF) {
				vDone = true
			} else if err != nil {
				return cw.n, err
			} else {
				curV = f
			}
		}
		if curA == nil && !aDone {
			f, err := aTr.nextFrag(ctx)
			if errors.Is(err, io.EOF) {
				aDone = true
			} else if err != nil {
				return cw.n, err
			} else {
				curA = f
			}
		}
		if curV == nil && curA == nil {
			break
		}
		pickVideo := false
		switch {
		case curV != nil && curA == nil:
			pickVideo = true
		case curV == nil && curA != nil:
			pickVideo = false
		default:
			pickVideo = curV.ptsSec <= curA.ptsSec
		}
		if pickVideo {
			if err := writeExact(vTr, curV); err != nil {
				return cw.n, err
			}
			vFrags++
			curV.ack <- struct{}{}
			curV = nil
		} else {
			if err := writeExact(aTr, curA); err != nil {
				return cw.n, err
			}
			curA.ack <- struct{}{}
			curA = nil
		}
		seq++
		if err := bw.Flush(); err != nil {
			return cw.n, err
		}
	}
	if vFrags == 0 {
		return cw.n, errors.New("mp4: video track ended with zero media fragments")
	}
	if mfra := buildMFRA(vMFRA, aMFRA); len(mfra) > 0 {
		if _, err := cw.Write(mfra); err != nil {
			return cw.n, err
		}
	}
	if err := bw.Flush(); err != nil {
		return cw.n, err
	}
	return cw.n, nil
}

// Mux streams one or two fragmented MP4 inputs into a single combined fragmented MP4 output.
// Memory usage is independent of video size (only moof headers + 96KB stream buffers).
func Mux(ctx context.Context, opt MuxOptions, out io.Writer) (int64, error) {
	sess, err := PrepareMux(ctx, opt)
	if err != nil {
		return 0, err
	}
	defer sess.Close()
	return sess.WriteTo(ctx, out)
}
