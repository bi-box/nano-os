package tunnel

import "testing"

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
