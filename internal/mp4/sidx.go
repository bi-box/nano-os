package mp4

import (
	"encoding/binary"
	"errors"
)

type sidxEntry struct {
	offset int64
	size   int64
	ptsSec float64
	dts    uint64
}

type sidxTable struct {
	timescale uint32
	entries   []sidxEntry
}

// parseSIDX parses an ISO/IEC 14496-12 Segment Index Box ('sidx') payload.
// sidxEndOff is the absolute byte offset immediately after the sidx box in the media file.
func parseSIDX(payload []byte, sidxEndOff int64) (*sidxTable, error) {
	if len(payload) < 20 {
		return nil, errors.New("mp4: short sidx")
	}
	ver := payload[0]
	timescale := binary.BigEndian.Uint32(payload[8:12])
	if timescale == 0 {
		return nil, errors.New("mp4: sidx timescale 0")
	}
	var ept, firstOff uint64
	pos := 12
	if ver == 0 {
		if len(payload) < pos+12 {
			return nil, errors.New("mp4: short sidx v0")
		}
		ept = uint64(binary.BigEndian.Uint32(payload[pos : pos+4]))
		firstOff = uint64(binary.BigEndian.Uint32(payload[pos+4 : pos+8]))
		pos += 8
	} else {
		if len(payload) < pos+20 {
			return nil, errors.New("mp4: short sidx v1")
		}
		ept = binary.BigEndian.Uint64(payload[pos : pos+8])
		firstOff = binary.BigEndian.Uint64(payload[pos+8 : pos+16])
		pos += 16
	}
	pos += 2 // reserved
	count := int(binary.BigEndian.Uint16(payload[pos : pos+2]))
	pos += 2
	if count == 0 || count > 50000 || len(payload) < pos+count*12 {
		return nil, errors.New("mp4: invalid sidx reference table")
	}

	entries := make([]sidxEntry, 0, count)
	curOff := sidxEndOff + int64(firstOff)
	curDTS := ept
	for i := 0; i < count; i++ {
		w0 := binary.BigEndian.Uint32(payload[pos : pos+4])
		dur := uint64(binary.BigEndian.Uint32(payload[pos+4 : pos+8]))
		pos += 12
		refType := w0 >> 31
		refSize := int64(w0 & 0x7FFFFFFF)
		if refType != 0 {
			return nil, errors.New("mp4: hierarchical sidx not supported")
		}
		entries = append(entries, sidxEntry{
			offset: curOff,
			size:   refSize,
			ptsSec: float64(curDTS) / float64(timescale),
			dts:    curDTS,
		})
		curOff += refSize
		curDTS += dur
	}
	return &sidxTable{timescale: timescale, entries: entries}, nil
}

// lookup returns the last entry whose ptsSec <= targetSec (clamped to entry 0).
func (t *sidxTable) lookup(targetSec float64) (sidxEntry, bool) {
	if t == nil || len(t.entries) == 0 {
		return sidxEntry{}, false
	}
	lo, hi := 0, len(t.entries)-1
	best := 0
	for lo <= hi {
		mid := lo + (hi-lo)/2
		if t.entries[mid].ptsSec <= targetSec+0.001 {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return t.entries[best], true
}

// normalizeFTYP ensures broad compatibility across desktop/mobile players while preserving
// any extra compatible brands from the upstream init segment. Many players reject or drop
// video tracks when major_brand is left as "dash".
func normalizeFTYP(src []byte) []byte {
	brands := []string{"isom", "iso6", "avc1", "mp41", "dash"}
	hasBrand := func(b string) bool {
		for _, x := range brands {
			if x == b {
				return true
			}
		}
		return false
	}
	if len(src) >= 16 {
		bs, err := ParseBoxes(src)
		if err == nil && len(bs) == 1 && bs[0].Type == "ftyp" {
			p := bs[0].Payload()
			if len(p) >= 8 {
				maj := string(p[0:4])
				if len(maj) == 4 && !hasBrand(maj) {
					brands = append(brands, maj)
				}
				for off := 8; off+4 <= len(p); off += 4 {
					cb := string(p[off : off+4])
					if !hasBrand(cb) {
						brands = append(brands, cb)
					}
				}
			}
		}
	}
	payload := make([]byte, 8+len(brands)*4)
	copy(payload[0:4], "isom")
	binary.BigEndian.PutUint32(payload[4:8], 0x200)
	for i, b := range brands {
		copy(payload[8+i*4:12+i*4], b)
	}
	return wrapBox("ftyp", payload)
}

// rebaseTFDTInto subtracts dtsShift from tfdt.baseMediaDecodeTime (clamping at 0)
// so seeked fragments start at media time 0 instead of stalling players until targetSec.
func rebaseTFDTInto(trafBody []byte, dtsShift uint64) {
	if dtsShift == 0 {
		return
	}
	pos := 0
	for pos < len(trafBody) {
		typ, chdr, csize, ok := boxHeader(trafBody[pos:])
		if !ok {
			return
		}
		if isBoxType(typ, "tfdt") {
			p := trafBody[pos+chdr : pos+csize]
			if len(p) >= 12 && p[0] == 1 {
				v := binary.BigEndian.Uint64(p[4:12])
				if v >= dtsShift {
					v -= dtsShift
				} else {
					v = 0
				}
				binary.BigEndian.PutUint64(p[4:12], v)
			} else if len(p) >= 8 && p[0] == 0 {
				v := uint64(binary.BigEndian.Uint32(p[4:8]))
				if v >= dtsShift {
					v -= dtsShift
				} else {
					v = 0
				}
				binary.BigEndian.PutUint32(p[4:8], uint32(v))
			}
			return
		}
		pos += csize
	}
}
