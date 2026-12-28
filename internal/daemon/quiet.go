package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/steveyegge/gastown/internal/atomicfile"
	"github.com/steveyegge/gastown/internal/planflow"
)

// quietStateFile is separate from state.json, which is reset on daemon start.
func quietStateFile(townRoot string) string {
	return filepath.Join(townRoot, "daemon", "quiet.json")
}

// LoadQuietState reads the saved quiet state. A missing file is the zero state.
func LoadQuietState(townRoot string) (planflow.Quiet, error) {
	data, err := os.ReadFile(quietStateFile(townRoot))
	if os.IsNotExist(err) {
		return planflow.Quiet{}, nil
	}
	var q planflow.Quiet
	if err == nil {
		err = json.Unmarshal(data, &q)
	}
	if err != nil {
		return planflow.Quiet{}, fmt.Errorf("reading quiet state: %w", err)
	}
	return q, nil
}

func saveQuietState(townRoot string, q planflow.Quiet) error {
	return atomicfile.EnsureDirAndWriteJSONWithPerm(quietStateFile(townRoot), q, 0o600)
}

// sendQuietNotice is a variable so tests do not alert anyone.
var sendQuietNotice = func(d *Daemon, message string) error {
	const subject = "Patrols are back: a task needs a look"
	if err := (&daemonModelCrashExecutor{daemon: d}).sendHumanAlert(subject, message); err != nil {
		return err
	}
	_ = sendModelCrashNotification(subject, message) // the mail is the durable copy
	return nil
}

// updateQuiet decides once per heartbeat whether patrols are paused and stores
// the answer in d.quiet. Whenever something cannot be read or saved, patrols run.
func (d *Daemon) updateQuiet(now time.Time) {
	townRoot := d.config.TownRoot
	cfg := d.loadOperationalConfig().GetDaemonConfig()
	prev, stateErr := LoadQuietState(townRoot)
	if !cfg.QuietWhileCodingV() && !prev.Active && prev.Notice == "" {
		d.quiet = prev
		return
	}

	limits := planflow.QuietLimits{
		Gap:   cfg.QuietGapD(),
		Task:  cfg.QuietTaskLimitD(),
		Total: cfg.QuietTotalLimitD(),
		Break: cfg.QuietBreakD(),
	}
	if stateErr != nil {
		d.logger.Printf("Quiet patrols: %v; patrols run for %s", stateErr, limits.Break)
		// How long patrols were paused is unknown, so treat Total as used up.
		prev = planflow.Quiet{Since: now.Add(-limits.Total), EndedAt: now}
	}

	next := prev
	if !cfg.QuietWhileCodingV() {
		next = prev.End(now, "quiet_while_coding is off or settings are unreadable")
	} else if ledger, err := planflow.Load(townRoot); err != nil {
		d.logger.Printf("Quiet patrols: %v; patrols run", err)
		next = prev.End(now, "the plan ledger is unreadable")
	} else {
		next = ledger.NextQuiet(prev, limits, now)
	}

	if stateErr != nil || next != prev {
		if err := saveQuietState(townRoot, next); err != nil {
			d.logger.Printf("Quiet patrols: cannot save state, patrols run: %v", err)
			d.quiet = planflow.Quiet{}
			return
		}
	}
	d.quiet = next
	if next.Active && !prev.Active {
		d.logger.Printf("Quiet patrols: paused while coding %s", next.Task)
	} else if prev.Active && !next.Active {
		d.logger.Printf("Quiet patrols: patrols return: %s", next.Reason)
	}

	if next.Notice == "" {
		return
	}
	if err := sendQuietNotice(d, next.Notice+". The Witness and Deacon are running again. See: gt plan list"); err != nil {
		d.logger.Printf("Quiet patrols: could not tell the human, will retry: %v", err)
		return
	}
	d.quiet.Notice = ""
	if err := saveQuietState(townRoot, d.quiet); err != nil {
		d.logger.Printf("Quiet patrols: could not record the sent message: %v", err)
	}
}
