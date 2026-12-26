//go:build !panel_media && !panel_tools && !panel_vault && !panel_ops && !panel_studio

package web

import (
	"nano/internal/store"
)

// topRuns returns up to limit most-recent runs (sorted StartedAt desc, ties by ID desc)
// matching taskFilter without copying/sorting the entire Runs map.
// On a 64 MiB box with thousands of retained runs, the previous full-copy+sort
// allocated O(N) structs per poll even though only 60 items were returned.
func topRuns(runs map[string]*store.Run, taskFilter string, limit int) []*store.Run {
	if limit <= 0 {
		limit = 60
	}
	h := make([]*store.Run, 0, limit) // min-heap by (StartedAt, ID)
	less := func(i, j int) bool {
		a, b := h[i], h[j]
		if a.StartedAt != b.StartedAt {
			return a.StartedAt < b.StartedAt
		}
		return a.ID < b.ID
	}
	swap := func(i, j int) { h[i], h[j] = h[j], h[i] }
	up := func(i int) {
		for i > 0 {
			p := (i - 1) / 2
			if !less(i, p) {
				return
			}
			swap(i, p)
			i = p
		}
	}
	down := func(i int) {
		for {
			smallest := i
			l, r := 2*i+1, 2*i+2
			if l < len(h) && less(l, smallest) {
				smallest = l
			}
			if r < len(h) && less(r, smallest) {
				smallest = r
			}
			if smallest == i {
				return
			}
			swap(i, smallest)
			i = smallest
		}
	}

	for _, run := range runs {
		if taskFilter != "" && run.TaskID != taskFilter {
			continue
		}
		if len(h) < limit {
			h = append(h, run)
			up(len(h) - 1)
			continue
		}
		// Compare against current minimum (root); keep strictly newer ones.
		root := h[0]
		if run.StartedAt < root.StartedAt || (run.StartedAt == root.StartedAt && run.ID <= root.ID) {
			continue
		}
		h[0] = run
		down(0)
	}

	out := make([]*store.Run, 0, len(h))
	for _, run := range h {
		cp := *run
		out = append(out, &cp)
	}
	// Sort the small result set (<= limit, typically 60) descending.
	for i := 1; i < len(out); i++ {
		v := out[i]
		j := i - 1
		for j >= 0 {
			a, b := out[j], v
			gt := a.StartedAt > b.StartedAt || (a.StartedAt == b.StartedAt && a.ID > b.ID)
			if gt {
				break
			}
			out[j+1] = out[j]
			j--
		}
		out[j+1] = v
	}
	if out == nil {
		out = []*store.Run{}
	}
	return out
}
