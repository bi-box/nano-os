//go:build linux

package runner

import "testing"

func TestParseInt64Bytes(t *testing.T) {
	good := []struct {
		in   string
		want int64
	}{
		{"67108864\n", 67108864},
		{"  12345 \n", 12345},
		{"0", 0},
		{"-7\n", -7},
		{"42", 42},
	}
	for _, tc := range good {
		got, ok := parseInt64Bytes([]byte(tc.in))
		if !ok || got != tc.want {
			t.Fatalf("parse %q = %d,%v want %d", tc.in, got, ok, tc.want)
		}
	}
	for _, bad := range []string{"max\n", "", "abc", "12x"} {
		if v, ok := parseInt64Bytes([]byte(bad)); ok {
			t.Fatalf("parse %q unexpectedly ok=%v v=%d", bad, ok, v)
		}
	}
}

func TestGuardSamplerReadsThisCgroup(t *testing.T) {
	s := newGuardSampler()
	if s == nil {
		t.Skip("no finite cgroup memory.max in this environment")
	}
	smp, ok := s.sample()
	if !ok || smp.Max <= 0 || smp.Current <= 0 {
		t.Fatalf("sample failed: ok=%v %+v", ok, smp)
	}
	if !smp.HasStat || smp.Effective <= 0 || smp.Effective > smp.Current+64<<20 {
		t.Fatalf("unexpected effective pressure: %+v", smp)
	}
	// Repeated samples must not allocate on the sampling path (raw syscalls + byte parsing).
	allocs := testing.AllocsPerRun(50, func() {
		_, _ = s.sample()
	})
	if allocs > 4 {
		t.Fatalf("guard sampling allocates too much: %.1f allocs/op", allocs)
	}
}

func BenchmarkGuardSamplerSample(b *testing.B) {
	s := newGuardSampler()
	if s == nil {
		b.Skip("no finite cgroup memory.max in this environment")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := s.sample(); !ok {
			b.Fatal("sample failed")
		}
	}
}
