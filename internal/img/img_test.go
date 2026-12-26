package img

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

// ---------- helpers ----------

func buildExifSegment(orient uint16, bigEndian bool) []byte {
	var bo binary.ByteOrder = binary.LittleEndian
	hdr := "II"
	if bigEndian {
		bo = binary.BigEndian
		hdr = "MM"
	}
	tiff := make([]byte, 26)
	copy(tiff[0:2], hdr)
	bo.PutUint16(tiff[2:4], 42)
	bo.PutUint32(tiff[4:8], 8)
	bo.PutUint16(tiff[8:10], 1)
	e := tiff[10:22]
	bo.PutUint16(e[0:2], 0x0112)
	bo.PutUint16(e[2:4], 3)
	bo.PutUint32(e[4:8], 1)
	bo.PutUint16(e[8:10], orient)
	bo.PutUint16(e[10:12], 0)
	bo.PutUint32(tiff[22:26], 0)
	payload := append([]byte("Exif\x00\x00"), tiff...)
	seg := []byte{0xFF, 0xE1, byte((len(payload) + 2) >> 8), byte(len(payload) + 2)}
	seg = append(seg, payload...)
	return seg
}

func withExif(jpg []byte, seg []byte) []byte {
	out := make([]byte, 0, len(jpg)+len(seg))
	out = append(out, jpg[:2]...)
	out = append(out, seg...)
	out = append(out, jpg[2:]...)
	return out
}

func encodeJPEGBytes(t *testing.T, im image.Image, q int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, im, &jpeg.Options{Quality: q}); err != nil {
		t.Fatalf("jpeg encode: %v", err)
	}
	return buf.Bytes()
}

func encodePNGBytes(t *testing.T, im image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, im); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func decodeFile(t *testing.T, path string) image.Image {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	im, _, err := image.Decode(f)
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return im
}

func solidYCbCr(w, h int, y, cb, cr uint8) *image.YCbCr {
	im := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	for i := range im.Y {
		im.Y[i] = y
	}
	for i := range im.Cb {
		im.Cb[i] = cb
		im.Cr[i] = cr
	}
	return im
}

// ---------- orientation invariants ----------

func TestOrientRectMatchesPoint(t *testing.T) {
	const W, H = 7, 5
	for orient := 1; orient <= 8; orient++ {
		uw, uh := uprightDims(W, H, orient)
		if (orient >= 5) != (uw == H && uh == W) {
			t.Fatalf("orient %d: uprightDims=%dx%d", orient, uw, uh)
		}
		for ux0 := 0; ux0 < uw; ux0++ {
			for ux1 := ux0 + 1; ux1 <= uw; ux1++ {
				for uy0 := 0; uy0 < uh; uy0++ {
					for uy1 := uy0 + 1; uy1 <= uh; uy1++ {
						sx0, sy0, sx1, sy1 := orientRect(orient, W, H, ux0, uy0, ux1, uy1)
						// Bounding box of mapped corners must equal the rect.
						minX, minY, maxX, maxY := 1<<30, 1<<30, -1, -1
						for _, ux := range []int{ux0, ux1 - 1} {
							for _, uy := range []int{uy0, uy1 - 1} {
								sx, sy := orientMap(orient, W, H, ux, uy)
								if sx < minX {
									minX = sx
								}
								if sx > maxX {
									maxX = sx
								}
								if sy < minY {
									minY = sy
								}
								if sy > maxY {
									maxY = sy
								}
							}
						}
						if sx0 != minX || sy0 != minY || sx1 != maxX+1 || sy1 != maxY+1 {
							t.Fatalf("orient %d rect [%d,%d)-[%d,%d) -> (%d,%d,%d,%d), corners bbox (%d,%d,%d,%d)",
								orient, ux0, uy0, ux1, uy1, sx0, sy0, sx1, sy1, minX, minY, maxX+1, maxY+1)
						}
						// Point mapping must land inside the rect.
						for ux := ux0; ux < ux1; ux++ {
							for uy := uy0; uy < uy1; uy++ {
								sx, sy := orientMap(orient, W, H, ux, uy)
								if sx < sx0 || sx >= sx1 || sy < sy0 || sy >= sy1 {
									t.Fatalf("orient %d point (%d,%d) -> (%d,%d) outside rect (%d,%d,%d,%d)",
										orient, ux, uy, sx, sy, sx0, sy0, sx1, sy1)
								}
							}
						}
					}
				}
			}
		}
	}
}

