package outbox

import (
	"errors"
	"time"
	_ "time/tzdata" // Private NixOS services do not depend on host zone files.
)

const Grace = 15 * time.Minute
const DefaultZone = "Europe/Amsterdam"

var ErrTime = errors.New("Choose a valid future local time (YYYY-MM-DDTHH:MM) and IANA zone. For a clock change, use RFC3339 with an explicit UTC offset.")
var ErrRepeat = errors.New("Use once, minutes, hourly, daily, weekly, monthly or yearly and a positive interval. An end time must be on or after the first occurrence.")

func zone(name string) (*time.Location, error) {
	if name == "" || name == "Local" || len(name) > 96 {
		return nil, ErrTime
	}
	l, e := time.LoadLocation(name)
	if e != nil {
		return nil, ErrTime
	}
	return l, nil
}

// Reconstruct the local clock reading from each possible offset. time.Date
// alone silently selects a side of a DST overlap and normalizes missing times.
func wall(clock time.Time, loc *time.Location) (first time.Time, ambiguous bool) {
	for _, distance := range []time.Duration{-36 * time.Hour, 0, 36 * time.Hour} {
		_, off := clock.Add(distance).In(loc).Zone()
		candidate := clock.Add(-time.Duration(off) * time.Second).In(loc)
		if !sameWall(clock, candidate) || candidate.Equal(first) {
			continue
		}
		if !first.IsZero() {
			ambiguous = true
		}
		if first.IsZero() || candidate.Before(first) {
			first = candidate
		}
	}
	return
}
func sameWall(a, b time.Time) bool {
	y, m, d := a.Date()
	y2, m2, d2 := b.Date()
	h, i, s := a.Clock()
	h2, i2, s2 := b.Clock()
	return y == y2 && m == m2 && d == d2 && h == h2 && i == i2 && s == s2
}
func parseAt(raw string, l *time.Location) (int64, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil && t.Nanosecond() == 0 && t.Year() <= 2100 {
		return t.Unix(), nil
	}
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05"} {
		t, err := time.Parse(layout, raw)
		if err != nil || t.Year() > 2100 {
			continue
		}
		at, ambiguous := wall(t, l)
		if at.IsZero() || ambiguous || at.Nanosecond() != 0 {
			break
		}
		return at.Unix(), nil
	}
	return 0, ErrTime
}
func (s spec) validRepeat() bool {
	if s.Repeat == "once" {
		return s.Every == 0 && s.Until == 0
	}
	if s.Every < 1 || s.Every > 10000 || s.Until != 0 && s.Until < s.Anchor {
		return false
	}
	switch s.Repeat {
	case "minutes", "hourly", "daily", "weekly", "monthly", "yearly":
		return true
	}
	return false
}

// next returns one occurrence strictly after the cutoff. Calendar repeats
// preserve local time, skip DST gaps, and choose the first clock overlap.
// Always clamp from the original calendar day, including leap-day anchors.
func (s spec) next(after int64) int64 {
	if after < s.Anchor {
		return s.Anchor
	}
	if s.Repeat == "once" || s.Until != 0 && after >= s.Until {
		return 0
	}
	var at int64
	if s.Repeat == "minutes" || s.Repeat == "hourly" {
		step := int64(s.Every) * 60
		if s.Repeat == "hourly" {
			step *= 60
		}
		at = s.Anchor + ((after-s.Anchor)/step+1)*step
	} else {
		loc, err := zone(s.Zone)
		if err != nil {
			return 0
		}
		start := time.Unix(s.Anchor, 0).In(loc)
		y, m, d := start.Date()
		h, i, sec := start.Clock()
		original := time.Date(y, m, d, h, i, sec, 0, time.UTC)
		step := s.Every
		if s.Repeat == "weekly" {
			step *= 7
		}
		if s.Repeat == "yearly" {
			step *= 12
		}
		days := s.Repeat == "daily" || s.Repeat == "weekly"
		cutoff := time.Unix(after, 0).In(loc)
		n := ((cutoff.Year()-y)*12 + int(cutoff.Month()-m)) / step
		if days {
			n = int((after-s.Anchor)/86400) / step
		}
		for n = max(n, 1); ; n++ {
			var clock time.Time
			if days {
				clock = original.AddDate(0, 0, n*step)
			} else {
				last := time.Date(y, m+time.Month(n*step)+1, 0, h, i, sec, 0, time.UTC)
				clock = last.AddDate(0, 0, min(d, last.Day())-last.Day())
			}
			if clock.Year() > 2100 {
				return 0
			}
			candidate, _ := wall(clock, loc)
			if !candidate.IsZero() && candidate.Unix() > after {
				at = candidate.Unix()
				break
			}
		}
	}
	if s.Until != 0 && at > s.Until || time.Unix(at, 0).UTC().Year() > 2100 {
		return 0
	}
	return at
}
