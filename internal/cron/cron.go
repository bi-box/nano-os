package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type Spec struct {
	Raw     string
	Every   time.Duration // >0 for @every
	Reboot  bool
	HasSec  bool
	sec     [60]bool
	min     [60]bool
	hour    [24]bool
	dom     [32]bool
	mon     [13]bool
	dow     [7]bool
	domStar bool
	dowStar bool
	loc     *time.Location
}

var monthNames = map[string]int{"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6, "JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12}
var dowNames = map[string]int{"SUN": 0, "MON": 1, "TUE": 2, "WED": 3, "THU": 4, "FRI": 5, "SAT": 6}

func Parse(s string) (*Spec, error) {
	return ParseIn(s, time.Local)
}

func ParseIn(s string, loc *time.Location) (*Spec, error) {
	s = strings.TrimSpace(s)
	if loc == nil {
		loc = time.Local
	}
	c := &Spec{Raw: s, loc: loc}
	if s == "" {
		return nil, fmt.Errorf("empty cron expression")
	}
	if strings.HasPrefix(s, "@") {
		fields := strings.Fields(s)
		switch strings.ToLower(fields[0]) {
		case "@reboot":
			c.Reboot = true
			return c, nil
		case "@every":
			if len(fields) != 2 {
				return nil, fmt.Errorf("@every requires a duration like 5m or 30s")
			}
			d, err := time.ParseDuration(fields[1])
			if err != nil || d < time.Second {
				return nil, fmt.Errorf("invalid @every duration %q (minimum 1s)", fields[1])
			}
			c.Every = d
			return c, nil
		case "@hourly":
			s = "0 * * * *"
		case "@daily", "@midnight":
			s = "0 0 * * *"
		case "@weekly":
			s = "0 0 * * 0"
		case "@monthly":
			s = "0 0 1 * *"
		case "@yearly", "@annually":
			s = "0 0 1 1 *"
		default:
			return nil, fmt.Errorf("unsupported cron shortcut %q", fields[0])
		}
		c.Raw = strings.TrimSpace(s)
	}

	parts := strings.Fields(s)
	switch len(parts) {
	case 5:
		// minute hour dom month dow
		if err := fill(parts[0], 0, 59, nil, c.min[:]); err != nil {
			return nil, fmt.Errorf("minute: %w", err)
		}
		if err := fill(parts[1], 0, 23, nil, c.hour[:]); err != nil {
			return nil, fmt.Errorf("hour: %w", err)
		}
		c.domStar = isStar(parts[2])
		if err := fill(parts[2], 1, 31, nil, c.dom[:]); err != nil {
			return nil, fmt.Errorf("day-of-month: %w", err)
		}
		if err := fill(parts[3], 1, 12, monthNames, c.mon[:]); err != nil {
			return nil, fmt.Errorf("month: %w", err)
		}
		c.dowStar = isStar(parts[4])
		if err := fillDow(parts[4], c.dow[:]); err != nil {
			return nil, fmt.Errorf("day-of-week: %w", err)
		}
	case 6:
		// second minute hour dom month dow (Qinglong style)
		c.HasSec = true
		if err := fill(parts[0], 0, 59, nil, c.sec[:]); err != nil {
			return nil, fmt.Errorf("second: %w", err)
		}
		if err := fill(parts[1], 0, 59, nil, c.min[:]); err != nil {
			return nil, fmt.Errorf("minute: %w", err)
		}
		if err := fill(parts[2], 0, 23, nil, c.hour[:]); err != nil {
			return nil, fmt.Errorf("hour: %w", err)
		}
		c.domStar = isStar(parts[3])
		if err := fill(parts[3], 1, 31, nil, c.dom[:]); err != nil {
			return nil, fmt.Errorf("day-of-month: %w", err)
		}
		if err := fill(parts[4], 1, 12, monthNames, c.mon[:]); err != nil {
			return nil, fmt.Errorf("month: %w", err)
		}
		c.dowStar = isStar(parts[5])
		if err := fillDow(parts[5], c.dow[:]); err != nil {
			return nil, fmt.Errorf("day-of-week: %w", err)
		}
	default:
		return nil, fmt.Errorf("cron needs 5 fields (min hour dom mon dow) or 6 fields (sec min hour dom mon dow), got %d", len(parts))
	}
	if !c.HasSec {
		c.sec[0] = true
	}
	return c, nil
}

func isStar(s string) bool { return s == "*" || s == "?" }

func fillDow(expr string, out []bool) error {
	tmp := make([]bool, 8)
	if err := fill(expr, 0, 7, dowNames, tmp); err != nil {
		return err
	}
	for i := 0; i <= 7; i++ {
		if tmp[i] {
			out[i%7] = true
		}
	}
	return nil
}

