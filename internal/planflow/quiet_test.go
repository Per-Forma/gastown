package planflow

import (
	"testing"
	"time"
)

var (
	quietNow    = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	quietLimits = QuietLimits{Gap: 10 * time.Minute, Task: time.Hour, Total: 3 * time.Hour, Break: 20 * time.Minute}
)

// ago returns the time that many minutes before quietNow.
func ago(minutes int) time.Time { return quietNow.Add(-time.Duration(minutes) * time.Minute) }

// codingLedger has one approved plan whose task T1 has the given status and start.
func codingLedger(status string, since time.Time) *Ledger {
	return &Ledger{Plans: map[string]*Plan{
		"gt-a":    {ID: "gt-a", Status: PlanApproved, Tasks: []Task{{Key: "T1", Status: status, CodingSince: since}}},
		"gt-null": nil,
	}}
}

func TestNextQuiet(t *testing.T) {
	paused := Quiet{Active: true, Task: "gt-a T1", Since: ago(30), LastCoding: ago(3)}
	with := func(q Quiet, change func(*Quiet)) Quiet { change(&q); return q }

	tests := []struct {
		name       string
		ledger     *Ledger
		prev       Quiet
		want       bool   // patrols paused
		wantReason string // checked only when patrols return
		wantNotice string
		wantSince  time.Time // checked only when set
	}{
		{"idle town", codingLedger(TaskPending, time.Time{}), Quiet{}, false, "", "", time.Time{}},
		{"coding starts quiet", codingLedger(TaskCoding, ago(1)), Quiet{}, true, "", "", quietNow},
		{"coding keeps quiet", codingLedger(TaskCoding, ago(59)), paused, true, "", "", ago(30)},
		{"start time missing", codingLedger(TaskCoding, time.Time{}), Quiet{}, false, "", "", time.Time{}},
		{"start time in the future", codingLedger(TaskCoding, ago(-5)), Quiet{}, false, "", "", time.Time{}},
		{"plan not approved", &Ledger{Plans: map[string]*Plan{"gt-a": {ID: "gt-a", Status: PlanNeedsHuman,
			Tasks: []Task{{Key: "T1", Status: TaskCoding, CodingSince: ago(1)}}}}}, Quiet{}, false, "", "", time.Time{}},

		{"short gap keeps quiet", codingLedger(TaskReviewing, ago(20)), with(paused, func(q *Quiet) { q.LastCoding = ago(9) }), true, "", "", ago(30)},
		{"long gap ends quiet", codingLedger(TaskReviewing, ago(20)), with(paused, func(q *Quiet) { q.LastCoding = ago(10) }), false, "nothing is being coded", "", time.Time{}},

		{"task limit ends quiet", codingLedger(TaskCoding, ago(61)), paused, false, "gt-a T1 has been coding for 61 minutes", "gt-a T1 has been coding for 61 minutes", time.Time{}},
		{"task limit when already ended", codingLedger(TaskCoding, ago(64)), Quiet{Since: ago(60), EndedAt: ago(3)}, false, "", "", time.Time{}},

		{"total limit ends quiet", codingLedger(TaskCoding, ago(5)), with(paused, func(q *Quiet) { q.Since = ago(180) }), false, "patrols are due a 20m0s break", "", time.Time{}},
		{"still on break", codingLedger(TaskCoding, ago(5)), Quiet{Since: ago(199), EndedAt: ago(19)}, false, "", "", time.Time{}},
		{"break over", codingLedger(TaskCoding, ago(5)), Quiet{Since: ago(200), EndedAt: ago(20)}, true, "", "", quietNow},
		{"short return does not reset the total", codingLedger(TaskCoding, ago(5)), Quiet{Since: ago(100), EndedAt: ago(6)}, true, "", "", ago(100)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.ledger.NextQuiet(tt.prev, quietLimits, quietNow)
			if got.Active != tt.want {
				t.Fatalf("Active = %v, want %v; state %+v", got.Active, tt.want, got)
			}
			if got.Reason != tt.wantReason || got.Notice != tt.wantNotice {
				t.Errorf("Reason = %q, Notice = %q, want %q and %q", got.Reason, got.Notice, tt.wantReason, tt.wantNotice)
			}
			if !tt.wantSince.IsZero() && !got.Since.Equal(tt.wantSince) {
				t.Errorf("Since = %s, want %s", got.Since, tt.wantSince)
			}
			if tt.prev.Active && !got.Active && !got.EndedAt.Equal(quietNow) {
				t.Errorf("EndedAt = %s, want %s", got.EndedAt, quietNow)
			}
		})
	}
}

// A stream of short tasks must still give patrols a full break every 3 hours.
// The test measures this itself instead of trusting Since.
func TestNextQuietTotalAcrossManyTasks(t *testing.T) {
	var q Quiet
	var returned time.Time // when patrols last came back; zero while paused
	start, longest, breaks := quietNow, time.Duration(0), 0
	for i := 0; i < 200; i++ { // 10 hours of 3-minute heartbeats
		now := quietNow.Add(time.Duration(i) * 3 * time.Minute)
		status := TaskCoding
		if i%20 >= 15 { // 45 minutes coding, then a 15-minute gap
			status = TaskReviewing
		}
		q = codingLedger(status, now.Add(-time.Minute)).NextQuiet(q, quietLimits, now)
		if !q.Active {
			if returned.IsZero() {
				returned = now
			}
			continue
		}
		if !returned.IsZero() && now.Sub(returned) >= quietLimits.Break {
			start = now
			breaks++
		}
		returned = time.Time{}
		longest = max(longest, now.Sub(start))
	}
	if longest >= quietLimits.Total || breaks < 2 {
		t.Errorf("longest stretch without a full break = %s, full breaks = %d; want under %s and at least 2", longest, breaks, quietLimits.Total)
	}
}
