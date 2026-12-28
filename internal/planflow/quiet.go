package planflow

import (
	"fmt"
	"sort"
	"time"
)

// QuietLimits bound how long patrols may be paused while a task is coded.
type QuietLimits struct {
	Gap   time.Duration // patrols stay paused this long with nothing coding
	Task  time.Duration // patrols return when one attempt has been coding this long
	Total time.Duration // patrols return when they have been paused this long
	Break time.Duration // patrols must run this long before Total starts again
}

// Quiet is the state of quiet patrols. The daemon saves it between heartbeats,
// so the limits survive a daemon restart.
type Quiet struct {
	Active     bool      `json:"active"`
	Task       string    `json:"task,omitempty"`       // last task seen coding, such as "gt-abc T2"
	Since      time.Time `json:"since,omitzero"`       // start of the period limited by Total
	LastCoding time.Time `json:"last_coding,omitzero"` // last heartbeat that saw a task coding
	EndedAt    time.Time `json:"ended_at,omitzero"`    // when patrols last returned
	Reason     string    `json:"reason,omitempty"`     // why patrols last returned
	Notice     string    `json:"notice,omitempty"`     // message the human has not been sent yet
}

// End returns q with patrols running. It changes nothing if they already run.
func (q Quiet) End(now time.Time, reason string) Quiet {
	if q.Active {
		q.Active, q.EndedAt, q.Reason = false, now, reason
	}
	return q
}

// coding returns the task being coded, or "". A non-empty blocked says why
// patrols must run even though that task is being coded.
func (l *Ledger) coding(limit time.Duration, now time.Time) (task, blocked string) {
	ids := make([]string, 0, len(l.Plans))
	for id := range l.Plans {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := l.Plans[id]
		if p == nil || p.Status != PlanApproved {
			continue
		}
		for _, t := range p.Tasks {
			if t.Status != TaskCoding {
				continue
			}
			task = id + " " + t.Key
			age := now.Sub(t.CodingSince)
			if t.CodingSince.IsZero() || age < 0 {
				return task, "has no usable start time"
			}
			if age >= limit {
				return task, fmt.Sprintf("has been coding for %d minutes", int(age.Minutes()))
			}
		}
	}
	return task, ""
}

// NextQuiet returns the quiet state that follows q. It has no side effects.
func (l *Ledger) NextQuiet(q Quiet, lim QuietLimits, now time.Time) Quiet {
	task, blocked := l.coding(lim.Task, now)
	if blocked != "" {
		if q.Active {
			q.Notice = task + " " + blocked
		}
		return q.End(now, task+" "+blocked)
	}
	if !q.Active {
		if task == "" {
			return q
		}
		// A shorter return than Break does not count as a break, so Total keeps
		// running from the earlier start.
		if q.Since.IsZero() || now.Sub(q.EndedAt) >= lim.Break {
			q.Since = now
		}
	}
	if paused := now.Sub(q.Since); paused < 0 || paused >= lim.Total {
		return q.End(now, fmt.Sprintf("patrols are due a %s break", lim.Break))
	}
	if task != "" {
		q.Active, q.Task, q.LastCoding = true, task, now
		return q
	}
	if now.Sub(q.LastCoding) >= lim.Gap {
		return q.End(now, "nothing is being coded")
	}
	return q
}
