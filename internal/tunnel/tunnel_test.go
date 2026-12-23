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
		{Mode: "custom", Target: "root@203.0.113.10", Remote: "8080:127.0.0.1:80", LocalPort: 80},
	}
	for _, c := range good {
		if err := ValidateConfig(c); err != nil {
			t.Fatalf("valid config rejected: %+v -> %v", c, err)
		}
	}
}
