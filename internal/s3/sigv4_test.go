package s3

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// AWS official SigV4 test vector: "Example: GET Object"
// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
func TestSignAWSOfficialGetObjectVector(t *testing.T) {
	cred := Credentials{
		AccessKey: "AKIAIOSFODNN7EXAMPLE",
		SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Region:    "us-east-1",
		Service:   "s3",
	}
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-9")
	want := "20130524T000000Z"
	Sign(req, sha256Hex(nil), cred, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))

	auth := req.Header.Get("Authorization")
	const wantSig = "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if !strings.Contains(auth, "Signature="+wantSig) {
		t.Fatalf("signature mismatch:\n got: %s\nwant sig: %s", auth, wantSig)
	}
	if req.Header.Get("X-Amz-Date") != want {
		t.Fatalf("X-Amz-Date=%q, want %q", req.Header.Get("X-Amz-Date"), want)
	}
	const wantSignedHeaders = "SignedHeaders=host;range;x-amz-content-sha256;x-amz-date"
	if !strings.Contains(auth, wantSignedHeaders) {
		t.Fatalf("signed headers mismatch: %s", auth)
	}
}

func TestRFC3986Encode(t *testing.T) {
	if got := rfc3986Encode("a b~c/d:é"); got != "a%20b~c%2Fd%3A%C3%A9" {
		t.Fatalf("rfc3986Encode = %q", got)
	}
}

func TestPutObjectStreamsBodyAndSigns(t *testing.T) {
	cred := Credentials{AccessKey: "AK", SecretKey: "SK", Region: "auto", Service: "s3"}
	var gotPath, gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	payload := bytes.Repeat([]byte("nano-backup-"), 4096)
	var body bytes.Buffer
	_, _ = body.Write(payload)
	payloadHash := sha256Hex(payload)

	if err := PutObject(srv.Client(), srv.URL, cred, "backups", "nano/state.json", "application/json", payloadHash, &body); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/backups/nano/state.json" {
		t.Fatalf("path=%q", gotPath)
	}
	if gotBody != string(payload) {
		t.Fatalf("body mismatch: got %d bytes, want %d", len(gotBody), len(payload))
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AK/") || !strings.Contains(gotAuth, "/auto/s3/aws4_request") {
		t.Fatalf("bad authorization: %s", gotAuth)
	}
}

func TestPutObjectUnsignedPayloadAndError(t *testing.T) {
	cred := Credentials{AccessKey: "AK", SecretKey: "SK", Region: "auto"}
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Amz-Content-Sha256"); got != UnsignedPayload {
			t.Errorf("payload hash = %q, want %q", got, UnsignedPayload)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()

	if err := PutObject(srv.Client(), srv.URL, cred, "b", "k", "", UnsignedPayload, strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	status = http.StatusForbidden
	if err := PutObject(srv.Client(), srv.URL, cred, "b", "k", "", UnsignedPayload, strings.NewReader("data")); err == nil {
		t.Fatal("expected error on HTTP 403")
	}
}
