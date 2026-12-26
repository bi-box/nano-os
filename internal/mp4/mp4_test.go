package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func u32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

func verFlags(v, flags uint32) []byte {
	return []byte{byte(v), byte(flags >> 16), byte(flags >> 8), byte(flags)}
}

func buildTestMoov(timescale uint32) []byte {
	mvhdP := make([]byte, 100)
	copy(mvhdP, verFlags(0, 0))
	binary.BigEndian.PutUint32(mvhdP[12:16], timescale)
	binary.BigEndian.PutUint32(mvhdP[16:20], 999)
	binary.BigEndian.PutUint32(mvhdP[96:100], 2)

	tkhdP := make([]byte, 84)
	copy(tkhdP, verFlags(0, 3))
	binary.BigEndian.PutUint32(tkhdP[12:16], 1) // both inputs deliberately start with track_ID=1!

	mdhdP := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdP[12:16], timescale)

	trak := wrapBox("trak", wrapBox("tkhd", tkhdP), wrapBox("mdia", wrapBox("mdhd", mdhdP)))
	trexP := make([]byte, 24)
	binary.BigEndian.PutUint32(trexP[4:8], 1)
	mvex := wrapBox("mvex", wrapBox("trex", trexP))
	return wrapBox("moov", wrapBox("mvhd", mvhdP), trak, mvex)
}

func buildTestMoof(seq uint32, trackID uint32, tfdtTicks uint64, durUnits uint32, absBaseOffset uint64) []byte {
	mfhd := wrapBox("mfhd", verFlags(0, 0), u32(seq))

	// tfhd: base-data-offset-present (0x1, 8-byte uint64 per ISO/IEC 14496-12) | default-sample-duration-present (0x8)
	tfhdP := append(verFlags(0, 0x9), u32(trackID)...)
	bdo := make([]byte, 8)
	binary.BigEndian.PutUint64(bdo, absBaseOffset)
	tfhdP = append(tfhdP, bdo...)
	tfhdP = append(tfhdP, u32(durUnits)...)
	tfhd := wrapBox("tfhd", tfhdP)

	tfdtP := append(verFlags(1, 0), make([]byte, 8)...)
	binary.BigEndian.PutUint64(tfdtP[4:12], tfdtTicks)
	tfdt := wrapBox("tfdt", tfdtP)

	// trun: data-offset-present (0x1) | sample-duration-present (0x100)
	trunP := append(verFlags(0, 0x101), u32(1)...) // 1 sample
	trunP = append(trunP, u32(0)...)               // data-offset placeholder
	trunP = append(trunP, u32(durUnits)...)
	trun := wrapBox("trun", trunP)

	moof := wrapBox("moof", mfhd, wrapBox("traf", tfhd, tfdt, trun))
	// Field offset from start of moof (all headers are 8 bytes via wrapBox):
	pos := 8 + len(mfhd) + 8 + len(tfhd) + len(tfdt) + 8 + 4 + 4
	binary.BigEndian.PutUint32(moof[pos:pos+4], uint32(len(moof)+8))
	return moof
}

func buildFMP4Stream(prefix byte, n int, intervalTicks uint64, timescale uint32, segPayloadSize int) []byte {
	ftyp := buildDefaultFTYP()
	moov := buildTestMoov(timescale)
	var out []byte
	out = append(out, ftyp...)
	out = append(out, moov...)
	out = append(out, wrapBox("styp", []byte("iso6"))...)
	for i := 0; i < n; i++ {
		ticks := uint64(i) * intervalTicks
		moofPos := len(out)
		moof := buildTestMoof(uint32(i+1), 1, ticks, uint32(intervalTicks), uint64(moofPos))
		payload := bytes.Repeat([]byte{prefix}, segPayloadSize)
		payload[len(payload)-1] = byte(i) // unique index marker
		out = append(out, moof...)
		out = append(out, wrapBox("mdat", payload)...)
		out = append(out, wrapBox("sidx", make([]byte, 12))...) // must be skipped between segments
	}
	return out
}