func fill(expr string, minV, maxV int, names map[string]int, out []bool) error {
	for _, item := range strings.Split(expr, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return fmt.Errorf("empty list item in %q", expr)
		}
		step := 1
		if i := strings.IndexByte(item, '/'); i >= 0 {
			st, err := strconv.Atoi(item[i+1:])
			if err != nil || st <= 0 {
				return fmt.Errorf("bad step in %q", item)
			}
			step = st
			item = item[:i]
		}
		lo, hi := minV, maxV
		if !isStar(item) {
			bounds := strings.SplitN(item, "-", 2)
			v1, err := parseVal(bounds[0], names)
			if err != nil || v1 < minV || v1 > maxV {
				return fmt.Errorf("value %q out of range [%d,%d]", bounds[0], minV, maxV)
			}
			lo = v1
			hi = v1
			if len(bounds) == 2 {
				v2, err := parseVal(bounds[1], names)
				if err != nil || v2 < minV || v2 > maxV {
					return fmt.Errorf("value %q out of range [%d,%d]", bounds[1], minV, maxV)
				}
				hi = v2
			}
		} else if strings.IndexByte(expr, '/') >= 0 && item != "*" && item != "?" {
			// handled below for star/step case
		}
		if step > 1 && lo == hi && item == "0" && strings.Contains(expr, "/") {
			// e.g. "0/5" should mean start at 0 through maxV
			hi = maxV
		}
		if lo > hi {
			return fmt.Errorf("inverted range %d-%d", lo, hi)
		}
		for v := lo; v <= hi; v += step {
			out[v] = true
		}
	}
	any := false
	for v := minV; v <= maxV; v++ {
		if out[v] {
			any = true
			break
		}
	}
	if !any {
		return fmt.Errorf("field %q selects nothing", expr)
	}
	return nil
}

func parseVal(s string, names map[string]int) (int, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	if names != nil {
		if v, ok := names[s]; ok {
			return v, nil
		}
	}
	return strconv.Atoi(s)
}

// dayHasOffsetChange reports whether UTC offset changes during this civil day.
func (c *Spec) dayHasOffsetChange(y int, m time.Month, d int) bool {
	mid := time.Date(y, m, d, 0, 0, 0, 0, c.loc)
	_, o0 := mid.Zone()
	_, o12 := mid.Add(12 * time.Hour).Zone()
	_, oNext := mid.AddDate(0, 0, 1).Zone()
	return o0 != o12 || o0 != oNext
}

func (c *Spec) matchDay(y int, m time.Month, d int) bool {
	if !c.mon[int(m)] {
		return false
	}
	w := int(time.Date(y, m, d, 0, 0, 0, 0, c.loc).Weekday())
	domOK := c.dom[d]
	dowOK := c.dow[w]
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return dowOK
	case c.dowStar:
		return domOK
	default:
		// Vixie/standard cron OR semantics when both are restricted
		return domOK || dowOK
	}
}

// Next returns the next trigger time strictly after `after`, in c's location.
// Returns zero time for @reboot or if no match exists within 4 years.
func (c *Spec) Next(after time.Time) time.Time {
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
	// Use calendar date iteration via AddDate to stay safe across DST days.
	cy, cm, cd := sy, sm, sd
	for day := 0; day < 366*4; day++ {
		if c.matchDay(cy, cm, cd) {
			// On days without a timezone-offset change (364/365 days of the year),
			// wall-clock order equals absolute time order, so pure integer second-of-day
			// comparisons can skip candidates before `start` without calling time.Date
			// thousands of times. On DST transition days we fall back to the exact loop.
			fastDay := false
			startSOD := 0
			if day == 0 {
				startSOD = start.Hour()*3600 + start.Minute()*60 + start.Second()
				fastDay = !c.dayHasOffsetChange(cy, cm, cd)
			}
			for h := 0; h < 24; h++ {
				if !c.hour[h] {
					continue
				}
				for mi := 0; mi < 60; mi++ {
					if !c.min[mi] {
						continue
					}
					if fastDay && h*3600+mi*60+59 < startSOD {
						continue // whole minute lies before start; skip all seconds
					}
					for se := 0; se < 60; se++ {
						if !c.sec[se] {
							continue
						}
						if fastDay && h*3600+mi*60+se < startSOD {
							continue
						}
						cand := time.Date(cy, cm, cd, h, mi, se, 0, c.loc)
						// Reject DST-normalized times that didn't land on requested fields.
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
