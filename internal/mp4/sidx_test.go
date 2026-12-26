package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func buildDashStreamWithSIDX(prefix byte, n int, durTicks uint32, timescale uint32, payloadSize int) []byte {
	ftypPayload := make([]byte, 20)
	copy(ftypPayload[0:4], "dash")
	binary.BigEndian.PutUint32(ftypPayload[4:8], 0)
	copy(ftypPayload[8:12], "iso6")
	copy(ftypPayload[12:16], "avc1")
	copy(ftypPayload[16:20], "mp41")
	ftyp := wrapBox("ftyp", ftypPayload)
	moov := buildTestMoov(timescale)

	var segs [][]byte
	for i := 0; i < n; i++ {
		moof := buildTestMoofNoBase(uint32(i+1), 1, uint64(i)*uint64(durTicks), durTicks)
		pay := bytes.Repeat([]byte{prefix}, payloadSize)
		pay[0] = byte(i)
		seg := append(moof, wrapBox("mdat", pay)...)
		segs = append(segs, seg)
	}

	sidxP := make([]byte, 24+len(segs)*12)
	sidxP[0] = 0 // version 0
	binary.BigEndian.PutUint32(sidxP[4:8], 1)
	binary.BigEndian.PutUint32(sidxP[8:12], timescale)
	binary.BigEndian.PutUint32(sidxP[12:16], 0) // earliest_presentation_time
	binary.BigEndian.PutUint32(sidxP[16:20], 0) // first_offset
	binary.BigEndian.PutUint16(sidxP[22:24], uint16(len(segs)))
	for i, seg := range segs {
		off := 24 + i*12
		binary.BigEndian.PutUint32(sidxP[off:off+4], uint32(len(seg)))
		binary.BigEndian.PutUint32(sidxP[off+4:off+8], durTicks)
		binary.BigEndian.PutUint32(sidxP[off+8:off+12], 0x90000000)
	}
	sidx := wrapBox("sidx", sidxP)

	var out []byte
	out = append(out, ftyp...)
	out = append(out, moov...)
	out = append(out, sidx...)
	for _, seg := range segs {
		out = append(out, seg...)
	}
	return out
}

func TestMuxSIDXSeekAndNormalizeFTYP(t *testing.T) {
	vStream := buildDashStreamWithSIDX('V', 5, 1000, 1000, 2048) // 0s, 1s, 2s, 3s, 4s
	aStream := buildDashStreamWithSIDX('A', 5, 1000, 1000, 512)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data []byte
		if r.URL.Path == "/v" {
			data = vStream
		} else {
			data = aStream
		}
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
			return
		}
		spec := strings.TrimPrefix(rng, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		st, _ := strconv.Atoi(parts[0])
		en, _ := strconv.Atoi(parts[1])
		if en >= len(data) {
			en = len(data) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", st, en, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(en-st+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[st : en+1])
	}))
	defer srv.Close()

	var out bytes.Buffer
	_, err := Mux(context.Background(), MuxOptions{
		Client:     srv.Client(),
		Video:      Source{URL: srv.URL + "/v"},
		Audio:      &Source{URL: srv.URL + "/a"},
		DurationMs: 5000,
		StartSec:   2.5, // snaps to segment #2 (t=2s)
	}, &out)
	if err != nil {
		t.Fatalf("Mux with StartSec failed: %v", err)
	}

	top, err := ParseBoxes(out.Bytes())
	if err != nil {
		t.Fatalf("ParseBoxes failed: %v", err)
	}
	if top[0].Type != "ftyp" || string(top[0].Payload()[0:4]) != "isom" {
		t.Fatalf("expected normalized major_brand=isom, got %q", string(top[0].Payload()[0:4]))
	}
	// Remaining duration should be 3000ms (5000 - 2000).
	mvhd, ok, _ := findChild(top[1], "mvhd")
	if !ok || binary.BigEndian.Uint32(mvhd.Payload()[16:20]) != 3000 {
		t.Fatalf("expected rebased mvhd duration 3000ms")
	}

	// Expect 3 video + 3 audio fragments starting from segment index 2, with tfdt rebased to 0!
	var vMarkers, aMarkers []byte
	var firstVTFDT, firstATFDT uint64 = 99999, 99999
	for i := 0; i < len(top); i++ {
		if top[i].Type != "moof" {
			continue
		}
		traf, _, _ := findChild(top[i], "traf")
		tfhd, _, _ := findChild(traf, "tfhd")
		tfdt, _, _ := findChild(traf, "tfdt")
		tid := binary.BigEndian.Uint32(tfhd.Payload()[4:8])
		dts := binary.BigEndian.Uint64(tfdt.Payload()[4:12])
		mdat := top[i+1].Payload()
		if tid == 1 {
			if firstVTFDT == 99999 {
				firstVTFDT = dts
			}
			vMarkers = append(vMarkers, mdat[0])
		} else if tid == 2 {
			if firstATFDT == 99999 {
				firstATFDT = dts
			}
			aMarkers = append(aMarkers, mdat[0])
		}
	}
	if firstVTFDT != 0 || firstATFDT != 0 {
		t.Fatalf("expected rebased first tfdt=0, got video=%d audio=%d", firstVTFDT, firstATFDT)
	}
	if !bytes.Equal(vMarkers, []byte{2, 3, 4}) || !bytes.Equal(aMarkers, []byte{2, 3, 4}) {
		t.Fatalf("unexpected seeked segment markers: v=%v a=%v", vMarkers, aMarkers)
	}
	// Verify trailing standard ISO BMFF mfra (tfra + mfro) random-access index.
	last := top[len(top)-1]
	if last.Type != "mfra" {
		t.Fatalf("expected trailing mfra box, got %s", last.Type)
	}
	mfraKids, err := last.Children()
	if err != nil || len(mfraKids) != 3 || mfraKids[0].Type != "tfra" || mfraKids[1].Type != "tfra" || mfraKids[2].Type != "mfro" {
		t.Fatalf("unexpected mfra structure: err=%v kids=%d", err, len(mfraKids))
	}
	if got := binary.BigEndian.Uint32(mfraKids[2].Payload()[4:8]); int(got) != len(last.Raw) {
		t.Fatalf("mfro size=%d want %d", got, len(last.Raw))
	}
	rawOut := out.Bytes()
	for _, tf := range mfraKids[:2] {
		tp := tf.Payload()
		cnt := int(binary.BigEndian.Uint32(tp[12:16]))
		if cnt != 3 {
			t.Fatalf("tfra entry count=%d want 3", cnt)
		}
		for i := 0; i < cnt; i++ {
			moofOff := binary.BigEndian.Uint64(tp[16+i*19+8 : 16+i*19+16])
			if int(moofOff)+8 > len(rawOut) || string(rawOut[moofOff+4:moofOff+8]) != "moof" {
				t.Fatalf("tfra[%d] moofOffset=%d does not point to moof", i, moofOff)
			}
		}
	}
}
