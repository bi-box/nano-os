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
