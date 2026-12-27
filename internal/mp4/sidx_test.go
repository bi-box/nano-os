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

func buildYTStyleMoov(mvhdTS, mdhdTS, durUnits uint32, codecFourCC string, withELST bool) []byte {
	mvhdP := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhdP[12:16], mvhdTS)
	binary.BigEndian.PutUint32(mvhdP[16:20], durUnits)
	binary.BigEndian.PutUint32(mvhdP[96:100], 2)

	tkhdP := make([]byte, 84)
	copy(tkhdP, verFlags(0, 3))
	binary.BigEndian.PutUint32(tkhdP[12:16], 1)
	binary.BigEndian.PutUint32(tkhdP[20:24], durUnits)

	mdhdP := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdP[12:16], mdhdTS)
	binary.BigEndian.PutUint32(mdhdP[16:20], durUnits)

	// Minimal stsd containing one codec sample entry.
	entry := wrapBox(codecFourCC, make([]byte, 16))
	stsdP := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdP[4:8], 1)
	stsd := wrapBox("stsd", stsdP, entry)
	mdia := wrapBox("mdia", wrapBox("mdhd", mdhdP), wrapBox("minf", wrapBox("stbl", stsd)))

	trakKids := [][]byte{wrapBox("tkhd", tkhdP)}
	if withELST {
		elstP := make([]byte, 20)
		binary.BigEndian.PutUint32(elstP[4:8], 1)         // entry_count = 1
		binary.BigEndian.PutUint32(elstP[8:12], durUnits) // non-zero YouTube segment_duration
		binary.BigEndian.PutUint32(elstP[12:16], 512)     // media_time = 512 (B-frame shift)
		binary.BigEndian.PutUint32(elstP[16:20], 0x00010000)
		trakKids = append(trakKids, wrapBox("edts", wrapBox("elst", elstP)))
	}
	trakKids = append(trakKids, mdia)
	trak := wrapBox("trak", trakKids...)

	trexP := make([]byte, 24)
	binary.BigEndian.PutUint32(trexP[4:8], 1)
	mvex := wrapBox("mvex", wrapBox("trex", trexP)) // intentionally no mehd like YouTube
	return wrapBox("moov", wrapBox("mvhd", mvhdP), trak, mvex)
}

