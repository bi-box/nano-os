//go:build windows

package core

import "testing"

func TestWindowsDiskAndMemoryMetrics(t *testing.T) {
	free, err := DiskFree(".")
	if err != nil {
		t.Fatalf("DiskFree: %v", err)
	}
	total, err := DiskTotal(".")
	if err != nil {
		t.Fatalf("DiskTotal: %v", err)
	}
	if free == 0 || total == 0 || free > total {
		t.Fatalf("unexpected Windows disk metrics: free=%d total=%d", free, total)
	}

	mo := ReadMemOverview()
	if mo.Scope != "system" {
		t.Fatalf("expected scope=system, got %q", mo.Scope)
	}
	if mo.Max <= 0 || mo.Current <= 0 || mo.SelfRSS <= 0 {
		t.Fatalf("expected positive Windows memory metrics, got %+v", mo)
	}
}
