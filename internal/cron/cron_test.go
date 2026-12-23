package cron

import (
	"testing"
	"time"
)

func TestStandardFiveField(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	c, err := ParseIn("*/15 9-10 * * 1-5", loc)
	if err != nil {
		t.Fatal(err)
	}
	// Monday 2026-12-21 09:10 -> next 09:15
	base := time.Date(2026, 12, 21, 9, 10, 0, 0, loc)
	next := c.Next(base)
	want := time.Date(2026, 12, 21, 9, 15, 0, 0, loc)
	if !next.Equal(want) {
		t.Fatalf("got %v want %v", next, want)
	}
	// Friday 10:59 -> Monday 09:00
	fri := time.Date(2026, 12, 25, 10, 59, 0, 0, loc)
	next = c.Next(fri)
	want = time.Date(2026, 12, 28, 9, 0, 0, 0, loc)
	if !next.Equal(want) {
		t.Fatalf("got %v want %v", next, want)
	}
}

func TestQinglongSixFieldAndQuestionMark(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	c, err := ParseIn("0 */5 * * * ?", loc)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 23, 8, 3, 12, 0, loc)
	next := c.Next(base)
	want := time.Date(2026, 12, 23, 8, 5, 0, 0, loc)
	if !next.Equal(want) {
		t.Fatalf("got %v want %v", next, want)
	}
}

func TestImpossibleDateReturnsZero(t *testing.T) {
	c, err := Parse("0 0 30 2 *")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Next(time.Now()).IsZero() {
		t.Fatal("Feb 30 should never match")
	}
}

func TestEveryAndShortcuts(t *testing.T) {
	c, err := Parse("@every 90s")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1000, 500)
	if !c.Next(base).Equal(base.Add(90 * time.Second)) {
		t.Fatal("@every mismatch")
	}
	if _, err := Parse("@every 100ms"); err == nil {
		t.Fatal("sub-second @every must be rejected")
	}
	d, err := Parse("@daily")
	if err != nil || d.Raw != "0 0 * * *" {
		t.Fatalf("@daily parse failed: %v", err)
	}
}

func BenchmarkNextEveryMinuteMidday(b *testing.B) {
	c, err := ParseIn("* * * * *", time.FixedZone("CST", 8*3600))
	if err != nil {
		b.Fatal(err)
	}
	after := time.Date(2026, 12, 24, 12, 34, 56, 0, time.FixedZone("CST", 8*3600))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = c.Next(after)
	}
}

func BenchmarkNextDailyNoon(b *testing.B) {
	c, err := ParseIn("0 0 12 * * *", time.FixedZone("CST", 8*3600))
	if err != nil {
		b.Fatal(err)
	}
	after := time.Date(2026, 12, 24, 12, 34, 56, 0, time.FixedZone("CST", 8*3600))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = c.Next(after)
	}
}

func BenchmarkParseSixField(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := Parse("0 */5 * * * *")
		if err != nil {
			b.Fatal(err)
		}
	}
}

// nextReference is a verbatim copy of the pre-optimization Next algorithm,
// used to prove 100% semantic equivalence of the fast integer-pruning path.
func nextReference(c *Spec, after time.Time) time.Time {
	if c.Reboot {
		return time.Time{}
	}
	if c.Every > 0 {
		return after.Add(c.Every)
	}
	cur := after.In(c.loc)
	var start time.Time
	if c.HasSec {
		start = cur.Truncate(time.Second).Add(time.Second)
	} else {
		start = cur.Truncate(time.Minute).Add(time.Minute)
	}
	sy, sm, sd := start.Date()
	cy, cm, cd := sy, sm, sd
	for day := 0; day < 366*4; day++ {
		if c.matchDay(cy, cm, cd) {
			for h := 0; h < 24; h++ {
				if !c.hour[h] {
					continue
				}
				for mi := 0; mi < 60; mi++ {
					if !c.min[mi] {
						continue
					}
					for se := 0; se < 60; se++ {
						if !c.sec[se] {
							continue
						}
						cand := time.Date(cy, cm, cd, h, mi, se, 0, c.loc)
						ay, am, ad := cand.Date()
						ah, ami, _ := cand.Clock()
						if ay != cy || am != cm || ad != cd || ah != h || ami != mi {
							continue
						}
						if !cand.Before(start) && cand.After(after) {
							return cand
						}
					}
				}
			}
		}
		nextDay := time.Date(cy, cm, cd, 12, 0, 0, 0, c.loc).AddDate(0, 0, 1)
		cy, cm, cd = nextDay.Date()
	}
	return time.Time{}
}

func TestNextEquivalenceWithReference(t *testing.T) {
	tzList := []string{"UTC", "Asia/Shanghai", "America/New_York", "Europe/Berlin", "Australia/Lord_Howe", "Pacific/Auckland"}
	exprs := []string{
		"* * * * *", "*/5 * * * *", "0 0 12 * * *", "0 30 2 * * *", "0 0 1 29 2 *",
		"*/15 * 1,15 * 1-5", "0 */10 9-18 * * 1-5", "0 0 0 1 * *", "@every 90s", "@hourly", "@daily",
	}
	// Specific dates covering spring-forward and fall-back transitions.
	dates := []time.Time{
		time.Date(2026, 3, 8, 1, 30, 0, 0, time.UTC),   // US spring forward
		time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC),  // US fall back (01:30 ambiguous in EDT/EST)
		time.Date(2026, 3, 29, 0, 30, 0, 0, time.UTC),  // EU spring forward
		time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC), // EU fall back
		time.Date(2026, 4, 5, 14, 0, 0, 0, time.UTC),   // Lord Howe
		time.Date(2026, 10, 4, 13, 0, 0, 0, time.UTC),  // Lord Howe
		time.Date(2026, 12, 24, 12, 34, 56, 0, time.UTC),
	}
	for _, tzn := range tzList {
		loc, err := time.LoadLocation(tzn)
		if err != nil {
			t.Fatalf("tz %s: %v", tzn, err)
		}
		for _, ex := range exprs {
			c, err := ParseIn(ex, loc)
			if err != nil {
				t.Fatalf("parse %q: %v", ex, err)
			}
			for _, base := range dates {
				// 25 successive steps across the transition window
				cur := base.In(loc)
				for step := 0; step < 25; step++ {
					got := c.Next(cur)
					want := nextReference(c, cur)
					if !got.Equal(want) || (got.IsZero() != want.IsZero()) {
						t.Fatalf("MISMATCH tz=%s expr=%q after=%s: got=%v want=%v", tzn, ex, cur, got, want)
					}
					if got.IsZero() {
						break
					}
					cur = got
				}
			}
		}
	}
}