func TestLiveMuxInterleavingAndOffsets(t *testing.T) {
	// Video: 3 fragments every 500ms; Audio: 4 fragments every 375ms (non-integer ratio stresses interleave).
	vStream := buildFMP4Stream('V', 3, 500, 1000, 256*1024+17) // >64KB to cross internal bufio buffer
	aStream := buildFMP4Stream('A', 4, 375, 1000, 64*1024+31)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data []byte
		switch r.URL.Path {
		case "/v.m4s":
			data = vStream
		case "/a.m4s":
			data = aStream
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.Write(data)
	}))
	defer srv.Close()

	var out bytes.Buffer
	n, err := Mux(context.Background(), MuxOptions{
		Client:     srv.Client(),
		Video:      Source{URL: srv.URL + "/v.m4s"},
		Audio:      &Source{URL: srv.URL + "/a.m4s"},
		DurationMs: 1500,
	}, &out)
	if err != nil {
		t.Fatalf("Mux failed: %v", err)
	}
	if int64(out.Len()) != n {
		t.Fatalf("returned byte count %d != actual %d", n, out.Len())
	}

	top, err := ParseBoxes(out.Bytes())
	if err != nil {
		t.Fatalf("output is not valid top-level boxes: %v", err)
	}
	if len(top) < 2 || top[0].Type != "ftyp" || top[1].Type != "moov" {
		t.Fatalf("expected ftyp+moov first, got types %v %v", top[0].Type, top[1].Type)
	}

	moov := top[1]
	mvhd, ok, _ := findChild(moov, "mvhd")
	if !ok || binary.BigEndian.Uint32(mvhd.Payload()[16:20]) != 1500 {
		t.Fatalf("mvhd duration not patched to 1500")
	}
	gotTrackIDs := map[uint32]bool{}
	moovCh, _ := moov.Children()
	for _, ch := range moovCh {
		if ch.Type == "trak" {
			tkhd, ok, _ := findChild(ch, "tkhd")
			if ok {
				gotTrackIDs[binary.BigEndian.Uint32(tkhd.Payload()[12:16])] = true
			}
		}
	}
	if len(gotTrackIDs) != 2 || !gotTrackIDs[1] || !gotTrackIDs[2] {
		t.Fatalf("expected unique track IDs {1,2}, got %v", gotTrackIDs)
	}

	wantOrder := []struct {
		track uint32
		idx   byte
	}{
		{1, 0}, {2, 0}, // pts tie -> video first
		{2, 1}, {1, 1}, // A@0.375s before V@0.5s
		{2, 2}, {1, 2}, // A@0.75s before V@1.0s
		{2, 3}, // A@1.125s
	}

	// Compute exact byte offsets of top-level boxes in output.
	offsets := make([]int, len(top))
	cur := 0
	for i, b := range top {
		offsets[i] = cur
		cur += len(b.Raw)
	}
	if cur != out.Len() {
		t.Fatalf("box lengths sum %d != file size %d", cur, out.Len())
	}

	idx := 2
	gotFrags := 0
	for idx < len(top) {
		if idx == len(top)-1 && top[idx].Type == "mfra" {
			break
		}
		if idx+1 >= len(top) || top[idx].Type != "moof" || top[idx+1].Type != "mdat" {
			t.Fatalf("expected moof+mdat pair at box index %d (%s)", idx, top[idx].Type)
		}
		moof, mdat := top[idx], top[idx+1]
		moofStart := offsets[idx]
		mdatPayloadStart := offsets[idx+1] + mdat.Header

		mfhd, _, _ := findChild(moof, "mfhd")
		wantSeq := uint32(gotFrags + 1)
		if got := binary.BigEndian.Uint32(mfhd.Payload()[4:8]); got != wantSeq {
			t.Fatalf("mfhd seq = %d, want %d", got, wantSeq)
		}
		traf, _, _ := findChild(moof, "traf")
		tfhd, _, _ := findChild(traf, "tfhd")
		trackID := binary.BigEndian.Uint32(tfhd.Payload()[4:8])
		tfhdFlags := uint32(tfhd.Payload()[1])<<16 | uint32(tfhd.Payload()[2])<<8 | uint32(tfhd.Payload()[3])
		if tfhdFlags&0x020000 == 0 || tfhdFlags&0x000001 != 0 {
			t.Fatalf("tfhd flags not normalized: 0x%x", tfhdFlags)
		}
		trun, _, _ := findChild(traf, "trun")
		dataOff := int32(binary.BigEndian.Uint32(trun.Payload()[8:12]))
		if moofStart+int(dataOff) != mdatPayloadStart {
			t.Fatalf("data-offset points to %d, actual mdat payload is at %d", moofStart+int(dataOff), mdatPayloadStart)
		}

		if gotFrags >= len(wantOrder) {
			t.Fatalf("extra fragment beyond expected count")
		}
		want := wantOrder[gotFrags]
		wantPrefix := byte('V')
		if want.track == 2 {
			wantPrefix = 'A'
		}
		p := mdat.Payload()
		if trackID != want.track || p[0] != wantPrefix || p[len(p)-1] != want.idx {
			t.Fatalf("frag %d mismatch: track=%d (want %d), payload head=%c tail=%d (want head=%c tail=%d)",
				gotFrags, trackID, want.track, p[0], p[len(p)-1], wantPrefix, want.idx)
		}
		gotFrags++
		idx += 2
	}
	if gotFrags != len(wantOrder) {
		t.Fatalf("got %d fragments, want %d", gotFrags, len(wantOrder))
	}
}