// ---------- YCbCr resampling ----------

func TestResampleYCbCrAreaQuadrants(t *testing.T) {
	src := image.NewYCbCr(image.Rect(0, 0, 8, 8), image.YCbCrSubsampleRatio420)
	ys := [4]uint8{40, 80, 120, 160}
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			q := 0
			if x >= 4 {
				q++
			}
			if y >= 4 {
				q += 2
			}
			src.Y[y*src.YStride+x] = ys[q]
		}
	}
	for i := range src.Cb {
		src.Cb[i] = 128
		src.Cr[i] = 128
	}
	dst := resampleYCbCr(src, 1, 2, 2)
	if dst.Rect.Dx() != 2 || dst.Rect.Dy() != 2 {
		t.Fatalf("dst dims %v", dst.Rect)
	}
	want := [4]uint8{40, 80, 120, 160}
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			got := dst.Y[y*dst.YStride+x]
			if got != want[y*2+x] {
				t.Errorf("dst(%d,%d)=%d want %d", x, y, got, want[y*2+x])
			}
		}
	}
	for i := range dst.Cb {
		if dst.Cb[i] != 128 || dst.Cr[i] != 128 {
			t.Fatalf("chroma changed: cb=%d cr=%d", dst.Cb[i], dst.Cr[i])
		}
	}
}

func TestResampleYCbCrAreaConstant(t *testing.T) {
	src := solidYCbCr(64, 48, 100, 150, 200)
	dst := resampleYCbCr(src, 1, 16, 12)
	for i, v := range dst.Y {
		if v != 100 {
			t.Fatalf("Y[%d]=%d", i, v)
		}
	}
	for i := range dst.Cb {
		if dst.Cb[i] != 150 || dst.Cr[i] != 200 {
			t.Fatalf("chroma[%d]=%d,%d", i, dst.Cb[i], dst.Cr[i])
		}
	}
}

func TestResampleYCbCrOrientationAll8(t *testing.T) {
	// Stored 4x2 luma: value = x + 10*y.
	src := image.NewYCbCr(image.Rect(0, 0, 4, 2), image.YCbCrSubsampleRatio420)
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			src.Y[y*src.YStride+x] = uint8(x + 10*y)
		}
	}
	for i := range src.Cb {
		src.Cb[i] = 128
		src.Cr[i] = 128
	}
	for orient := 1; orient <= 8; orient++ {
		uw, uh := uprightDims(4, 2, orient)
		dst := resampleYCbCr(src, orient, uw, uh)
		for uy := 0; uy < uh; uy++ {
			for ux := 0; ux < uw; ux++ {
				sx, sy := orientMap(orient, 4, 2, ux, uy)
				want := uint8(sx + 10*sy)
				got := dst.Y[uy*dst.YStride+ux]
				if got != want {
					t.Errorf("orient %d upright(%d,%d) stored(%d,%d): got %d want %d", orient, ux, uy, sx, sy, got, want)
				}
			}
		}
	}
}

func TestResampleYCbCrBilinearConstant(t *testing.T) {
	src := solidYCbCr(2, 2, 77, 133, 211)
	dst := resampleYCbCr(src, 1, 7, 5)
	for i, v := range dst.Y {
		if v != 77 {
			t.Fatalf("Y[%d]=%d", i, v)
		}
	}
	for i := range dst.Cb {
		if dst.Cb[i] != 133 || dst.Cr[i] != 211 {
			t.Fatalf("chroma[%d]=%d,%d", i, dst.Cb[i], dst.Cr[i])
		}
	}
}

