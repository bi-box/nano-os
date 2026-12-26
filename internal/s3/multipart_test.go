package s3

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
)

func TestUploadStreamSingleAndMultipart(t *testing.T) {
	var mu sync.Mutex
	var putBody []byte
	parts := map[int][]byte{}
	completed := false
	aborted := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-123</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut && q.Get("uploadId") == "up-123":
			pn, _ := strconv.Atoi(q.Get("partNumber"))
			b, _ := io.ReadAll(r.Body)
			parts[pn] = b
			w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, pn))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && q.Get("uploadId") == "up-123":
			var req completeMultipartReq
			_ = xml.NewDecoder(r.Body).Decode(&req)
			if len(req.Parts) != len(parts) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			completed = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult/>`))
		case r.Method == http.MethodDelete && q.Get("uploadId") == "up-123":
			aborted = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut:
			putBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	creds := Credentials{AccessKey: "AK", SecretKey: "SK", Region: "auto"}

	// 1. Small stream -> single PutObject.
	small := []byte("hello-single-put")
	n, err := UploadStream(context.Background(), StreamOptions{
		Endpoint: srv.URL, Bucket: "bk", Key: "small.bin",
		Creds: creds, PartSize: 64, Client: srv.Client(),
	}, bytes.NewReader(small))
	if err != nil || n != int64(len(small)) || !bytes.Equal(putBody, small) {
		t.Fatalf("small upload failed: n=%d err=%v body=%q", n, err, putBody)
	}

	// 2. Large stream -> 3 multipart chunks (64 + 64 + 17 = 145 bytes).
	big := make([]byte, 145)
	_, _ = rand.Read(big)
	var lastProg int64
	n, err = UploadStream(context.Background(), StreamOptions{
		Endpoint: srv.URL, Bucket: "bk", Key: "big.bin",
		Creds: creds, PartSize: 64, Client: srv.Client(),
		OnProgress: func(u int64) { lastProg = u },
	}, bytes.NewReader(big))
	if err != nil || n != 145 || lastProg != 145 || !completed || aborted {
		t.Fatalf("multipart failed: n=%d prog=%d completed=%v aborted=%v err=%v", n, lastProg, completed, aborted, err)
	}
	var joined []byte
	for i := 1; i <= 3; i++ {
		joined = append(joined, parts[i]...)
	}
	if !bytes.Equal(joined, big) {
		t.Fatal("reassembled multipart payload mismatch")
	}
}
