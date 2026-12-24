package tunnel

import (
	"testing"
	"time"
)

func TestExtractPublicURL(t *testing.T) {
	got := extractPublicURL("   ** your URL is: https://abcd-1234.lhr.life **")
	if got != "https://abcd-1234.lhr.life" {
		t.Fatalf("got %q", got)
	}
	if extractPublicURL("no url here") != "" {
		t.Fatal("false positive")
	}
	// localhost.run banner must not be mistaken for the tunnel URL.
	if got := extractPublicURL("To set up and manage custom domains go to https://admin.localhost.run/"); got != "" {
		t.Fatalf("banner link leaked as public URL: %q", got)
	}
	if got := extractPublicURL("https://localhost.run/docs/custom-domains"); got != "" {
		t.Fatalf("docs link leaked as public URL: %q", got)
	}
	// Bare hostname printed by localhost.run when the free tier is busy.
	got = extractPublicURL("The free tier is busy, so 6f289c90aab975.app.lhr.life is being slowed: delayed 1s so far.")
	if got != "https://6f289c90aab975.app.lhr.life" {
		t.Fatalf("bare hostname not parsed: %q", got)
	}
	// srv.us tunnel URL.
	if got := extractPublicURL("80: https://ocq2fvunfezbtczulpyodjywpq.srv.us/"); got != "https://ocq2fvunfezbtczulpyodjywpq.srv.us/" {
		t.Fatalf("srv.us URL not parsed: %q", got)
	}
	// Explicit URL still wins even if the line also contains a bare host.
	got = extractPublicURL("tunneled with tls termination, https://abc123.lhr.life (alias abc123.lhr.life)")
	if got != "https://abc123.lhr.life" {
		t.Fatalf("explicit URL not preferred: %q", got)
	}
}

func TestValidateConfigBlocksInjection(t *testing.T) {
	bad := []Config{
		{Mode: "custom", Target: "-oProxyCommand=evil", LocalPort: 80},
		{Mode: "custom", Target: "root@1.2.3.4; rm -rf /", LocalPort: 80},
		{Mode: "custom", Target: "root@-evil.com", LocalPort: 80},
		{Mode: "custom", Target: "root@good.com", Remote: "80:127.0.0.1:80 -oBad", LocalPort: 80},
	}
	for _, c := range bad {
		if err := ValidateConfig(c); err == nil {
			t.Fatalf("expected rejection for %+v", c)
		}
	}
	good := []Config{
		{Mode: "localhost.run", LocalPort: 80},
		{Mode: "srv.us", LocalPort: 80},
		{Mode: "custom", Target: "root@203.0.113.10", Remote: "8080:127.0.0.1:80", LocalPort: 80},
	}
	for _, c := range good {
		if err := ValidateConfig(c); err != nil {
			t.Fatalf("valid config rejected: %+v -> %v", c, err)
		}
	}
}

func TestBackoffAfterExitResetsOnlyAfterStableUptime(t *testing.T) {
	// Rapid crash loop: wait grows 3s -> 6s -> 12s -> 24s -> 30s (capped), never reset.
	wait, next := backoffAfterExit(tunnelInitialBackoff, 2*time.Second)
	if wait != 3*time.Second || next != 6*time.Second {
		t.Fatalf("first crash: wait=%v next=%v", wait, next)
	}
	wait, next = backoffAfterExit(next, 5*time.Second)
	if wait != 6*time.Second || next != 12*time.Second {
		t.Fatalf("second crash: wait=%v next=%v", wait, next)
	}
	wait, next = backoffAfterExit(24*time.Second, 1*time.Second)
	if wait != 24*time.Second || next != 30*time.Second {
		t.Fatalf("cap: wait=%v next=%v", wait, next)
	}
	wait, next = backoffAfterExit(next, 1*time.Second)
	if wait != 30*time.Second || next != 30*time.Second {
		t.Fatalf("max cap: wait=%v next=%v", wait, next)
	}
	// Long-lived tunnel drops once: reconnect fast (3s) instead of waiting the accumulated 30s.
	wait, next = backoffAfterExit(30*time.Second, tunnelStableUptime)
	if wait != 3*time.Second || next != 6*time.Second {
		t.Fatalf("stable run reset: wait=%v next=%v", wait, next)
	}
	// Sub-initial backoff values are clamped up.
	wait, next = backoffAfterExit(0, 0)
	if wait != tunnelInitialBackoff || next != 2*tunnelInitialBackoff {
		t.Fatalf("zero clamp: wait=%v next=%v", wait, next)
	}
}
