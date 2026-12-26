package core

import (
	"os"
	"testing"
)

func TestListenOrInherit_Fallback(t *testing.T) {
	t.Setenv("NANO_LISTEN_FD", "")
	ln, err := ListenOrInherit("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenOrInherit fallback failed: %v", err)
	}
	_ = ln.Close()

	// Invalid fd must be safely ignored and fall back to normal Listen.
	t.Setenv("NANO_LISTEN_FD", "99999")
	ln2, err := ListenOrInherit("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenOrInherit invalid-fd fallback failed: %v", err)
	}
	_ = ln2.Close()
	if os.Getenv("NANO_LISTEN_FD") != "" {
		t.Fatal("NANO_LISTEN_FD should be cleared after ListenOrInherit")
	}
}