func TestResampleYCbCrSubsample422(t *testing.T) {
	src := image.NewYCbCr(image.Rect(0, 0, 8, 8), image.YCbCrSubsampleRatio422)
	for i := range src.Y {
		src.Y[i] = 90
	}
	for i := range src.Cb {
		src.Cb[i] = 170
		src.Cr[i] = 60
	}
	dst := resampleYCbCr(src, 1, 4, 4)
	for i, v := range dst.Y {
		if v != 90 {
			t.Fatalf("Y[%d]=%d", i, v)
		}
	}
	for i := range dst.Cb {
		if dst.Cb[i] != 170 || dst.Cr[i] != 60 {
			t.Fatalf("chroma[%d]=%d,%d", i, dst.Cb[i], dst.Cr[i])
		}
	}
}

func TestResampleGrayOrientation(t *testing.T) {
	src := image.NewGray(image.Rect(0, 0, 4, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			src.Pix[y*src.Stride+x] = uint8(10 + x + 20*y)
		}
	}
	for orient := 1; orient <= 8; orient++ {
		uw, uh := uprightDims(4, 2, orient)
		dst := resampleGray(src, orient, uw, uh)
		for uy := 0; uy < uh; uy++ {
			for ux := 0; ux < uw; ux++ {
				sx, sy := orientMap(orient, 4, 2, ux, uy)
				want := uint8(10 + sx + 20*sy)
				if got := dst.Pix[uy*dst.Stride+ux]; got != want {
					t.Errorf("gray orient %d (%d,%d): got %d want %d", orient, ux, uy, got, want)
				}
			}
		}
	}
}

func TestResampleNRGBAAreaAndOrientation(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			src.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 60), G: uint8(y * 60), B: 10, A: uint8(100 + x*10)})
		}
	}
	// Downscale to 2x2, orientation 1: each dst averages a 2x2 block.
	dst := resampleNRGBA(src, 1, 2, 2)
	for dy := 0; dy < 2; dy++ {
		for dx := 0; dx < 2; dx++ {
			var sr, sg, sb, sa int
			for y := dy * 2; y < dy*2+2; y++ {
				for x := dx * 2; x < dx*2+2; x++ {
					c := src.NRGBAAt(x, y)
					sr += int(c.R)
					sg += int(c.G)
					sb += int(c.B)
					sa += int(c.A)
				}
			}
			c := dst.NRGBAAt(dx, dy)
			if int(c.R) != (sr+2)/4 || int(c.G) != (sg+2)/4 || int(c.B) != (sb+2)/4 || int(c.A) != (sa+2)/4 {
				t.Errorf("dst(%d,%d)=%v want avg (%d,%d,%d,%d)", dx, dy, c, (sr+2)/4, (sg+2)/4, (sb+2)/4, (sa+2)/4)
			}
		}
	}
	// Orientation 6 (rotate 90 CW): upright is 4x4 but check a corner mapping.
	dst6 := resampleNRGBA(src, 6, 4, 4)
	for uy := 0; uy < 4; uy++ {
		for ux := 0; ux < 4; ux++ {
			sx, sy := orientMap(6, 4, 4, ux, uy)
			want := src.NRGBAAt(sx, sy)
			got := dst6.NRGBAAt(ux, uy)
			if got != want {
				t.Errorf("orient6 (%d,%d): got %v want %v", ux, uy, got, want)
			}
		}
	}
}

func TestResampleRGBA(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			src.SetRGBA(x, y, color.RGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}
	dst := resampleRGBA(src, 1, 2, 2)
	for i := 0; i < len(dst.Pix); i += 4 {
		if dst.Pix[i] != 200 || dst.Pix[i+1] != 100 || dst.Pix[i+2] != 50 || dst.Pix[i+3] != 255 {
			t.Fatalf("pixel %d: %v", i/4, dst.Pix[i:i+4])
		}
	}
}

// ---------- EXIF ----------

