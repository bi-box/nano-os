package runner

import "testing"

func TestParseMemStatExcludesCleanCache(t *testing.T) {
	raw := []byte(`anon 6881280
file 25165824
kernel_stack 229376
pagetables 438272
sock 0
shmem 1048576
file_dirty 65536
file_writeback 131072
slab 1492784
slab_reclaimable 1136304
slab_unreclaimable 356480
`)
	var s memSample
	parseMemStat(raw, &s)
	if !s.HasStat {
		t.Fatal("stat not parsed")
	}
	if s.Anon != 6881280 || s.Shmem != 1048576 || s.Dirty != 65536 || s.Writeback != 131072 {
		t.Fatalf("unexpected fields: %+v", s)
	}
	// effective = anon + dirty + writeback + shmem + slab_unreclaimable + kernel_stack + pagetables + sock
	want := int64(6881280 + 65536 + 131072 + 1048576 + 356480 + 229376 + 438272 + 0)
	if s.Effective != want {
		t.Fatalf("effective=%d want=%d", s.Effective, want)
	}
	// Clean cache (25 MB file) must NOT be counted: effective stays ~9.7 MB not 34 MB.
	if s.Effective > 12<<20 {
		t.Fatalf("effective pressure wrongly includes clean file cache: %d", s.Effective)
	}
	if s.NonAnon != want-6881280 {
		t.Fatalf("nonAnon=%d want=%d", s.NonAnon, want-6881280)
	}
}
