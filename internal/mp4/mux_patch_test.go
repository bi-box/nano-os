package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func buildTestMoofNoBase(seq, trackID uint32, tfdtTicks uint64, durUnits uint32) []byte {
	mfhd := wrapBox("mfhd", verFlags(0, 0), u32(seq))
	// tfhd: default-sample-duration-present only (no base-data-offset-present).
	tfhdP := append(verFlags(0, 0x8), u32(trackID)...)
	tfhdP = append(tfhdP, u32(durUnits)...)
	tfhd := wrapBox("tfhd", tfhdP)
	tfdtP := append(verFlags(1, 0), make([]byte, 8)...)
	binary.BigEndian.PutUint64(tfdtP[4:12], tfdtTicks)
	tfdt := wrapBox("tfdt", tfdtP)
	trunP := append(verFlags(0, 0x101), u32(1)...)
	trunP = append(trunP, u32(0)...)
	trunP = append(trunP, u32(durUnits)...)
	trun := wrapBox("trun", trunP)
	moof := wrapBox("moof", mfhd, wrapBox("traf", tfhd, tfdt, trun))
	pos := 8 + len(mfhd) + 8 + len(tfhd) + len(tfdt) + 8 + 4 + 4
	binary.BigEndian.PutUint32(moof[pos:pos+4], uint32(len(moof)+8))
	return moof
}

// rebuildTestMoofDataOffset rewrites the first trun data_offset field in a test moof.
func rebuildTestMoofDataOffset(moof []byte, off uint32) []byte {
	cp := append([]byte(nil), moof...)
	moofBox, err := mustSingleBox(cp)
	if err != nil {
		return cp
	}
	kids, err := moofBox.Children()
	if err != nil {
		return cp
	}
	base := 8 // moof header
	for _, k := range kids {
		if k.Type != "traf" {
			base += len(k.Raw)
			continue
		}
		tk, err := k.Children()
		if err != nil {
			return cp
		}
		offInTraf := 8
		for _, t := range tk {
			if t.Type == "trun" {
				// trun payload: version/flags(4) + sample_count(4) + data_offset(4)
				trunStart := base + offInTraf
				binary.BigEndian.PutUint32(cp[trunStart+8+8:trunStart+8+12], off)
				return cp
			}
			offInTraf += len(t.Raw)
		}
	}
	return cp
}

// TestMuxNoBaseOffsetAndTinyBoxBetweenMoofMdat covers two stream layouts a naive
// in-place patcher would corrupt: tfhd without base-data-offset-present (no byte
// removal needed) and a free box sitting between moof and mdat (must stay inside
// the fragment head so trun data_offset keeps pointing at the mdat payload).
func TestMuxNoBaseOffsetAndTinyBoxBetweenMoofMdat(t *testing.T) {
	var stream []byte
	stream = append(stream, buildDefaultFTYP()...)
	stream = append(stream, buildTestMoov(1000)...)

	// Fragment 0: no base-data-offset flag, mdat right after moof.
	moof0 := buildTestMoofNoBase(1, 1, 0, 500)
	p0 := bytes.Repeat([]byte{'X'}, 8192+3)
	stream = append(stream, moof0...)
	stream = append(stream, wrapBox("mdat", p0)...)

	// Fragment 1: base-data-offset present (shrinks by 4 bytes) + free box before mdat.
	moof1 := buildTestMoof(2, 1, 500, 500, 0)
	freeBox := wrapBox("free", []byte("pad!"))
	moof1 = rebuildTestMoofDataOffset(moof1, uint32(len(moof1)+len(freeBox)+8))
	p1 := bytes.Repeat([]byte{'Y'}, 4096+7)
	stream = append(stream, moof1...)
	stream = append(stream, freeBox...)
	stream = append(stream, wrapBox("mdat", p1)...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(stream)))
		w.Write(stream)
	}))
	defer srv.Close()

	var out bytes.Buffer
	if _, err := Mux(context.Background(), MuxOptions{
		Client:     srv.Client(),
		Video:      Source{URL: srv.URL + "/v.m4s"},
		DurationMs: 1000,
	}, &out); err != nil {
		t.Fatalf("Mux failed: %v", err)
	}
	top, err := ParseBoxes(out.Bytes())
	if err != nil {
		t.Fatalf("invalid output boxes: %v", err)
	}
	offsets := make([]int, len(top))
	cur := 0
	for i, b := range top {
		offsets[i] = cur
		cur += len(b.Raw)
	}
	wantPayloads := [][]byte{p0, p1}
	wantFlags := []uint32{0x020008, 0x020008}
	fragIdx := 0
	for i := 0; i < len(top); i++ {
		if top[i].Type != "moof" {
			continue
		}
		moof := top[i]
		mfhd, ok, _ := findChild(moof, "mfhd")
		if !ok || binary.BigEndian.Uint32(mfhd.Payload()[4:8]) != uint32(fragIdx+1) {
			t.Fatalf("frag %d: bad mfhd seq", fragIdx)
		}
		traf, _, _ := findChild(moof, "traf")
		tfhd, _, _ := findChild(traf, "tfhd")
		if got := binary.BigEndian.Uint32(tfhd.Payload()[4:8]); got != 1 {
			t.Fatalf("frag %d: tfhd track_ID=%d want 1", fragIdx, got)
		}
		flags := uint32(tfhd.Payload()[1])<<16 | uint32(tfhd.Payload()[2])<<8 | uint32(tfhd.Payload()[3])
		if flags != wantFlags[fragIdx] {
			t.Fatalf("frag %d: tfhd flags=0x%x want 0x%x", fragIdx, flags, wantFlags[fragIdx])
		}
		trun, _, _ := findChild(traf, "trun")
		dataOff := int32(binary.BigEndian.Uint32(trun.Payload()[8:12]))
		j := i + 1
		for j < len(top) && top[j].Type != "mdat" {
			j++
		}
		if j >= len(top) {
			t.Fatalf("frag %d: no mdat", fragIdx)
		}
		mdatPayloadStart := offsets[j] + top[j].Header
		if offsets[i]+int(dataOff) != mdatPayloadStart {
			t.Fatalf("frag %d: data-offset -> %d, actual mdat payload %d", fragIdx, offsets[i]+int(dataOff), mdatPayloadStart)
		}
		if !bytes.Equal(top[j].Payload(), wantPayloads[fragIdx]) {
			t.Fatalf("frag %d: mdat payload mismatch (%d vs %d bytes)", fragIdx, len(top[j].Payload()), len(wantPayloads[fragIdx]))
		}
		fragIdx++
	}
	if fragIdx != 2 {
		t.Fatalf("got %d fragments, want 2", fragIdx)
	}
}

