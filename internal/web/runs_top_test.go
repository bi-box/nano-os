//go:build !panel_media && !panel_tools && !panel_vault && !panel_ops && !panel_studio

package web

import (
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"nano/internal/store"
)

func refTopRuns(runs map[string]*store.Run, taskFilter string, limit int) []*store.Run {
	var list []*store.Run
	for _, run := range runs {
		if taskFilter != "" && run.TaskID != taskFilter {
			continue
		}
		cp := *run
		list = append(list, &cp)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].StartedAt != list[j].StartedAt {
			return list[i].StartedAt > list[j].StartedAt
		}
		return list[i].ID > list[j].ID
	})
	if len(list) > limit {
		list = list[:limit]
	}
	return list
}

func TestTopRunsMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	runs := make(map[string]*store.Run)
	// Use many tied StartedAt values to stress tie-breaking.
	for i := 0; i < 3000; i++ {
		id := fmt.Sprintf("r%05d", i)
		tid := fmt.Sprintf("t%d", i%20)
		runs[id] = &store.Run{ID: id, TaskID: tid, StartedAt: int64(rng.Intn(200))}
	}
	for _, filter := range []string{"", "t1", "t0", "nonexistent"} {
		for _, limit := range []int{1, 5, 60, 500} {
			got := topRuns(runs, filter, limit)
			want := refTopRuns(runs, filter, limit)
			if len(got) != len(want) {
				t.Fatalf("filter=%q limit=%d len=%d want %d", filter, limit, len(got), len(want))
			}
			for i := range got {
				if got[i].ID != want[i].ID {
					t.Fatalf("mismatch filter=%q limit=%d idx=%d: got %s want %s", filter, limit, i, got[i].ID, want[i].ID)
				}
			}
		}
	}
}

func BenchmarkTopRuns6000(b *testing.B) {
	runs := make(map[string]*store.Run, 6000)
	for i := 0; i < 6000; i++ {
		id := fmt.Sprintf("r%05d", i)
		runs[id] = &store.Run{ID: id, TaskID: "t1", StartedAt: int64(i)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = topRuns(runs, "", 60)
	}
}

func BenchmarkRefFullCopySort6000(b *testing.B) {
	runs := make(map[string]*store.Run, 6000)
	for i := 0; i < 6000; i++ {
		id := fmt.Sprintf("r%05d", i)
		runs[id] = &store.Run{ID: id, TaskID: "t1", StartedAt: int64(i)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = refTopRuns(runs, "", 60)
	}
}
