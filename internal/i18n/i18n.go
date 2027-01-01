package i18n

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	ZH = "zh"
	EN = "en"

	CookieName = "nano_lang"
	HeaderName = "X-Nano-Lang"
)

type ctxKey struct{}

// Normalize maps language identifiers to "en", "zh", or "" (auto/unset).
func Normalize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || s == "auto" || s == "default" {
		return ""
	}
	if s == "en" || strings.HasPrefix(s, "en-") || strings.HasPrefix(s, "en_") || s == "english" {
		return EN
	}
	if s == "zh" || strings.HasPrefix(s, "zh-") || strings.HasPrefix(s, "zh_") || s == "chinese" || s == "cn" {
		return ZH
	}
	return ""
}

// IsEN reports whether lang resolves to English.
func IsEN(lang string) bool {
	return Normalize(lang) == EN
}

// Pick returns en when lang is English, otherwise zh.
func Pick(lang, zh, en string) string {
	if IsEN(lang) {
		return en
	}
	return zh
}

// WithLang attaches a normalized language code ("en" or "zh") to ctx.
func WithLang(ctx context.Context, lang string) context.Context {
	l := Normalize(lang)
	if l == "" {
		l = ZH
	}
	return context.WithValue(ctx, ctxKey{}, l)
}

// LangFromContext retrieves the language from ctx (defaults to "zh").
func LangFromContext(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(ctxKey{}).(string); ok && v != "" {
			return v
		}
	}
	return ZH
}

// FromAcceptLanguage resolves an HTTP Accept-Language header.
// Returns "" when absent, "zh" when Chinese is preferred, or "en" for any other explicit locale.
func FromAcceptLanguage(hdr string) string {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" {
		return ""
	}
	bestTag := ""
	bestQ := -1.0
	for _, part := range strings.Split(hdr, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		tag := part
		q := 1.0
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			tag = strings.TrimSpace(part[:semi])
			for _, param := range strings.Split(part[semi+1:], ";") {
				param = strings.TrimSpace(param)
				if strings.HasPrefix(param, "q=") {
					if v, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64); err == nil {
						q = v
					}
				}
			}
		}
		if tag == "" || tag == "*" || q <= 0 {
			continue
		}
		if q > bestQ {
			bestQ = q
			bestTag = strings.ToLower(tag)
		}
	}
	if bestTag == "" {
		return ""
	}
	if strings.HasPrefix(bestTag, "zh") {
		return ZH
	}
	return EN
}

// LoadFile reads the persisted language from <dataDir>/lang ("en", "zh", or "").
func LoadFile(dataDir string) string {
	if dataDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(dataDir, "lang"))
	if err != nil {
		return ""
	}
	return Normalize(string(b))
}

// SaveFile atomically writes <dataDir>/lang so Go, C Core, wake, CLI, and TG Bot share the same language.
// Passing "" removes the file (back to auto).
func SaveFile(dataDir, lang string) error {
	if dataDir == "" {
		return nil
	}
	p := filepath.Join(dataDir, "lang")
	l := Normalize(lang)
	if l == "" {
		err := os.Remove(p)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(l+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// ServerLang resolves the server-side persisted/configured language (<dataDir>/lang > NANO_LANG).
// Returns "" when unset (callers default to "zh" for backward compatibility).
func ServerLang(dataDir string) string {
	if l := LoadFile(dataDir); l != "" {
		return l
	}
	if l := Normalize(os.Getenv("NANO_LANG")); l != "" {
		return l
	}
	return ""
}

// CLILang resolves language for CLI commands (override > NANO_LANG > <dataDir>/lang > LC_ALL/LC_MESSAGES/LANG).
func CLILang(override, dataDir string) string {
	if l := Normalize(override); l != "" {
		return l
	}
	if l := Normalize(os.Getenv("NANO_LANG")); l != "" {
		return l
	}
	if l := LoadFile(dataDir); l != "" {
		return l
	}
	for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		v := strings.TrimSpace(os.Getenv(k))
		if v == "" || v == "C" || v == "POSIX" {
			continue
		}
		if dot := strings.IndexByte(v, '.'); dot >= 0 {
			v = v[:dot]
		}
		if l := Normalize(v); l != "" {
			return l
		}
	}
	return ZH
}

// FromRequest resolves the effective language ("en" or "zh") for an HTTP request.
// Priority: ?lang= > X-Nano-Lang > Cookie nano_lang > settingLang > NANO_LANG/<data>/lang > Accept-Language > zh.
func FromRequest(r *http.Request, dataDir, settingLang string) string {
	if r != nil {
		if q := Normalize(r.URL.Query().Get("lang")); q != "" {
			return q
		}
		if h := Normalize(r.Header.Get(HeaderName)); h != "" {
			return h
		}
		if c, err := r.Cookie(CookieName); err == nil {
			if l := Normalize(c.Value); l != "" {
				return l
			}
		}
	}
	if l := Normalize(settingLang); l != "" {
		return l
	}
	if l := ServerLang(dataDir); l != "" {
		return l
	}
	if r != nil {
		if l := FromAcceptLanguage(r.Header.Get("Accept-Language")); l != "" {
			return l
		}
	}
	return ZH
}

// SetCookie writes or clears the nano_lang cookie on the response.
func SetCookie(w http.ResponseWriter, r *http.Request, lang string) {
	l := Normalize(lang)
	c := &http.Cookie{
		Name:     CookieName,
		Value:    l,
		Path:     "/",
		SameSite: http.SameSiteLaxMode,
		Secure:   r != nil && r.TLS != nil,
		MaxAge:   365 * 24 * 3600,
	}
	if l == "" {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}