func TestPatchFragmentHeadIntoZeroAllocAndValid(t *testing.T) {
	moof := buildTestMoof(7, 1, 0, 500, 0)
	free := wrapBox("free", []byte("abcd"))
	head := append(append([]byte(nil), moof...), free...)
	var dst []byte
	allocs := testing.AllocsPerRun(100, func() {
		var err error
		dst, err = patchFragmentHeadInto(dst[:0], head, 2, 42, 0)
		if err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("patchFragmentHeadInto allocated %v times/op, want 0", allocs)
	}
	// Base-data-offset flag removal shrinks tfhd by 8 bytes (uint64 per ISO/IEC 14496-12).
	if len(dst) != len(head)-8 {
		t.Fatalf("patched head length %d, want %d", len(dst), len(head)-8)
	}
	top, err := ParseBoxes(dst)
	if err != nil || len(top) != 2 || top[0].Type != "moof" || top[1].Type != "free" {
		t.Fatalf("unexpected patched head boxes: %v err=%v", top, err)
	}
	mfhd, _, _ := findChild(top[0], "mfhd")
	if got := binary.BigEndian.Uint32(mfhd.Payload()[4:8]); got != 42 {
		t.Fatalf("seq=%d want 42", got)
	}
	traf, _, _ := findChild(top[0], "traf")
	tfhd, _, _ := findChild(traf, "tfhd")
	if got := binary.BigEndian.Uint32(tfhd.Payload()[4:8]); got != 2 {
		t.Fatalf("trackID=%d want 2", got)
	}
	trun, _, _ := findChild(traf, "trun")
	if got := int32(binary.BigEndian.Uint32(trun.Payload()[8:12])); got != int32(len(moof)+8-8) {
		t.Fatalf("trun data_offset=%d want %d", got, len(moof)+8-8)
	}
}

// TestFragmentTimingBytesZeroAllocAndValues checks the allocation-free timing scanner.
func TestFragmentTimingBytesZeroAllocAndValues(t *testing.T) {
	moof := buildTestMoof(1, 1, 12345, 500, 0)
	var pts float64
	var dts, next uint64
	allocs := testing.AllocsPerRun(100, func() {
		pts, dts, next = fragmentTimingBytes(moof, 1000, 0)
	})
	if allocs != 0 {
		t.Fatalf("fragmentTimingBytes allocated %v times/op, want 0", allocs)
	}
	if pts != 12.345 || dts != 12345 || next != 12345+500 {
		t.Fatalf("pts=%v dts=%d next=%d, want 12.345/12345/%d", pts, dts, next, 12345+500)
	}
	// Without tfdt, timing falls back to previous DTS + trun duration sum.
	noTfdt := buildTestMoofNoBase(1, 1, 0, 375)
	// Strip tfdt from the traf: rebuild moof without tfdt.
	mfhd := wrapBox("mfhd", verFlags(0, 0), u32(1))
	tfhdP := append(verFlags(0, 0x8), u32(1)...)
	tfhdP = append(tfhdP, u32(375)...)
	trunP := append(verFlags(0, 0x101), u32(1)...)
	trunP = append(trunP, u32(0)...)
	trunP = append(trunP, u32(375)...)
	noTfdt = wrapBox("moof", mfhd, wrapBox("traf", wrapBox("tfhd", tfhdP), wrapBox("trun", trunP)))
	pts, dts, next = fragmentTimingBytes(noTfdt, 1000, 2000)
	if pts != 2.0 || dts != 2000 || next != 2375 {
		t.Fatalf("fallback pts=%v dts=%d next=%d, want 2.0/2000/2375", pts, dts, next)
	}
}
