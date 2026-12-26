package dl

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"nano/internal/s3"
)

func encryptAES128CBC(key, iv, plain []byte) []byte {
	pad := 16 - (len(plain) % 16)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, _ := aes.NewCipher(key)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out
}

func TestHLSMasterAndAES128VODAndPushWebDAVS3(t *testing.T) {
	aesKey := []byte("0123456789abcdef")
	seg0Plain := bytes.Repeat([]byte("TS-SEG-0-PAYLOAD!"), 200)
	seg1Plain := bytes.Repeat([]byte("TS-SEG-1-SECRET!!"), 200)
	iv0 := make([]byte, 16)
	binary.BigEndian.PutUint64(iv0[8:], 10)
	iv1 := make([]byte, 16)
	binary.BigEndian.PutUint64(iv1[8:], 11)
	seg0Enc := encryptAES128CBC(aesKey, iv0, seg0Plain)
	seg1Enc := encryptAES128CBC(aesKey, iv1, seg1Plain)
	expected := append(append([]byte(nil), seg0Plain...), seg1Plain...)

	var mu sync.Mutex
	var davGot []byte
	var davUser, davPass string
	s3Parts := map[int][]byte{}
	s3Done := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=1280x720\nmedia.m3u8\n"))
		case "/media.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXTINF:4.0,\nseg0.ts\n#EXTINF:4.0,\nseg1.ts\n#EXT-X-ENDLIST\n"))
		case "/key.bin":
			_, _ = w.Write(aesKey)
		case "/seg0.ts":
			_, _ = w.Write(seg0Enc)
		case "/seg1.ts":
			_, _ = w.Write(seg1Enc)
		default:
			if r.Method == http.MethodPut && bytes.HasPrefix([]byte(r.URL.Path), []byte("/dav/")) {
				u, p, _ := r.BasicAuth()
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				davGot, davUser, davPass = b, u, p
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				return
			}
			// Mock S3 bucket /bk/...
			q := r.URL.Query()
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodPost && q.Has("uploads"):
				_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>u1</UploadId></InitiateMultipartUploadResult>`))
			case r.Method == http.MethodPut && q.Get("uploadId") == "u1":
				pn, _ := strconv.Atoi(q.Get("partNumber"))
				b, _ := io.ReadAll(r.Body)
				s3Parts[pn] = b
				w.Header().Set("ETag", fmt.Sprintf(`"e%d"`, pn))
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodPost && q.Get("uploadId") == "u1":
				var cm struct {
					Parts []struct{ PartNumber int } `xml:"Part"`
				}
				_ = xml.NewDecoder(r.Body).Decode(&cm)
				s3Done = true
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}
	}))
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	info, err := svc.Parse(context.Background(), srv.URL+"/master.m3u8")
	if err != nil {
		t.Fatalf("Parse master m3u8 failed: %v", err)
	}
	if info.Site != "hls" || len(info.Options) != 1 || info.Options[0].ID != "hls:0" {
		t.Fatalf("unexpected HLS info: %+v", info)
	}

	// 1. Direct decrypted stream matches plaintext.
	sp, err := svc.OpenStream(context.Background(), srv.URL+"/master.m3u8", "hls:0", "")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	n, err := sp.Stream(context.Background(), &out)
	if err != nil || n != int64(len(expected)) || !bytes.Equal(out.Bytes(), expected) {
		t.Fatalf("HLS decrypt mismatch: n=%d want=%d err=%v", n, len(expected), err)
	}

	// 2. Zero-disk WebDAV push of encrypted HLS stream.
	res, err := svc.PushWebDAV(context.Background(), srv.URL+"/master.m3u8", "hls:0",
		WebDAVConfig{Endpoint: srv.URL + "/dav", Username: "alice", Password: "pw"}, "demo.ts", nil)
	if err != nil || res.Bytes != int64(len(expected)) {
		t.Fatalf("PushWebDAV failed: res=%+v err=%v", res, err)
	}
	if davUser != "alice" || davPass != "pw" || !bytes.Equal(davGot, expected) {
		t.Fatalf("WebDAV payload/auth mismatch: user=%s len=%d", davUser, len(davGot))
	}

	// 3. Zero-disk S3 Multipart push of encrypted HLS stream (2 KiB part size triggers multipart).
	s3Res, err := svc.PushS3(context.Background(), srv.URL+"/master.m3u8", "hls:0",
		s3.Target{Endpoint: srv.URL, Bucket: "bk", Region: "auto", AccessKey: "AK", SecretKey: "SK", Prefix: "nano"},
		"demo.ts", 2048, nil)
	if err != nil || s3Res.Bytes != int64(len(expected)) || !s3Done {
		t.Fatalf("PushS3 failed: res=%+v done=%v err=%v", s3Res, s3Done, err)
	}
	var joined []byte
	for i := 1; i <= len(s3Parts); i++ {
		joined = append(joined, s3Parts[i]...)
	}
	if !bytes.Equal(joined, expected) {
		t.Fatalf("S3 multipart HLS payload mismatch: got %d want %d", len(joined), len(expected))
	}
}
