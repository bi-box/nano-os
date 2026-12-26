package dl

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"nano/internal/core"
)

const (
	hlsMaxPlaylistBytes = 2 << 20  // 2 MiB hard cap on m3u8 text
	hlsMaxSegmentBytes  = 64 << 20 // 64 MiB hard cap per segment
	hlsLiveMaxIdlePolls = 6
)

func isHLSURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	p := strings.ToLower(u.Path)
	return strings.HasSuffix(p, ".m3u8") || strings.HasSuffix(p, ".m3u")
}

type hlsVariant struct {
	URL        string
	Bandwidth  int
	Resolution string
	Codecs     string
}

type hlsKey struct {
	Method string
	URI    string
	IV     []byte
}

type hlsSegment struct {
	Seq      uint64
	URL      string
	Duration float64
	Key      *hlsKey
}

type hlsPlaylist struct {
	IsMaster       bool
	Variants       []hlsVariant
	TargetDuration float64
	MediaSequence  uint64
	EndList        bool
	Segments       []hlsSegment
}

func resolveHLSRef(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return base.ResolveReference(u).String()
}

func parseHLSAttrs(s string) map[string]string {
	out := map[string]string{}
	i := 0
	n := len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == ',' || s[i] == '\t') {
			i++
		}
		ks := i
		for i < n && s[i] != '=' && s[i] != ',' {
			i++
		}
		if i >= n || s[i] != '=' {
			break
		}
		key := strings.ToUpper(strings.TrimSpace(s[ks:i]))
		i++ // skip '='
		var val string
		if i < n && s[i] == '"' {
			i++
			vs := i
			for i < n && s[i] != '"' {
				i++
			}
			val = s[vs:i]
			if i < n {
				i++
			}
		} else {
			vs := i
			for i < n && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[vs:i])
		}
		if key != "" {
			out[key] = val
		}
	}
	return out
}

func parseM3U8(baseURL string, body []byte) (*hlsPlaylist, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	pl := &hlsPlaylist{TargetDuration: 4}
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	sc.Buffer(make([]byte, 4096), 256*1024)

	var pendingVar *hlsVariant
	var pendingDur float64 = -1
	var curKey *hlsKey
	var seq uint64
	sawHeader := false

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if line == "#EXTM3U" {
			sawHeader = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			switch {
			case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
				pl.IsMaster = true
				attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
				bw, _ := strconv.Atoi(attrs["BANDWIDTH"])
				pendingVar = &hlsVariant{
					Bandwidth:  bw,
					Resolution: attrs["RESOLUTION"],
					Codecs:     attrs["CODECS"],
				}
			case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
				if v, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")), 10, 64); err == nil {
					pl.MediaSequence = v
					seq = v
				}
			case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
				if v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:")), 64); err == nil && v > 0 {
					pl.TargetDuration = v
				}
			case strings.HasPrefix(line, "#EXT-X-KEY:"):
				attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-KEY:"))
				method := strings.ToUpper(attrs["METHOD"])
				if method == "" || method == "NONE" {
					curKey = nil
				} else {
					k := &hlsKey{Method: method, URI: resolveHLSRef(base, attrs["URI"])}
					if ivHex := strings.TrimPrefix(strings.TrimPrefix(attrs["IV"], "0x"), "0X"); ivHex != "" {
						if b, err := hex.DecodeString(ivHex); err == nil && len(b) == 16 {
							k.IV = b
						}
					}
					curKey = k
				}
			case strings.HasPrefix(line, "#EXTINF:"):
				rest := strings.TrimPrefix(line, "#EXTINF:")
				if comma := strings.IndexByte(rest, ','); comma >= 0 {
					rest = rest[:comma]
				}
				if v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64); err == nil && v >= 0 {
					pendingDur = v
				}
			case line == "#EXT-X-ENDLIST":
				pl.EndList = true
			}
			continue
		}

		refURL := resolveHLSRef(base, line)
		if pendingVar != nil {
			pendingVar.URL = refURL
			pl.Variants = append(pl.Variants, *pendingVar)
			pendingVar = nil
			continue
		}
		if pendingDur >= 0 {
			pl.Segments = append(pl.Segments, hlsSegment{
				Seq:      seq,
				URL:      refURL,
				Duration: pendingDur,
				Key:      curKey,
			})
			seq++
			pendingDur = -1
		}
	}
	if !sawHeader && len(pl.Variants) == 0 && len(pl.Segments) == 0 {
		return nil, errors.New("not a valid M3U8 playlist")
	}
	return pl, nil
}