func TestParseExifOrientation(t *testing.T) {
	base := encodeJPEGBytes(t, solidYCbCr(8, 6, 100, 128, 128), 80)
	for _, be := range []bool{false, true} {
		for o := 1; o <= 8; o++ {
			jpg := withExif(base, buildExifSegment(uint16(o), be))
			if got := parseExifOrientation(jpg); got != o {
				t.Errorf("be=%v orient=%d: got %d", be, o, got)
			}
		}
	}
	if got := parseExifOrientation(base); got != 1 {
		t.Errorf("no exif: got %d", got)
	}
	// Invalid orientation value -> 1.
	if got := parseExifOrientation(withExif(base, buildExifSegment(9, false))); got != 1 {
		t.Errorf("invalid orient: got %d", got)
	}
	// Garbage / truncated inputs must not panic.
	for _, b := range [][]byte{nil, {0xFF}, {0xFF, 0xD8}, {0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x10}, []byte("not a jpeg")} {
		if got := parseExifOrientation(b); got != 1 {
			t.Errorf("garbage: got %d", got)
		}
	}
	// Truncated TIFF payload.
	seg := buildExifSegment(6, false)
	trunc := withExif(base, seg[:12])
	if got := parseExifOrientation(trunc); got != 1 {
		t.Errorf("truncated: got %d", got)
	}
}

func TestProbeJPEGWithExif(t *testing.T) {
	dir := t.TempDir()
	base := encodeJPEGBytes(t, solidYCbCr(40, 20, 120, 128, 128), 85)
	p := writeFile(t, dir, "exif6.jpg", withExif(base, buildExifSegment(6, false)))
	info, err := Probe(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Format != "jpeg" || info.Width != 40 || info.Height != 20 || info.Pixels != 800 {
		t.Fatalf("info=%+v", info)
	}
	if info.Orientation != 6 || info.UprightWidth != 20 || info.UprightHeight != 40 {
		t.Fatalf("orientation info=%+v", info)
	}
	if len(info.exifSegment) == 0 {
		t.Fatal("exif segment not captured")
	}
}

// ---------- Process ----------

func makeRedBlueJPEG(t *testing.T, orient uint16) []byte {
	t.Helper()
	// Stored 40x20: left half red, right half blue.
	im := image.NewRGBA(image.Rect(0, 0, 40, 20))
	for y := 0; y < 20; y++ {
		for x := 0; x < 40; x++ {
			if x < 20 {
				im.SetRGBA(x, y, color.RGBA{R: 220, G: 20, B: 20, A: 255})
			} else {
				im.SetRGBA(x, y, color.RGBA{R: 20, G: 20, B: 220, A: 255})
			}
		}
	}
	jpg := encodeJPEGBytes(t, im, 92)
	if orient != 1 {
		jpg = withExif(jpg, buildExifSegment(orient, false))
	}
	return jpg
}

func TestProcessResizeAutoOrient(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "in.jpg", makeRedBlueJPEG(t, 6))
	dst := filepath.Join(dir, "out.jpg")
	res, err := Process(src, dst, Options{MaxEdge: 20, Quality: 85})
	if err != nil {
		t.Fatal(err)
	}
	// Upright source is 20x40 → fit in 20x20 → 10x20.
	if res.Dst.Width != 10 || res.Dst.Height != 20 {
		t.Fatalf("dst dims %dx%d", res.Dst.Width, res.Dst.Height)
	}
	if res.Dst.Orientation != 1 {
		t.Fatalf("dst orientation %d (EXIF should be stripped after auto-orient)", res.Dst.Orientation)
	}
	if !res.Resized || !res.Rotated || res.KeptExif {
		t.Fatalf("flags resized=%v rotated=%v keptExif=%v", res.Resized, res.Rotated, res.KeptExif)
	}
	im := decodeFile(t, dst)
	b := im.Bounds()
	if b.Dx() != 10 || b.Dy() != 20 {
		t.Fatalf("decoded dims %v", b)
	}
	// After 90° CW rotation, original left (red) becomes top; right (blue) bottom.
	top := color.NRGBAModel.Convert(im.At(5, 3)).(color.NRGBA)
	bot := color.NRGBAModel.Convert(im.At(5, 16)).(color.NRGBA)
	if !(top.R > 150 && top.B < 100) {
		t.Errorf("top should be red, got %+v", top)
	}
	if !(bot.B > 150 && bot.R < 100) {
		t.Errorf("bottom should be blue, got %+v", bot)
	}
}

