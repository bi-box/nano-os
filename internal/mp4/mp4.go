package mp4

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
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
// Video becomes track_ID 1, audio becomes track_ID 2; mvhd/mehd durations are patched if durationMs > 0.
func BuildInitSegment(vFTYP, vMoov, aMoov []byte, durationMs int64) ([]byte, error) {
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

	timescale, err := trackTimescale(vMoovBox)
	if err != nil || timescale == 0 {
		timescale = 1000
	}

	// Collect traks and mvex trex boxes per role.
	var vTraks, aTraks, others [][]byte
	trexByNewID := map[uint32][]byte{}
	var nonTrexMvex [][]byte
	var mvhdRaw []byte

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
					nonTrexMvex = append(nonTrexMvex, cpForNonTrex(c, durationMs > 0, durationMs, timescale))
				}
			default:
				nonTrexMvex = appendUniqueRaw(nonTrexMvex, copyRaw(c))
			}
		}
		return nil
	}

	vCh, err := vMoovBox.Children()
	if err != nil {
		return nil, err
	}
	for _, c := range vCh {
		switch c.Type {
		case "trak":
			p, err := rewriteTrakTrackID(c, 1)
			if err != nil {
				return nil, err
			}
			vTraks = append(vTraks, p)
		case "mvhd":
			mvhdRaw = copyRaw(c)
		case "mvex":
			if err := collectMvex(c, 1); err != nil {
				return nil, err
			}
		default:
			others = append(others, copyRaw(c))
		}
	}
	if hasAudio {
		aCh, err := aMoovBox.Children()
		if err != nil {
			return nil, err
		}
		for _, c := range aCh {
			switch c.Type {
			case "trak":
				p, err := rewriteTrakTrackID(c, 2)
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

	mvhdOut := buildMVHD(mvhdRaw, timescale, durationMs)
	parts := [][]byte{mvhdOut}
	parts = append(parts, vTraks...)
	parts = append(parts, aTraks...)
	var mvexParts [][]byte
	// Deterministic order: track 1 trex, track 2 trex, then any others.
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

	if len(vFTYP) == 0 {
		vFTYP = buildDefaultFTYP()
	}
	out := make([]byte, 0, len(vFTYP)+len(moovOut))
	out = append(out, vFTYP...)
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
		if len(p) >= 8 && p[0] == 1 {
			binary.BigEndian.PutUint64(p[4:12], durUnits)
		} else if len(p) >= 8 {
			binary.BigEndian.PutUint32(p[4:8], uint32(min64(durUnits, 0xFFFFFFFF)))
		}
	}
	return cp
}

func buildDefaultFTYP() []byte {
	payload := make([]byte, 16)
	copy(payload[0:4], "iso6")
	binary.BigEndian.PutUint32(payload[4:8], 1)
	copy(payload[8:12], "iso6")
	copy(payload[12:16], "mp41")
	return wrapBox("ftyp", payload)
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

func rewriteTrakTrackID(trak Box, newID uint32) ([]byte, error) {
	ch, err := trak.Children()
	if err != nil {
		return nil, err
	}
	var parts [][]byte
	for _, c := range ch {
		if c.Type == "tkhd" {
			cp := copyRaw(c)
			p := cp[8:]
			if p[0] == 1 && len(p) >= 24 {
				binary.BigEndian.PutUint32(p[20:24], newID)
			} else if len(p) >= 16 {
				binary.BigEndian.PutUint32(p[12:16], newID)
			} else {
				return nil, errors.New("mp4: short tkhd")
			}
			parts = append(parts, cp)
		} else {
			parts = append(parts, copyRaw(c))
		}
	}
	return wrapBox("trak", parts...), nil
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

// patchMoof rewrites mfhd sequence_number and tfhd track_ID, and normalizes base-data-offset
// to default-base-is-moof so trun data-offset remains exact regardless of fragment placement.
func patchMoof(moof Box, trackID uint32, seq uint32) ([]byte, error) {
	ch, err := moof.Children()
	if err != nil {
		return nil, err
	}
	var parts [][]byte
	for _, c := range ch {
		switch c.Type {
		case "mfhd":
			cp := copyRaw(c)
			if len(cp) < 16 {
				return nil, errors.New("mp4: short mfhd")
			}
			binary.BigEndian.PutUint32(cp[12:16], seq)
			parts = append(parts, cp)
		case "traf":
			p, err := patchTraf(c, trackID)
			if err != nil {
				return nil, err
			}
			parts = append(parts, p)
		default:
			parts = append(parts, copyRaw(c))
		}
	}
	return wrapBox("moof", parts...), nil
}

func patchTraf(traf Box, trackID uint32) ([]byte, error) {
	ch, err := traf.Children()
	if err != nil {
		return nil, err
	}
	delta := 0
	for _, c := range ch {
		if c.Type == "tfhd" {
			p := c.Payload()
			if len(p) < 8 {
				return nil, errors.New("mp4: short tfhd")
			}
			flags := uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
			if flags&0x000001 != 0 {
				if len(p) < 12 {
					return nil, errors.New("mp4: short tfhd with base-data-offset")
				}
				delta = -4
			}
			break
		}
	}

	var parts [][]byte
	for _, c := range ch {
		switch c.Type {
		case "tfhd":
			p := c.Payload()
			flags := uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
			newFlags := (flags &^ 0x000001) | 0x020000
			var np []byte
			if flags&0x000001 != 0 {
				np = make([]byte, 0, len(p)-4)
				np = append(np, p[:8]...)
				np = append(np, p[12:]...)
			} else {
				np = append(np, p...)
			}
			binary.BigEndian.PutUint32(np[4:8], trackID)
			np[1] = byte(newFlags >> 16)
			np[2] = byte(newFlags >> 8)
			np[3] = byte(newFlags)
			parts = append(parts, wrapBox("tfhd", np))
		case "trun":
			cp := copyRaw(c)
			p := cp[8:]
			if delta != 0 && len(p) >= 12 {
				flags := uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
				if flags&0x000001 != 0 {
					off := int32(binary.BigEndian.Uint32(p[8:12])) + int32(delta)
					binary.BigEndian.PutUint32(p[8:12], uint32(off))
				}
			}
			parts = append(parts, cp)
		default:
			parts = append(parts, copyRaw(c))
		}
	}
	return wrapBox("traf", parts...), nil
}

func patchFragmentHead(head []byte, trackID uint32, seq uint32) ([]byte, error) {
	boxes, err := ParseBoxes(head)
	if err != nil {
		return nil, err
	}
	var out []byte
	patched := false
	for _, b := range boxes {
		if b.Type == "moof" {
			p, err := patchMoof(b, trackID, seq)
			if err != nil {
				return nil, err
			}
			out = append(out, p...)
			patched = true
		} else {
			out = append(out, b.Raw...)
		}
	}
	if !patched {
		return nil, errors.New("mp4: fragment head has no moof")
	}
	return out, nil
}

func fragmentTiming(moof Box, timescale uint32, fallbackDTS uint64) (ptsSec float64, nextDTS uint64) {
	ptsSec = float64(fallbackDTS) / float64(timescale)
	nextDTS = fallbackDTS
	var durUnits uint64
	hasTfdt := false
	var dtsVal uint64

	ch, err := moof.Children()
	if err != nil {
		return
	}
	for _, c := range ch {
		if c.Type != "traf" {
			continue
		}
		tc, err := c.Children()
		if err != nil {
			continue
		}
		var defaultDur uint32
		for _, t := range tc {
			tp := t.Payload()
			switch t.Type {
			case "tfhd":
				if len(tp) >= 8 {
					flags := uint32(tp[1])<<16 | uint32(tp[2])<<8 | uint32(tp[3])
					off := 8
					if flags&0x000001 != 0 {
						off += 4
					}
					if flags&0x000002 != 0 {
						off += 4
					}
					if flags&0x000008 != 0 && len(tp) >= off+4 {
						defaultDur = binary.BigEndian.Uint32(tp[off : off+4])
					}
				}
			case "tfdt":
				if len(tp) >= 8 {
					hasTfdt = true
					if tp[0] == 1 && len(tp) >= 12 {
						dtsVal = binary.BigEndian.Uint64(tp[4:12])
					} else {
						dtsVal = uint64(binary.BigEndian.Uint32(tp[4:8]))
					}
				}
			case "trun":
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
		ptsSec = float64(dtsVal) / float64(timescale)
		nextDTS = dtsVal + durUnits
	} else {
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
}

type fragment struct {
	rawHead    []byte
	mdatHdr    []byte
	payloadLen int64
	ptsSec     float64
	ack        chan struct{}
}

type initMsg struct {
	ftyp []byte
	moov []byte
	err  error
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
	ls        *logicalStream
	initCh    chan initMsg
	fragCh    chan *fragment
	cancel    context.CancelFunc
}

func startTrack(parentCtx context.Context, client *http.Client, src Source, trackID uint32) *trackStream {
	ctx, cancel := context.WithCancel(parentCtx)
	tr := &trackStream{
		trackID: trackID,
		initCh:  make(chan initMsg, 1),
		fragCh:  make(chan *fragment, 1),
		cancel:  cancel,
	}
	go tr.run(ctx, client, src)
	return tr
}

type boxHead struct {
	typ       string
	hdrBytes  []byte
	payloadLn uint64
	knownLen  bool
}

func readBoxHead(ts *logicalStream, totalBytes int64) (boxHead, error) {
	startOff := ts.off
	h8 := make([]byte, 8)
	if _, err := io.ReadFull(ts, h8); err != nil {
		return boxHead{}, err
	}
	sz := uint64(binary.BigEndian.Uint32(h8[0:4]))
	typ := string(h8[4:8])
	hdr := h8
	if sz == 1 {
		h16 := make([]byte, 16)
		copy(h16, h8)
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
		return boxHead{}, fmt.Errorf("mp4: box %s invalid size %d", typ, sz)
	}
	return boxHead{typ: typ, hdrBytes: hdr, payloadLn: sz - uint64(len(hdr)), knownLen: true}, nil
}

func (tr *trackStream) run(ctx context.Context, client *http.Client, src Source) {
	defer close(tr.fragCh)
	defer tr.cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL, nil)
	if err != nil {
		tr.initCh <- initMsg{err: err}
		return
	}
	if src.Header != nil {
		req.Header = src.Header.Clone()
	}
	resp, err := client.Do(req)
	if err != nil {
		tr.initCh <- initMsg{err: err}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		io.CopyN(io.Discard, resp.Body, 4096)
		tr.initCh <- initMsg{err: fmt.Errorf("mp4: upstream %s returned HTTP %d", src.URL[:min(len(src.URL), 80)], resp.StatusCode)}
		return
	}

	totalBytes := int64(-1)
	if resp.StatusCode == http.StatusPartialContent {
		// Parse "bytes 0-12345/67890"
		cr := strings.TrimSpace(resp.Header.Get("Content-Range"))
		if cr != "" {
			var start, end, total int64
			if n, _ := fmt.Sscanf(cr, "bytes %d-%d/%d", &start, &end, &total); n >= 3 {
				if start != 0 {
					tr.initCh <- initMsg{err: fmt.Errorf("mp4: expected initial byte 0, got %d", start)}
					return
				}
				if total > 0 {
					totalBytes = total
				}
			} else {
				// Handle unknown total like bytes 0-123/*
				idx := strings.IndexByte(cr, '/')
				dash := strings.IndexByte(cr, '-')
				sp := strings.IndexByte(cr, ' ')
				if sp > 0 && dash > sp && idx > dash {
					start, _ = strconv.ParseInt(cr[sp+1:dash], 10, 64)
					if start != 0 {
						tr.initCh <- initMsg{err: fmt.Errorf("mp4: expected initial byte 0, got %d", start)}
						return
					}
					total, _ = strconv.ParseInt(cr[idx+1:], 10, 64)
					if total > 0 {
						totalBytes = total
					}
				}
			}
		}
	}
	if totalBytes <= 0 && resp.ContentLength > 0 {
		totalBytes = resp.ContentLength
	}

	ts := &logicalStream{r: bufio.NewReaderSize(resp.Body, 64*1024)}
	tr.ls = ts

	// Phase 1: collect ftyp + moov; skip sidx/free before moov.
	var ftypRaw, moovRaw []byte
	preBytes := uint64(0)
	for moovRaw == nil {
		bh, err := readBoxHead(ts, totalBytes)
		if err != nil {
			tr.initCh <- initMsg{err: fmt.Errorf("mp4: reading init boxes: %w", err)}
			return
		}
		if !bh.knownLen {
			tr.initCh <- initMsg{err: fmt.Errorf("mp4: box %s with size 0 before moov", bh.typ)}
			return
		}
		switch bh.typ {
		case "ftyp":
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
		case "moov":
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
		case "moof", "mdat":
			tr.initCh <- initMsg{err: fmt.Errorf("mp4: found %s before moov", bh.typ)}
			return
		default:
			preBytes += bh.payloadLn
			if preBytes > 16<<20 {
				tr.initCh <- initMsg{err: errors.New("mp4: too much data before moov")}
				return
			}
			if _, err := io.CopyN(io.Discard, ts, int64(bh.payloadLn)); err != nil {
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
	tr.initCh <- initMsg{ftyp: ftypRaw, moov: moovRaw}

	// Phase 2: stream [moof (+small boxes)] + mdat fragments one at a time with ack handshake.
	for {
		var moofRaw []byte
		// Find next moof, skipping styp/sidx/free between segments.
		for moofRaw == nil {
			bh, err := readBoxHead(ts, totalBytes)
			if errors.Is(err, io.EOF) {
				return // clean end of stream at fragment boundary
			}
			if err != nil {
				tr.reportStreamErr(fmt.Errorf("mp4: reading fragment box: %w", err))
				return
			}
			if bh.typ == "moof" {
				if !bh.knownLen || bh.payloadLn+uint64(len(bh.hdrBytes)) > maxMoofBoxBytes {
					tr.reportStreamErr(fmt.Errorf("mp4: oversized moof (%d bytes)", bh.payloadLn))
					return
				}
				body := make([]byte, bh.payloadLn)
				if _, err := io.ReadFull(ts, body); err != nil {
					tr.reportStreamErr(fmt.Errorf("mp4: truncated moof: %w", err))
					return
				}
				moofRaw = append(append([]byte(nil), bh.hdrBytes...), body...)
			} else if bh.typ == "mdat" {
				tr.reportStreamErr(errors.New("mp4: mdat without preceding moof"))
				return
			} else {
				if !bh.knownLen {
					tr.reportStreamErr(fmt.Errorf("mp4: unknown length box %s between fragments", bh.typ))
					return
				}
				if _, err := io.CopyN(io.Discard, ts, int64(bh.payloadLn)); err != nil {
					tr.reportStreamErr(err)
					return
				}
			}
		}

		moofBox, err := mustSingleBox(moofRaw)
		if err != nil {
			tr.reportStreamErr(err)
			return
		}
		ptsSec, nextDTS := fragmentTiming(moofBox, tr.timescale, tr.nextDTS)
		tr.nextDTS = nextDTS

		head := append([]byte(nil), moofRaw...)
		for {
			bh, err := readBoxHead(ts, totalBytes)
			if err != nil {
				tr.reportStreamErr(fmt.Errorf("mp4: expected mdat after moof: %w", err))
				return
			}
			if bh.typ == "mdat" {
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
				frag := &fragment{
					rawHead:    head,
					mdatHdr:    bh.hdrBytes,
					payloadLen: payloadLen,
					ptsSec:     ptsSec,
					ack:        make(chan struct{}, 1),
				}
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
			if !bh.knownLen || bh.payloadLn > 64<<10 || (bh.typ != "free" && bh.typ != "skip" && bh.typ != "sidx" && bh.typ != "styp") {
				tr.reportStreamErr(fmt.Errorf("mp4: unexpected box %s after moof before mdat", bh.typ))
				return
			}
			body := make([]byte, bh.payloadLn)
			if _, err := io.ReadFull(ts, body); err != nil {
				tr.reportStreamErr(err)
				return
			}
			head = append(head, bh.hdrBytes...)
			head = append(head, body...)
		}
	}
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

// Mux streams one or two fragmented MP4 inputs into a single combined fragmented MP4 output.
// Memory usage is independent of video size (only moof headers + 96KB stream buffers).
func Mux(ctx context.Context, opt MuxOptions, out io.Writer) (int64, error) {
	if opt.Video.URL == "" {
		return 0, errors.New("mp4: video source URL required")
	}
	client := opt.Client
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	vTr := startTrack(ctx, client, opt.Video, 1)
	defer vTr.cancel()
	var aTr *trackStream
	if opt.Audio != nil && opt.Audio.URL != "" {
		aTr = startTrack(ctx, client, *opt.Audio, 2)
		defer aTr.cancel()
	}

	vInit, err := vTr.nextInit(ctx)
	if err != nil {
		return 0, fmt.Errorf("video init: %w", err)
	}
	var aMoov []byte
	if aTr != nil {
		aInit, err := aTr.nextInit(ctx)
		if err != nil {
			return 0, fmt.Errorf("audio init: %w", err)
		}
		aMoov = aInit.moov
	}

	mergedInit, err := BuildInitSegment(vInit.ftyp, vInit.moov, aMoov, opt.DurationMs)
	if err != nil {
		return 0, err
	}

	bw := bufio.NewWriterSize(out, 64*1024)
	cw := &countingWriter{w: bw}
	if _, err := cw.Write(mergedInit); err != nil {
		return cw.n, err
	}
	if err := bw.Flush(); err != nil {
		return cw.n, err
	}

	var curV, curA *fragment
	vDone, aDone := false, false
	if aTr == nil {
		aDone = true
	}
	seq := uint32(1)
	copyBuf := make([]byte, 32*1024)

	writeExact := func(tr *trackStream, frag *fragment) error {
		head, err := patchFragmentHead(frag.rawHead, tr.trackID, seq)
		if err != nil {
			return err
		}
		if _, err := cw.Write(head); err != nil {
			return err
		}
		if _, err := cw.Write(frag.mdatHdr); err != nil {
			return err
		}
		n, err := io.CopyBuffer(cw, io.LimitReader(tr.ls, frag.payloadLen), copyBuf)
		if err != nil {
			return err
		}
		if n != frag.payloadLen {
			return fmt.Errorf("mp4: short mdat payload: got %d bytes, expected %d", n, frag.payloadLen)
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
	if err := bw.Flush(); err != nil {
		return cw.n, err
	}
	return cw.n, nil
}
