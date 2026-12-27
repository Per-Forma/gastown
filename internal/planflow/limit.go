package planflow

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	limitPattern     = regexp.MustCompile(`(?i)(you['’]ve hit your .*limit|limit\s*·\s*resets|stop and wait for limit to reset)`)
	longLimitPattern = regexp.MustCompile(`(?i)\b(weekly|monthly)\b`)
	resetPattern     = regexp.MustCompile(`(?i)\bresets\s+(?:([a-z]{3})[a-z]*\s+(\d{1,2})(?:,|\s+at)?\s+)?(\d{1,2})(?::(\d{2}))?\s*(am|pm)(?:\s*\(([^)]+)\))?`)
)

const unknownReset = time.Hour

// DetectLimit finds a current Claude usage-limit message in terminal text.
// A message whose reset time has already passed is stale and ignored.
func DetectLimit(pane string, now time.Time) (until time.Time, message string, limited bool) {
	lines := strings.Split(strings.TrimRight(pane, "\n "), "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	for _, line := range lines {
		if limitPattern.MatchString(line) {
			message = strings.TrimSpace(line)
		}
	}
	if message == "" {
		return time.Time{}, "", false
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if m := resetPattern.FindStringSubmatch(lines[i]); m != nil {
			horizon := 12 * time.Hour // the session window is much shorter than this
			if longLimitPattern.MatchString(message) {
				horizon = 23 * time.Hour // beyond this, the reset was under an hour ago
			}
			until, ok := resetTime(m, now, horizon)
			return until, message, ok
		}
	}
	return now.Add(unknownReset), message, true
}

func resetTime(m []string, now time.Time, horizon time.Duration) (time.Time, bool) {
	loc := now.Location()
	if m[6] != "" {
		if l, err := time.LoadLocation(m[6]); err == nil {
			loc = l
		}
	}
	local := now.In(loc)
	hour, _ := strconv.Atoi(m[3])
	minute, _ := strconv.Atoi(m[4])
	hour %= 12
	if strings.EqualFold(m[5], "pm") {
		hour += 12
	}
	if m[1] != "" {
		month, err := time.Parse("Jan", strings.ToUpper(m[1][:1])+strings.ToLower(m[1][1:]))
		if err != nil {
			return now.Add(unknownReset), true
		}
		day, _ := strconv.Atoi(m[2])
		t := time.Date(local.Year(), month.Month(), day, hour, minute, 0, 0, loc)
		if now.Sub(t) > 180*24*time.Hour { // December message about January
			t = t.AddDate(1, 0, 0)
		}
		return t, t.After(now)
	}
	t := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, loc)
	if !t.After(now) {
		t = t.AddDate(0, 0, 1)
	}
	// Without a date, a next occurrence past the horizon means the message is
	// left over from a reset that already happened.
	return t, t.Sub(now) <= horizon
}