func TestProcessCompressKeepsExif(t *testing.T) {
	dir := t.TempDir()
	srcBytes := makeRedBlueJPEG(t, 6)
	src := writeFile(t, dir, "in.jpg", srcBytes)
	dst := filepath.Join(dir, "out.jpg")
	res, err := Process(src, dst, Options{Quality: 55})
	if err != nil {
		t.Fatal(err)
	}
	if res.Dst.Width != 40 || res.Dst.Height != 20 || res.Dst.Orientation != 6 {
		t.Fatalf("dst info %+v", res.Dst)
	}
	if !res.KeptExif || res.Rotated || res.Resized {
		t.Fatalf("flags %+v", res)
	}
	outBytes, _ := os.ReadFile(dst)
	if !bytes.Contains(outBytes, []byte("Exif\x00\x00")) {
		t.Fatal("output lost EXIF segment")
	}
	if res.DstBytes >= res.SrcBytes {
		t.Errorf("quality 55 should shrink: %d -> %d", res.SrcBytes, res.DstBytes)
	}
	// Stored pixel order must be unchanged: left red, right blue.
	im := decodeFile(t, dst)
	left := color.NRGBAModel.Convert(im.At(8, 10)).(color.NRGBA)
	right := color.NRGBAModel.Convert(im.At(32, 10)).(color.NRGBA)
	if !(left.R > 150 && right.B > 150) {
		t.Errorf("stored pixel order changed: left=%+v right=%+v", left, right)
	}
}

func TestProcessCompressStripExifRotates(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "in.jpg", makeRedBlueJPEG(t, 6))
	dst := filepath.Join(dir, "out.jpg")
	res, err := Process(src, dst, Options{Quality: 85, StripExif: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Dst.Width != 20 || res.Dst.Height != 40 || res.Dst.Orientation != 1 {
		t.Fatalf("dst info %+v", res.Dst)
	}
	if !res.Rotated || res.KeptExif {
		t.Fatalf("flags %+v", res)
	}
	outBytes, _ := os.ReadFile(dst)
	if bytes.Contains(outBytes, []byte("Exif\x00\x00")) {
		t.Fatal("--strip-exif output still contains EXIF")
	}
	im := decodeFile(t, dst)
	top := color.NRGBAModel.Convert(im.At(10, 6)).(color.NRGBA)
	bot := color.NRGBAModel.Convert(im.At(10, 32)).(color.NRGBA)
	if !(top.R > 150 && top.B < 100) || !(bot.B > 150 && bot.R < 100) {
		t.Errorf("not upright: top=%+v bottom=%+v", top, bot)
	}
}

func TestProcessResizeAspectAndNoUpscale(t *testing.T) {
	dir := t.TempDir()
	im := image.NewNRGBA(image.Rect(0, 0, 400, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 400; x++ {
			im.SetNRGBA(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 128, A: 255})
		}
	}
	src := writeFile(t, dir, "in.png", encodePNGBytes(t, im))
	cases := []struct {
		name         string
		opt          Options
		wantW, wantH int
		wantResized  bool
	}{
		{"max100", Options{MaxEdge: 100}, 100, 50, true},
		{"width100", Options{MaxWidth: 100}, 100, 50, true},
		{"height100", Options{MaxHeight: 100}, 200, 100, true},
		{"box100x100", Options{MaxWidth: 100, MaxHeight: 100}, 100, 50, true},
		{"box100x20", Options{MaxWidth: 100, MaxHeight: 20}, 40, 20, true},
		{"exact120x80", Options{MaxWidth: 120, MaxHeight: 80, Exact: true}, 120, 80, true},
		{"noUpscale", Options{MaxEdge: 1000}, 400, 200, false},
		{"upscale", Options{MaxEdge: 800, Upscale: true}, 800, 400, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := filepath.Join(dir, tc.name+".png")
			res, err := Process(src, dst, tc.opt)
			if err != nil {
				t.Fatal(err)
			}
			if res.Dst.Width != tc.wantW || res.Dst.Height != tc.wantH || res.Resized != tc.wantResized {
				t.Fatalf("got %dx%d resized=%v, want %dx%d resized=%v",
					res.Dst.Width, res.Dst.Height, res.Resized, tc.wantW, tc.wantH, tc.wantResized)
			}
		})
	}
}