func (s *Service) parseHLS(ctx context.Context, rawURL string) (*MediaInfo, error) {
	client, err := s.client(false)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch m3u8: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("m3u8 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, hlsMaxPlaylistBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > hlsMaxPlaylistBytes {
		return nil, errors.New("m3u8 playlist exceeds 2 MiB limit")
	}
	finalURL := resp.Request.URL.String()
	pl, err := parseM3U8(finalURL, body)
	if err != nil {
		return nil, err
	}

	baseName := "hls-stream"
	if u, err := url.Parse(finalURL); err == nil {
		if b := strings.TrimSuffix(path.Base(u.Path), path.Ext(u.Path)); b != "" && b != "/" && b != "." {
			baseName = core.SanitizeFilename(b, 80)
		}
	}

	hdr := http.Header{"User-Agent": {browserUA}}
	info := &MediaInfo{
		Site:    "hls",
		ID:      baseName,
		PageURL: finalURL,
		Title:   baseName,
		plans:   map[string]optionPlan{},
	}

	if pl.IsMaster && len(pl.Variants) > 0 {
		for idx, v := range pl.Variants {
			id := fmt.Sprintf("hls:%d", idx)
			label := "HLS 流"
			if v.Resolution != "" {
				label = "HLS " + v.Resolution
			}
			if v.Bandwidth > 0 {
				label += fmt.Sprintf(" (%d kbps)", v.Bandwidth/1000)
			}
			fname := core.SanitizeFilename(fmt.Sprintf("%s_%s.ts", baseName, v.Resolution), 140)
			if v.Resolution == "" {
				fname = core.SanitizeFilename(fmt.Sprintf("%s_%d.ts", baseName, idx), 140)
			}
			info.Options = append(info.Options, Option{
				ID: id, Label: label, Kind: "hls", Ext: "ts", Codec: v.Codecs, Note: "无损流式 TS 录制/直传",
			})
			info.plans[id] = optionPlan{
				hlsURL:      v.URL,
				headers:     hdr,
				filename:    fname,
				ext:         "ts",
				contentType: "video/mp2t",
			}
		}
		return info, nil
	}

	var totalDur float64
	for _, seg := range pl.Segments {
		totalDur += seg.Duration
	}
	info.DurationSec = int64(totalDur)
	note := "HLS 点播流式拼接 (.ts)"
	if !pl.EndList {
		note = "HLS 直播实时录制 (.ts，取消/停止即结束)"
	}
	info.Options = []Option{{
		ID: "hls:main", Label: "HLS 主流 (.ts)", Kind: "hls", Ext: "ts", Note: note,
	}}
	info.plans["hls:main"] = optionPlan{
		hlsURL:      finalURL,
		headers:     hdr,
		filename:    core.SanitizeFilename(baseName+".ts", 140),
		ext:         "ts",
		contentType: "video/mp2t",
	}
	return info, nil
}

// streamHLS fetches media playlist segments sequentially (re-polling for live streams),
// decrypts AES-128 segments on the fly, and writes MPEG-TS bytes directly to w with flat RAM.
func (s *Service) streamHLS(ctx context.Context, client *http.Client, playlistURL string, hdr http.Header, w io.Writer) (int64, error) {
	var total int64
	seen := map[string]struct{}{}
	seenOrder := make([]string, 0, 256)
	keyCache := map[string][]byte{}
	copyBuf := make([]byte, 32*1024)
	idlePolls := 0

	markSeen := func(k string) bool {
		if _, ok := seen[k]; ok {
			return false
		}
		seen[k] = struct{}{}
		seenOrder = append(seenOrder, k)
		if len(seenOrder) > 512 {
			delete(seen, seenOrder[0])
			seenOrder = seenOrder[1:]
		}
		return true
	}

	fetchKey := func(uri string) ([]byte, error) {
		if b, ok := keyCache[uri]; ok {
			return b, nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
		if err != nil {
			return nil, err
		}
		req.Header = hdr.Clone()
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("hls key HTTP %d", resp.StatusCode)
		}
		kb, err := io.ReadAll(io.LimitReader(resp.Body, 64))
		if err != nil {
			return nil, err
		}
		if len(kb) != 16 {
			return nil, fmt.Errorf("hls key length %d != 16", len(kb))
		}
		keyCache[uri] = kb
		return kb, nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, playlistURL, nil)
		if err != nil {
			return total, err
		}
		req.Header = hdr.Clone()
		resp, err := client.Do(req)
		if err != nil {
			return total, fmt.Errorf("fetch hls playlist: %w", err)
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, hlsMaxPlaylistBytes))
		finalURL := resp.Request.URL.String()
		st := resp.StatusCode
		resp.Body.Close()
		if rerr != nil {
			return total, rerr
		}
		if st != http.StatusOK {
			return total, fmt.Errorf("hls playlist HTTP %d", st)
		}
		pl, err := parseM3U8(finalURL, body)
		if err != nil {
			return total, err
		}
		if pl.IsMaster && len(pl.Variants) > 0 {
			playlistURL = pl.Variants[0].URL
			continue
		}

		newCount := 0
		for _, seg := range pl.Segments {
			dedupKey := fmt.Sprintf("%d|%s", seg.Seq, seg.URL)
			if !markSeen(dedupKey) {
				continue
			}
			newCount++
			n, err := streamHLSSegment(ctx, client, seg, hdr, fetchKey, copyBuf, w)
			total += n
			if err != nil {
				return total, err
			}
		}

		if pl.EndList {
			return total, nil
		}
		if newCount == 0 {
			idlePolls++
			if idlePolls >= hlsLiveMaxIdlePolls {
				return total, nil
			}
		} else {
			idlePolls = 0
		}
		waitSec := pl.TargetDuration / 2
		if waitSec < 1 {
			waitSec = 1
		}
		if waitSec > 5 {
			waitSec = 5
		}
		timer := time.NewTimer(time.Duration(waitSec * float64(time.Second)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return total, ctx.Err()
		case <-timer.C:
		}
	}
}

