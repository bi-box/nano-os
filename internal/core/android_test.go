//go:build linux

package core

import "testing"

func TestParseResolvConfNameservers(t *testing.T) {
	sample := "# Termux resolv.conf\n; comment\nsearch lan\nnameserver 223.5.5.5\nnameserver 1.1.1.1 # cf\n"
	got := parseResolvConfNameservers([]byte(sample))
	if len(got) != 2 || got[0] != "223.5.5.5" || got[1] != "1.1.1.1" {
		t.Fatalf("parseResolvConfNameservers = %v", got)
	}
}

func TestIsAndroidEnv(t *testing.T) {
	t.Setenv("NANO_ANDROID", "1")
	if !IsAndroid() {
		t.Fatal("expected IsAndroid() true when NANO_ANDROID=1")
	}
}