func TestProcessPNGAlphaAndToJPEG(t *testing.T) {
	dir := t.TempDir()
	im := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			im.SetNRGBA(x, y, color.NRGBA{R: 200, G: uint8(x * 8), B: 50, A: uint8(64 + x*6)})
		}
	}
	src := writeFile(t, dir, "alpha.png", encodePNGBytes(t, im))
	dstPNG := filepath.Join(dir, "small.png")
	res, err := Process(src, dstPNG, Options{MaxEdge: 16, PNGFast: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Dst.Width != 16 || res.Dst.Height != 16 || res.Dst.Format != "png" {
		t.Fatalf("dst %+v", res.Dst)
	}
	out := decodeFile(t, dstPNG)
	if _, ok := out.(*image.NRGBA); !ok {
		t.Fatalf("png output type %T", out)
	}
	c := color.NRGBAModel.Convert(out.At(4, 8)).(color.NRGBA)
	if c.A < 80 || c.A > 220 {
		t.Errorf("alpha not preserved: %+v", c)
	}
	dstJPG := filepath.Join(dir, "small.jpg")
	res2, err := Process(src, dstJPG, Options{MaxEdge: 16, Quality: 80})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Dst.Format != "jpeg" || res2.Dst.Width != 16 || res2.Dst.Height != 16 {
		t.Fatalf("jpg dst %+v", res2.Dst)
	}
}

func TestProcessGrayJPEG(t *testing.T) {
	dir := t.TempDir()
	g := image.NewGray(image.Rect(0, 0, 32, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 32; x++ {
			g.Pix[y*g.Stride+x] = uint8((x*8 + y*4) % 256)
		}
	}
	src := writeFile(t, dir, "gray.jpg", encodeJPEGBytes(t, g, 90))
	dst := filepath.Join(dir, "out.jpg")
	res, err := Process(src, dst, Options{MaxEdge: 16, Quality: 85})
	if err != nil {
		t.Fatal(err)
	}
	if res.Src.Format != "jpeg" || res.Dst.Width != 16 || res.Dst.Height != 12 {
		t.Fatalf("res %+v", res)
	}
	if _, ok := decodeFile(t, dst).(*image.Gray); !ok {
		t.Fatalf("expected gray jpeg output, got %T", decodeFile(t, dst))
	}
}

func TestProcessInPlace(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "in.jpg", makeRedBlueJPEG(t, 1))
	res, err := Process(p, p, Options{MaxEdge: 20, Quality: 85})
	if err != nil {
		t.Fatal(err)
	}
	if res.Dst.Width != 20 || res.Dst.Height != 10 {
		t.Fatalf("in-place resize failed: %+v", res.Dst)
	}
}

func TestProcessErrors(t *testing.T) {
	dir := t.TempDir()
	im := image.NewNRGBA(image.Rect(0, 0, 20, 20))
	src := writeFile(t, dir, "in.png", encodePNGBytes(t, im))
	dst := filepath.Join(dir, "out.png")

	if _, err := Process(src, dst, Options{Quality: 200}); err == nil {
		t.Error("expected quality error")
	}
	if _, err := Process(filepath.Join(dir, "missing.png"), dst, Options{}); err == nil {
		t.Error("expected missing input error")
	}
	if _, err := Process(src, filepath.Join(dir, "noext"), Options{}); err != nil {
		t.Errorf("unknown extension should fall back to source format: %v", err)
	}
	if _, err := Process(src, dst, Options{Format: "webp"}); err == nil {
		t.Error("expected unsupported format error")
	}
	if _, err := Process(src, dst, Options{MaxWidth: 5000, MaxHeight: 5000, Exact: true}); err == nil {
		t.Error("expected output pixel cap error")
	}
	if _, err := Process(src, dst, Options{MaxPixels: 999_999_999}); err == nil {
		t.Error("expected hard pixel cap error")
	}
	bad := writeFile(t, dir, "bad.png", []byte("not an image"))
	if _, err := Probe(bad); err == nil {
		t.Error("expected probe error on garbage")
	}
}

// minimalJPEGHeader builds a header-only JPEG declaring w×h.
func minimalJPEGHeader(w, h int) []byte {
	var b bytes.Buffer
	b.Write([]byte{0xFF, 0xD8})
	b.Write([]byte{0xFF, 0xC0, 0x00, 0x11, 0x08})
	binary.Write(&b, binary.BigEndian, uint16(h))
	binary.Write(&b, binary.BigEndian, uint16(w))
	b.Write([]byte{0x03, 0x01, 0x22, 0x00, 0x02, 0x11, 0x01, 0x03, 0x11, 0x01})
	// Minimal SOS segment so jpeg.DecodeConfig accepts the header.
	b.Write([]byte{0xFF, 0xDA, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3F, 0x00})
	b.Write([]byte{0xFF, 0xD9})
	return b.Bytes()
}

// minimalPNGHeader builds a valid-signature PNG with only an IHDR chunk.
func minimalPNGHeader(w, h uint32) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB
	crc := crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr...))
	binary.Write(&b, binary.BigEndian, uint32(13))
	b.WriteString("IHDR")
	b.Write(ihdr)
	binary.Write(&b, binary.BigEndian, crc)
	return b.Bytes()
}

