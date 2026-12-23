// Package s3 implements a minimal, zero-dependency AWS Signature Version 4
// signer and streaming object upload for S3-compatible object storage
// (AWS S3, Cloudflare R2, Backblaze B2). It exists to back NanoEngine's
// scheduled encrypted backup feature without pulling in any SDK (~MBs of heap).
package s3

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Credentials holds the S3-compatible access key pair and endpoint region.
// For Cloudflare R2, Region is "auto"; for Backblaze B2, use the bucket region.
type Credentials struct {
	AccessKey string
	SecretKey string
	Region    string
	Service   string // defaults to "s3"
}

// UnsignedPayload can be passed as payloadHash to Sign for streaming uploads
// where the body size/hash cannot be known upfront. S3-compatible services
// accept it over HTTPS and skip payload-integrity signing (TLS still protects
// the bytes in transit), keeping peak memory O(1) regardless of object size.
const UnsignedPayload = "UNSIGNED-PAYLOAD"

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

// rfc3986Encode escapes a string per AWS SigV4 rules: unreserved characters
// A-Z a-z 0-9 - _ . ~ are left intact, everything else is %XX uppercase.
// Unlike url.QueryEscape, spaces become %20 (not '+').
func rfc3986Encode(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		}
	}
	return b.String()
}

func canonicalQueryString(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(rfc3986Encode(k))
			b.WriteByte('=')
			b.WriteString(rfc3986Encode(v))
		}
	}
	return b.String()
}

func canonicalURI(u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		return "/"
	}
	return p
}

// Sign applies AWS Signature Version 4 to req in place, setting X-Amz-Date,
// X-Amz-Content-Sha256 and Authorization. payloadHash is either the lowercase
// hex SHA-256 of the request body or UnsignedPayload.
func Sign(req *http.Request, payloadHash string, cred Credentials, now time.Time) {
	if cred.Service == "" {
		cred.Service = "s3"
	}
	if payloadHash == "" {
		payloadHash = UnsignedPayload
	}
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}

	// Sign host plus all headers except hop-by-hop / volatile ones. Values are
	// trimmed and internal whitespace runs collapsed to one space per SigV4.
	headers := map[string]string{}
	headers["host"] = host
	for k, vals := range req.Header {
		lk := strings.ToLower(k)
		switch lk {
		case "authorization", "user-agent", "content-length", "connection", "expect", "x-amzn-trace-id":
			continue
		}
		joined := strings.Join(vals, ",")
		fields := strings.Fields(strings.TrimSpace(joined))
		headers[lk] = strings.Join(fields, " ")
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)

	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(headers[k])
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(names, ";")

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL),
		canonicalQueryString(req.URL.Query()),
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, cred.Region, cred.Service)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalReq)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+cred.SecretKey), dateStamp)
	kRegion := hmacSHA256(kDate, cred.Region)
	kService := hmacSHA256(kRegion, cred.Service)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		cred.AccessKey, scope, signedHeaders, signature,
	))
}

// PutObject streams body to an S3-compatible endpoint with SigV4 signing.
// payloadHash should be the hex SHA-256 of body (compute in a first pass if the
// body is a local file) or UnsignedPayload for a single-pass constant-memory
// upload. Caller is responsible for using an https:// endpoint when passing
// UnsignedPayload.
func PutObject(client *http.Client, endpoint string, cred Credentials, bucket, key, contentType, payloadHash string, body io.Reader) error {
	if client == nil {
		client = http.DefaultClient
	}
	if payloadHash == "" {
		payloadHash = UnsignedPayload
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	// Path-style (<endpoint>/<bucket>/<key>) works uniformly on AWS S3, R2, B2
	// and MinIO; virtual-host style would require wildcard DNS for custom endpoints.
	base := strings.TrimSuffix(u.Path, "/")
	u.Path = base + "/" + strings.Trim(bucket, "/") + "/" + strings.TrimPrefix(key, "/")

	req, err := http.NewRequest(http.MethodPut, u.String(), body)
	if err != nil {
		return err
	}
	// net/http only auto-populates ContentLength for bytes.Reader/Buffer/StringReader,
	// not *os.File. Set it explicitly so S3-compatible servers get a known length.
	if f, ok := body.(*os.File); ok {
		if st, serr := f.Stat(); serr == nil {
			req.ContentLength = st.Size()
		}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	Sign(req, payloadHash, cred, time.Now())
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3: PUT %s returned HTTP %d", key, resp.StatusCode)
	}
	return nil
}