func TestBuildInitSegmentUsesMVHDTimescaleNotTrackTimescale(t *testing.T) {
	// Real Bilibili DASH video tracks use mdhd timescale=16000 while mvhd timescale=1000.
	// mvhd.duration must be 197000ms * 1000/1000 = 197, NOT 197000*16000/1000 = 3,152,000.
	mvhdP := make([]byte, 100)
	copy(mvhdP, verFlags(0, 0))
	binary.BigEndian.PutUint32(mvhdP[12:16], 1000) // mvhd timescale
	binary.BigEndian.PutUint32(mvhdP[16:20], 0)
	binary.BigEndian.PutUint32(mvhdP[96:100], 2)
	tkhdP := make([]byte, 84)
	binary.BigEndian.PutUint32(tkhdP[12:16], 1)
	mdhdP := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdP[12:16], 16000) // media timescale
	trak := wrapBox("trak", wrapBox("tkhd", tkhdP), wrapBox("mdia", wrapBox("mdhd", mdhdP)))
	trexP := make([]byte, 24)
	binary.BigEndian.PutUint32(trexP[4:8], 1)
	moov := wrapBox("moov", wrapBox("mvhd", mvhdP), trak, wrapBox("mvex", wrapBox("trex", trexP)))

	init, err := BuildInitSegment(buildDefaultFTYP(), moov, moov, 197000)
	if err != nil {
		t.Fatal(err)
	}
	top, err := ParseBoxes(init)
	if err != nil {
		t.Fatal(err)
	}
	moovOut := top[1]
	mvhdOut, ok, _ := findChild(moovOut, "mvhd")
	if !ok {
		t.Fatal("mvhd missing")
	}
	p := mvhdOut.Payload()
	ts := binary.BigEndian.Uint32(p[12:16])
	dur := binary.BigEndian.Uint32(p[16:20])
	if ts != 1000 {
		t.Fatalf("mvhd timescale changed: %d", ts)
	}
	if dur != 197000 {
		t.Fatalf("mvhd duration=%d (i.e. %.2fs), want 197000 units at timescale 1000 (197s)", dur, float64(dur)/float64(ts))
	}
}

// BenchmarkMuxLiveStream measures end-to-end fMP4 merge throughput and allocations
// with real closed-Range HTTP reads (http.ServeContent honors Range with 206).
func BenchmarkMuxLiveStream(b *testing.B) {
	benchmarkMux(b, true)
}

func BenchmarkMuxVideoOnly(b *testing.B) {
	benchmarkMux(b, false)
}

func benchmarkMux(b *testing.B, withAudio bool) {
	const nFrags = 40
	vStream := buildFMP4Stream('V', nFrags, 500, 1000, 128*1024)
	aStream := buildFMP4Stream('A', nFrags, 500, 1000, 16*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v":
			http.ServeContent(w, r, "v.m4s", time.Time{}, bytes.NewReader(vStream))
		case "/a":
			http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(aStream))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := srv.Client()
	total := int64(len(vStream))
	opt := MuxOptions{
		Client:     client,
		Video:      Source{URL: srv.URL + "/v"},
		DurationMs: int64(nFrags) * 500,
	}
	if withAudio {
		opt.Audio = &Source{URL: srv.URL + "/a"}
		total += int64(len(aStream))
	}
	b.SetBytes(total)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		n, err := Mux(context.Background(), opt, io.Discard)
		if err != nil {
			b.Fatal(err)
		}
		if n <= 0 {
			b.Fatal("zero bytes")
		}
	}
}
