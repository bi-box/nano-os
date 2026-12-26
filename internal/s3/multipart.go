package s3

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DefaultMultipartSize is the minimum non-final part size accepted by AWS S3 / R2 / B2 (5 MiB).
// UploadStream reuses a single buffer of this size so peak memory stays flat regardless of stream size.
const DefaultMultipartSize = 5 << 20

// StreamOptions configures zero-disk streaming upload to S3-compatible object storage.
type StreamOptions struct {
	Endpoint    string
	Bucket      string
	Key         string
	ContentType string
	Creds       Credentials
	PartSize    int // defaults to DefaultMultipartSize (5 MiB); tests may use smaller values
	Client      *http.Client
	Now         func() time.Time
	OnProgress  func(uploadedBytes int64)
}

type initMultipartResp struct {
	UploadID string `xml:"UploadId"`
}

type completePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

type completeMultipartReq struct {
	XMLName xml.Name       `xml:"CompleteMultipartUpload"`
	Parts   []completePart `xml:"Part"`
}

// UploadStream streams an arbitrary-length io.Reader into S3 without writing to local disk.
// - If total bytes <= PartSize, performs a single signed PutObject (1 round-trip).
// - If larger, initiates S3 Multipart Upload, reuses one fixed PartSize buffer to upload
//   sequential parts, and completes (or aborts on error) so no orphan parts remain.
func UploadStream(ctx context.Context, opts StreamOptions, r io.Reader) (int64, error) {
	if opts.PartSize <= 0 {
		opts.PartSize = DefaultMultipartSize
	}
	if opts.ContentType == "" {
		opts.ContentType = "application/octet-stream"
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	buf := make([]byte, opts.PartSize)
	n, err := readFullOrEOF(r, buf)
	if err != nil {
		return 0, err
	}
	// Small object fast path: fits in a single buffer -> plain PutObject.
	baseURL := buildObjectURL(opts.Endpoint, opts.Bucket, opts.Key)
	if n < opts.PartSize {
		data := buf[:n]
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, baseURL, bytes.NewReader(data))
		if err != nil {
			return 0, err
		}
		req.ContentLength = int64(len(data))
		req.Header.Set("Content-Type", opts.ContentType)
		Sign(req, sha256Hex(data), opts.Creds, nowFn())
		resp, err := client.Do(req)
		if err != nil {
			return 0, fmt.Errorf("s3 put %s: %w", opts.Key, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return 0, fmt.Errorf("s3 put %s HTTP %d: %s", opts.Key, resp.StatusCode, strings.TrimSpace(string(msg)))
		}
		if opts.OnProgress != nil {
			opts.OnProgress(int64(len(data)))
		}
		return int64(len(data)), nil
	}

	// Large object streaming path: initiate multipart upload.
	uploadID, err := initMultipart(ctx, client, baseURL, opts.ContentType, opts.Creds, nowFn)
	if err != nil {
		return 0, err
	}

	var parts []completePart
	var total int64
	abort := func() {
		actx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = abortMultipart(actx, client, baseURL, uploadID, opts.Creds, nowFn)
	}

	partNum := 1
	for {
		chunk := buf[:n]
		etag, err := uploadPart(ctx, client, baseURL, uploadID, partNum, chunk, opts.Creds, nowFn)
		if err != nil {
			abort()
			return total, err
		}
		parts = append(parts, completePart{PartNumber: partNum, ETag: etag})
		total += int64(len(chunk))
		if opts.OnProgress != nil {
			opts.OnProgress(total)
		}
		if n < opts.PartSize {
			break
		}
		partNum++
		n, err = readFullOrEOF(r, buf)
		if err != nil {
			abort()
			return total, err
		}
		if n == 0 {
			break
		}
	}

	if err := completeMultipart(ctx, client, baseURL, uploadID, parts, opts.Creds, nowFn); err != nil {
		abort()
		return total, err
	}
	return total, nil
}

func buildObjectURL(endpoint, bucket, key string) string {
	ep := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	return ep + "/" + strings.Trim(bucket, "/") + "/" + strings.TrimPrefix(key, "/")
}

func readFullOrEOF(r io.Reader, buf []byte) (int, error) {
	var total int
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func initMultipart(ctx context.Context, client *http.Client, baseURL, ctype string, creds Credentials, nowFn func() time.Time) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"?uploads=", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", ctype)
	Sign(req, sha256Hex(nil), creds, nowFn())
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("s3 init multipart: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("s3 init multipart HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out initMultipartResp
	if err := xml.Unmarshal(body, &out); err != nil || out.UploadID == "" {
		return "", fmt.Errorf("s3 init multipart: missing UploadId in response")
	}
	return out.UploadID, nil
}

func uploadPart(ctx context.Context, client *http.Client, baseURL, uploadID string, partNum int, data []byte, creds Credentials, nowFn func() time.Time) (string, error) {
	u := baseURL + "?partNumber=" + strconv.Itoa(partNum) + "&uploadId=" + rfc3986Encode(uploadID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.ContentLength = int64(len(data))
	Sign(req, sha256Hex(data), creds, nowFn())
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("s3 upload part %d: %w", partNum, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("s3 upload part %d HTTP %d: %s", partNum, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	if etag == "" {
		etag = `"` + sha256Hex(data)[:32] + `"`
	}
	return etag, nil
}

func completeMultipart(ctx context.Context, client *http.Client, baseURL, uploadID string, parts []completePart, creds Credentials, nowFn func() time.Time) error {
	payload, err := xml.Marshal(completeMultipartReq{Parts: parts})
	if err != nil {
		return err
	}
	u := baseURL + "?uploadId=" + rfc3986Encode(uploadID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Content-Type", "application/xml")
	Sign(req, sha256Hex(payload), creds, nowFn())
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("s3 complete multipart: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3 complete multipart HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func abortMultipart(ctx context.Context, client *http.Client, baseURL, uploadID string, creds Credentials, nowFn func() time.Time) error {
	u := baseURL + "?uploadId=" + rfc3986Encode(uploadID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	Sign(req, sha256Hex(nil), creds, nowFn())
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}