func TestProcessPixelCapBeforeDecode(t *testing.T) {
	dir := t.TempDir()
	bigJPG := writeFile(t, dir, "huge.jpg", minimalJPEGHeader(20000, 20000))
	if info, err := Probe(bigJPG); err != nil || info.Pixels != 400_000_000 {
		t.Fatalf("probe huge jpeg: info=%+v err=%v", info, err)
	}
	_, err := Process(bigJPG, filepath.Join(dir, "o.jpg"), Options{})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge for JPEG, got %v", err)
	}
	bigPNG := writeFile(t, dir, "huge.png", minimalPNGHeader(9000, 9000))
	if info, err := Probe(bigPNG); err != nil || info.Pixels != 81_000_000 {
		t.Fatalf("probe huge png: info=%+v err=%v", info, err)
	}
	_, err = Process(bigPNG, filepath.Join(dir, "o.png"), Options{})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge for PNG, got %v", err)
	}
	// Raising the cap within the hard limit still rejects a 400MP image.
	_, err = Process(bigJPG, filepath.Join(dir, "o.jpg"), Options{MaxPixels: 15_000_000})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge with raised cap, got %v", err)
	}
}

func TestBatch(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(filepath.Join(in, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	im := image.NewNRGBA(image.Rect(0, 0, 60, 40))
	for y := 0; y < 40; y++ {
		for x := 0; x < 60; x++ {
			im.SetNRGBA(x, y, color.NRGBA{R: 180, G: 90, B: 40, A: 255})
		}
	}
	writeFile(t, in, "a.png", encodePNGBytes(t, im))
	writeFile(t, in, "b.jpg", makeRedBlueJPEG(t, 1))
	writeFile(t, in, "corrupt.jpg", []byte("broken"))
	writeFile(t, in, "note.txt", []byte("ignore me"))
	writeFile(t, filepath.Join(in, "sub"), "c.png", encodePNGBytes(t, im))

	// Non-recursive: 3 files (a.png, b.jpg, corrupt.jpg), txt ignored, sub ignored.
	sum, err := Batch(in, out, Options{MaxEdge: 20, Quality: 80, Format: "jpeg"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total != 3 || sum.OK != 2 || sum.Failed != 1 {
		t.Fatalf("summary total=%d ok=%d failed=%d items=%+v", sum.Total, sum.OK, sum.Failed, sum.Items)
	}
	for _, name := range []string{"a.jpg", "b.jpg"} {
		p := filepath.Join(out, name)
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing output %s: %v", p, err)
		}
		if info, err := Probe(p); err != nil || info.Width > 20 || info.Height > 20 {
			t.Errorf("bad output %s: %+v %v", p, info, err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "note.jpg")); err == nil {
		t.Error("txt file should not be processed")
	}
	if sum.SrcBytes <= 0 || sum.DstBytes <= 0 {
		t.Errorf("byte counters: %d -> %d", sum.SrcBytes, sum.DstBytes)
	}

	// Recursive: adds sub/c.png.
	sum2, err := Batch(in, out, Options{MaxEdge: 20, Format: "png"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if sum2.Total != 4 || sum2.OK != 3 || sum2.Failed != 1 {
		t.Fatalf("recursive summary total=%d ok=%d failed=%d", sum2.Total, sum2.OK, sum2.Failed)
	}
	if _, err := os.Stat(filepath.Join(out, "sub", "c.png")); err != nil {
		t.Errorf("recursive output missing: %v", err)
	}
}

func TestComputeTargetValidation(t *testing.T) {
	if _, _, _, err := computeTarget(100, 100, Options{MaxWidth: 50, MaxHeight: 50, Exact: true}); err != nil {
		t.Errorf("exact with both dims: %v", err)
	}
	if _, _, _, err := computeTarget(100, 100, Options{Exact: true, MaxWidth: 50}); err == nil {
		t.Error("exact without height should fail")
	}
	if _, _, _, err := computeTarget(100, 100, Options{MaxEdge: 99999}); err == nil {
		t.Error("oversized dimension should fail")
	}
	if _, _, _, err := computeTarget(100, 100, Options{MaxWidth: -1}); err == nil {
		t.Error("negative dimension should fail")
	}
}

func TestPeakRSSKB(t *testing.T) {
	// On non-Linux returns 0; on Linux must be > 0 and reasonable.
	v := PeakRSSKB()
	if v < 0 {
		t.Fatalf("negative peak RSS: %d", v)
	}
	if v == 0 {
		t.Skip("not linux / no /proc")
	}
	if v > 4<<20 {
		t.Fatalf("implausible peak RSS: %d kB", v)
	}
}

// ---------- benchmarks ----------

func benchYCbCr12MP() *image.YCbCr {
	const w, h = 4032, 3024
	im := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	for y := 0; y < h; y++ {
		row := im.Y[y*im.YStride:]
		for x := 0; x < w; x++ {
			row[x] = uint8((x*3 + y*5) & 0xFF)
		}
	}
	for i := range im.Cb {
		im.Cb[i] = uint8(100 + i&0x3F)
		im.Cr[i] = uint8(150 + i&0x1F)
	}
	return im
}

func BenchmarkResampleYCbCr12MPTo1920(b *testing.B) {
	src := benchYCbCr12MP()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst := resampleYCbCr(src, 1, 1920, 1440)
		if dst.Rect.Dx() != 1920 {
			b.Fatal("bad dims")
		}
	}
}

func BenchmarkResampleYCbCr12MPTo640(b *testing.B) {
	src := benchYCbCr12MP()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst := resampleYCbCr(src, 1, 640, 480)
		if dst.Rect.Dx() != 640 {
			b.Fatal("bad dims")
		}
	}
}

func BenchmarkResampleYCbCr12MPOrient6To640(b *testing.B) {
	src := benchYCbCr12MP()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst := resampleYCbCr(src, 6, 480, 640)
		if dst.Rect.Dx() != 480 {
			b.Fatal("bad dims")
		}
	}
}
