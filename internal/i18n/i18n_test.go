package i18n

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"unicode"
)

func hasCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func TestNormalizeAndAcceptLanguage(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"auto", ""},
		{"en", EN},
		{"en-US", EN},
		{"en_GB", EN},
		{"English", EN},
		{"zh", ZH},
		{"zh-CN", ZH},
		{"zh_TW", ZH},
		{"cn", ZH},
		{"fr", ""},
	}
	for _, tc := range cases {
		if got := Normalize(tc.in); got != tc.want {
			t.Errorf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	alCases := []struct {
		hdr  string
		want string
	}{
		{"", ""},
		{"*", ""},
		{"zh-CN,zh;q=0.9,en;q=0.8", ZH},
		{"en-US,en;q=0.9,zh-CN;q=0.5", EN},
		{"fr-FR,fr;q=0.9", EN},
		{"en;q=0.5,zh-CN;q=0.9", ZH},
	}
	for _, tc := range alCases {
		if got := FromAcceptLanguage(tc.hdr); got != tc.want {
			t.Errorf("FromAcceptLanguage(%q) = %q, want %q", tc.hdr, got, tc.want)
		}
	}
}

func TestPersistenceAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NANO_LANG", "")
	if got := ServerLang(dir); got != "" {
		t.Fatalf("expected empty ServerLang initially, got %q", got)
	}

	t.Setenv("NANO_LANG", "en")
	if got := ServerLang(dir); got != EN {
		t.Fatalf("expected env NANO_LANG=en, got %q", got)
	}

	// Saved <data>/lang overrides boot env NANO_LANG for live server switching.
	if err := SaveFile(dir, ZH); err != nil {
		t.Fatalf("SaveFile zh: %v", err)
	}
	if got := ServerLang(dir); got != ZH {
		t.Fatalf("expected <data>/lang=zh to override NANO_LANG, got %q", got)
	}
	// While CLILang lets one-shot NANO_LANG override <data>/lang.
	if got := CLILang("", dir); got != EN {
		t.Fatalf("expected CLILang to prioritize NANO_LANG=en over file, got %q", got)
	}
	if got := CLILang("zh", dir); got != ZH {
		t.Fatalf("expected explicit CLI override zh, got %q", got)
	}

	// Clearing file reverts ServerLang back to NANO_LANG.
	if err := SaveFile(dir, "auto"); err != nil {
		t.Fatalf("SaveFile auto: %v", err)
	}
	if got := LoadFile(dir); got != "" {
		t.Fatalf("expected cleared lang file, got %q", got)
	}
	if got := ServerLang(dir); got != EN {
		t.Fatalf("expected fallback to NANO_LANG=en after clear, got %q", got)
	}

	// Test HTTP request precedence: ?lang= > X-Nano-Lang > Cookie > settingLang > ServerLang > Accept-Language > zh
	t.Setenv("NANO_LANG", "")
	req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
	if got := FromRequest(req, dir, ""); got != ZH {
		t.Fatalf("bare request default = %q, want zh", got)
	}
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if got := FromRequest(req, dir, ""); got != EN {
		t.Fatalf("Accept-Language en = %q, want en", got)
	}
	if got := FromRequest(req, dir, ZH); got != ZH {
		t.Fatalf("settingLang zh should beat Accept-Language, got %q", got)
	}
	req.AddCookie(&http.Cookie{Name: CookieName, Value: EN})
	if got := FromRequest(req, dir, ZH); got != EN {
		t.Fatalf("cookie en should beat settingLang, got %q", got)
	}
	req.Header.Set(HeaderName, ZH)
	if got := FromRequest(req, dir, EN); got != ZH {
		t.Fatalf("X-Nano-Lang zh should beat cookie, got %q", got)
	}
	req2 := httptest.NewRequest(http.MethodGet, "/api/test?lang=en", nil)
	req2.Header.Set(HeaderName, ZH)
	if got := FromRequest(req2, dir, ZH); got != EN {
		t.Fatalf("?lang=en should beat X-Nano-Lang, got %q", got)
	}
}

func TestTranslateCoverageNoCJKLeak(t *testing.T) {
	samples := []string{
		"未登录或会话已过期",
		"密码错误",
		"尝试次数过多，请稍后再试",
		"JSON 格式错误",
		"URL 不能为空",
		"无效的 URL",
		"任务不存在",
		"主密码长度至少 8 位",
		"保险库已锁定，请先解锁",
		"文件过大（单文件上限 100 MiB）",
		"解析失败: HTTP 403",
		"创建失败: 磁盘空间不足",
		"读取失败: permission denied",
		"仅允许 http/https URL",
		"无法读取响应体",
		"端口必须在 1-65535 之间",
		"该模块未安装，请先运行 nano-menu 添加",
		"已切换到英文",
		"连接成功，收到回复",
	}
	for _, s := range samples {
		if got := Translate(ZH, s); got != s {
			t.Errorf("Translate(zh, %q) changed string to %q", s, got)
		}
		en := Translate(EN, s)
		if en == "" || hasCJK(en) {
			t.Errorf("Translate(en, %q) = %q (empty or still contains CJK)", s, en)
		}
	}
}