func streamHLSSegment(ctx context.Context, client *http.Client, seg hlsSegment, hdr http.Header,
	fetchKey func(string) ([]byte, error), copyBuf []byte, w io.Writer) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, seg.URL, nil)
	if err != nil {
		return 0, err
	}
	req.Header = hdr.Clone()
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("hls seg %d: %w", seg.Seq, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("hls seg %d HTTP %d", seg.Seq, resp.StatusCode)
	}

	lim := io.LimitReader(resp.Body, hlsMaxSegmentBytes)
	if seg.Key == nil || seg.Key.Method == "NONE" {
		return io.CopyBuffer(w, lim, copyBuf)
	}
	if seg.Key.Method != "AES-128" {
		return 0, fmt.Errorf("unsupported HLS encryption method %q", seg.Key.Method)
	}
	keyBytes, err := fetchKey(seg.Key.URI)
	if err != nil {
		return 0, err
	}
	iv := seg.Key.IV
	if len(iv) != 16 {
		iv = make([]byte, 16)
		binary.BigEndian.PutUint64(iv[8:], seg.Seq)
	}
	block, err := aes.NewCipher(keyBytes)
	if err != nil {
		return 0, err
	}
	return decryptCBCStream(cipher.NewCBCDecrypter(block, iv), lim, w)
}

// decryptCBCStream decrypts an AES-128-CBC stream in fixed 32 KiB chunks and strips PKCS#7 padding
// on the final block without loading the entire segment into memory.
func decryptCBCStream(dec cipher.BlockMode, r io.Reader, w io.Writer) (int64, error) {
	const chunkSize = 32 * 1024 // multiple of 16
	in := make([]byte, chunkSize+16)
	var carry [16]byte
	haveCarry := false
	var pending []byte
	var written int64

	for {
		n, err := r.Read(in[len(pending):chunkSize])
		buf := append(pending, in[len(pending):len(pending)+n]...)
		fullBlocks := (len(buf) / 16) * 16
		pending = append(pending[:0], buf[fullBlocks:]...)

		if fullBlocks > 0 {
			if haveCarry {
				nw, werr := w.Write(carry[:])
				written += int64(nw)
				if werr != nil {
					return written, werr
				}
			}
			plain := buf[:fullBlocks]
			dec.CryptBlocks(plain, plain)
			// Hold back the last 16 bytes so we can unpad on EOF.
			copy(carry[:], plain[fullBlocks-16:fullBlocks])
			haveCarry = true
			if fullBlocks > 16 {
				nw, werr := w.Write(plain[:fullBlocks-16])
				written += int64(nw)
				if werr != nil {
					return written, werr
				}
			}
		}

		if err == io.EOF {
			if len(pending) != 0 {
				return written, errors.New("hls AES-128 segment not aligned to 16-byte block")
			}
			if haveCarry {
				pad := int(carry[15])
				if pad >= 1 && pad <= 16 {
					valid := true
					for i := 16 - pad; i < 16; i++ {
						if carry[i] != byte(pad) {
							valid = false
							break
						}
					}
					if valid {
						nw, werr := w.Write(carry[:16-pad])
						written += int64(nw)
						return written, werr
					}
				}
				nw, werr := w.Write(carry[:])
				written += int64(nw)
				return written, werr
			}
			return written, nil
		}
		if err != nil {
			return written, err
		}
	}
}