func TestBuildInitSegmentNormalizesELSTAudioDurationMEHDAndFTYP(t *testing.T) {
	// Mirror real YouTube DASH init segments: video mvhd ts=12800 (dur=2726912, non-zero elst),
	// audio mvhd ts=44100 (dur=9397248 -> ~213.09s).
	vMoov := buildYTStyleMoov(12800, 12800, 2726912, "av01", true)
	aMoov := buildYTStyleMoov(44100, 44100, 9397248, "mp4a", false)
	vFTYP := wrapBox("ftyp", []byte("dash\x00\x00\x00\x00iso6av01mp41"))

	initSeg, err := BuildInitSegment(vFTYP, vMoov, aMoov, 213000)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}
	top, err := ParseBoxes(initSeg)
	if err != nil || len(top) != 2 || top[0].Type != "ftyp" || top[1].Type != "moov" {
		t.Fatalf("unexpected top boxes: err=%v len=%d", err, len(top))
	}

	// 1. ftyp for AV1 must contain av01 and must NOT falsely advertise avc1.
	ftypPayload := top[0].Payload()
	if string(ftypPayload[0:4]) != "isom" {
		t.Fatalf("major_brand=%q want isom", string(ftypPayload[0:4]))
	}
	hasAV01, hasAVC1 := false, false
	for off := 8; off+4 <= len(ftypPayload); off += 4 {
		b := string(ftypPayload[off : off+4])
		if b == "av01" {
			hasAV01 = true
		}
		if b == "avc1" {
			hasAVC1 = true
		}
	}
	if !hasAV01 || hasAVC1 {
		t.Fatalf("unexpected AV1 ftyp brands: hasAV01=%v hasAVC1=%v", hasAV01, hasAVC1)
	}

	// 2. Video elst.segment_duration must be normalized to 0 while keeping media_time=512;
	//    Audio tkhd.duration must match movie timescale (2726400, not 9397248);
	//    Both tracks mdhd.duration must be 0; mvex must have synthesized mehd=2726400.
	moovKids, _ := top[1].Children()
	var traks []Box
	var mvex Box
	for _, k := range moovKids {
		if k.Type == "trak" {
			traks = append(traks, k)
		} else if k.Type == "mvex" {
			mvex = k
		}
	}
	if len(traks) != 2 {
		t.Fatalf("got %d traks want 2", len(traks))
	}
	// Video trak checks
	edts, ok, _ := findChild(traks[0], "edts")
	if !ok {
		t.Fatal("video edts should be preserved when not seeked")
	}
	elst, ok, _ := findChild(edts, "elst")
	if !ok {
		t.Fatal("missing elst")
	}
	ep := elst.Payload()
	if got := binary.BigEndian.Uint32(ep[8:12]); got != 0 {
		t.Fatalf("video elst segment_duration=%d, want 0 for fMP4 WMF compatibility", got)
	}
	if got := binary.BigEndian.Uint32(ep[12:16]); got != 512 {
		t.Fatalf("video elst media_time=%d, want 512", got)
	}
	// Audio tkhd duration check (must be in mvhd timescale 12800 -> 2726400, not 9397248!)
	aTkhd, ok, _ := findChild(traks[1], "tkhd")
	if !ok {
		t.Fatal("missing audio tkhd")
	}
	if got := binary.BigEndian.Uint32(aTkhd.Payload()[20:24]); got != 2726400 {
		t.Fatalf("audio tkhd.duration=%d (%.2fs @12800), want 2726400 (213.00s)", got, float64(got)/12800)
	}
	// Both mdhd durations must be 0 in fragmented MP4.
	for i, tr := range traks {
		mdia, _, _ := findChild(tr, "mdia")
		mdhd, _, _ := findChild(mdia, "mdhd")
		if got := binary.BigEndian.Uint32(mdhd.Payload()[16:20]); got != 0 {
			t.Fatalf("trak[%d] mdhd.duration=%d want 0", i, got)
		}
	}
	// Synthesized mehd check.
	mehd, ok, _ := findChild(mvex, "mehd")
	if !ok {
		t.Fatal("expected synthesized mehd in mvex")
	}
	if got := binary.BigEndian.Uint32(mehd.Payload()[4:8]); got != 2726400 {
		t.Fatalf("mehd duration=%d want 2726400", got)
	}

	// 3. When durationMs==0, audio tkhd.duration must still be rescaled from 44100 -> 12800 (~2727545).
	initNoDur, err := BuildInitSegment(vFTYP, vMoov, aMoov, 0)
	if err != nil {
		t.Fatal(err)
	}
	top2, _ := ParseBoxes(initNoDur)
	k2, _ := top2[1].Children()
	var aTrak2 Box
	for _, k := range k2 {
		if k.Type == "trak" {
			aTrak2 = k
		}
	}
	at2, _, _ := findChild(aTrak2, "tkhd")
	gotRescaled := binary.BigEndian.Uint32(at2.Payload()[20:24])
	wantRescaled := uint32(rescaleDuration(9397248, 12800, 44100))
	if gotRescaled != wantRescaled {
		t.Fatalf("rescaled audio tkhd.duration=%d want %d", gotRescaled, wantRescaled)
	}

	// 4. Seeked init segment must strip stale start-of-movie edts.
	initSeeked, err := buildInitSegment(vFTYP, vMoov, aMoov, 150000, true)
	if err != nil {
		t.Fatal(err)
	}
	top3, _ := ParseBoxes(initSeeked)
	vTrak3, _, _ := findChild(top3[1], "trak")
	if _, hasEdts, _ := findChild(vTrak3, "edts"); hasEdts {
		t.Fatal("seeked init segment should strip stale edts")
	}
}

func TestMuxRejectsZeroVideoFragments(t *testing.T) {
	// Video has ftyp+moov only (0 fragments); audio has 2 fragments.
	// Mux must fail instead of silently emitting an audio-only MP4.
	vEmpty := append(buildDefaultFTYP(), buildTestMoov(1000)...)
	aStream := buildFMP4Stream('A', 2, 500, 1000, 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v" {
			w.Write(vEmpty)
		} else {
			w.Write(aStream)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	_, err := Mux(context.Background(), MuxOptions{
		Client:     srv.Client(),
		Video:      Source{URL: srv.URL + "/v"},
		Audio:      &Source{URL: srv.URL + "/a"},
		DurationMs: 1000,
	}, &out)
	if err == nil || !strings.Contains(err.Error(), "zero media fragments") {
		t.Fatalf("expected zero-video-fragments error, got: %v", err)
	}
}
