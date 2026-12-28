package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/planflow"
)

// quietTown is a scratch town. It has no tmux, Dolt or agents.
type quietTown struct {
	d     *Daemon
	root  string
	logs  *strings.Builder
	sent  []string // messages the human got
	fail  bool     // make sending fail
	clock time.Time
}

func newQuietTown(t *testing.T) *quietTown {
	t.Helper()
	town := &quietTown{root: t.TempDir(), logs: &strings.Builder{}, clock: time.Now().Round(0)}
	town.restart()
	original := sendQuietNotice
	t.Cleanup(func() { sendQuietNotice = original })
	sendQuietNotice = func(_ *Daemon, message string) error {
		if town.fail {
			return errors.New("mail is down")
		}
		town.sent = append(town.sent, message)
		return nil
	}
	town.settings(t, `{"quiet_while_coding": true}`)
	return town
}

// restart replaces the daemon, losing everything it held in memory.
func (q *quietTown) restart() {
	q.d = &Daemon{config: &Config{TownRoot: q.root}, logger: log.New(q.logs, "", 0), ctx: context.Background()}
}

func (q *quietTown) write(t *testing.T, name, content string) {
	t.Helper()
	path := filepath.Join(q.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (q *quietTown) settings(t *testing.T, daemonSettings string) {
	t.Helper()
	q.write(t, "settings/config.json", `{"type":"town-settings","version":1,"operational":{"daemon":`+daemonSettings+`}}`)
}

// task puts one task in the ledger with the given status and coding start.
func (q *quietTown) task(t *testing.T, status string, since time.Time) {
	t.Helper()
	data, err := json.Marshal(planflow.Ledger{Version: 1, Plans: map[string]*planflow.Plan{"gt-a": {
		ID: "gt-a", Status: planflow.PlanApproved, Tasks: []planflow.Task{{Key: "T1", Status: status, CodingSince: since}}}}})
	if err != nil {
		t.Fatal(err)
	}
	q.write(t, "mayor/plans.json", string(data))
}

// beat moves the clock and decides again. It returns whether patrols are paused.
func (q *quietTown) beat(minutes int) bool {
	q.clock = q.clock.Add(time.Duration(minutes) * time.Minute)
	q.d.updateQuiet(q.clock)
	return q.d.quiet.Active
}

func TestUpdateQuietSwitchOffChangesNothing(t *testing.T) {
	town := newQuietTown(t)
	town.settings(t, `{}`)
	town.task(t, planflow.TaskCoding, town.clock)
	if town.beat(1) {
		t.Fatal("quiet with the switch off")
	}
	if _, err := os.Stat(quietStateFile(town.root)); !os.IsNotExist(err) {
		t.Errorf("state file was written with the switch off (err=%v)", err)
	}
	if town.logs.Len() != 0 {
		t.Errorf("logged with the switch off: %s", town.logs)
	}
}

func TestUpdateQuietTurningSwitchOffBringsPatrolsBack(t *testing.T) {
	town := newQuietTown(t)
	town.task(t, planflow.TaskCoding, town.clock)
	if !town.beat(1) {
		t.Fatal("not quiet while coding")
	}
	town.settings(t, `{"quiet_while_coding": false}`)
	if town.beat(3) {
		t.Fatal("still quiet after the switch was turned off")
	}
	if !town.d.quiet.EndedAt.Equal(town.clock) {
		t.Errorf("EndedAt = %s, want %s", town.d.quiet.EndedAt, town.clock)
	}
}

func TestUpdateQuietRunsPatrolsWhenFilesAreUnreadable(t *testing.T) {
	for name, file := range map[string]string{"settings": "settings/config.json", "ledger": "mayor/plans.json"} {
		t.Run(name, func(t *testing.T) {
			town := newQuietTown(t)
			town.task(t, planflow.TaskCoding, town.clock)
			if !town.beat(1) {
				t.Fatal("not quiet while coding")
			}
			town.write(t, file, "{broken")
			if town.beat(3) {
				t.Fatalf("still quiet with a broken %s", file)
			}
		})
	}
}

func TestUpdateQuietBrokenStateGivesPatrolsABreak(t *testing.T) {
	town := newQuietTown(t)
	town.task(t, planflow.TaskCoding, town.clock)
	town.write(t, "daemon/quiet.json", "{broken")
	if town.beat(1) {
		t.Fatal("quiet with a broken state file")
	}
	if _, err := LoadQuietState(town.root); err != nil {
		t.Fatalf("broken state was not replaced: %v", err)
	}
	if town.beat(19) {
		t.Fatal("quiet before patrols had 20 minutes")
	}
	if !town.beat(1) {
		t.Fatal("quiet did not resume after the break")
	}
}

func TestUpdateQuietRunsPatrolsWhenStateCannotBeSaved(t *testing.T) {
	town := newQuietTown(t)
	town.task(t, planflow.TaskCoding, town.clock)
	town.write(t, "daemon", "a file where the directory should be")
	if town.beat(1) {
		t.Fatal("quiet although the limits cannot be saved")
	}
	if !town.d.quiet.EndedAt.IsZero() {
		t.Error("an unsaved state must not give the Deacon extra grace")
	}
}

func TestUpdateQuietLimitsSurviveRestart(t *testing.T) {
	town := newQuietTown(t)
	for i := 0; i < 60; i++ { // 3 hours of short tasks, restarting every time
		town.task(t, planflow.TaskCoding, town.clock)
		if !town.beat(3) && i < 59 {
			t.Fatalf("quiet ended after %d minutes: %s", 3*i, town.d.quiet.Reason)
		}
		town.restart()
	}
	town.task(t, planflow.TaskCoding, town.clock)
	if town.beat(3) {
		t.Fatal("still quiet after 3 hours")
	}
	town.restart()
	if town.beat(17) {
		t.Fatal("break cut short by a restart")
	}
}

func TestUpdateQuietTellsHumanOnce(t *testing.T) {
	town := newQuietTown(t)
	town.task(t, planflow.TaskCoding, town.clock)
	town.beat(1)
	town.fail = true
	if town.beat(60) {
		t.Fatal("still quiet after 61 minutes on one task")
	}
	town.fail = false
	for i := 0; i < 3; i++ {
		town.restart()
		if town.beat(3) {
			t.Fatal("quiet resumed for the same task")
		}
	}
	if len(town.sent) != 1 || !strings.Contains(town.sent[0], "gt-a T1 has been coding for 61 minutes") {
		t.Fatalf("messages = %q, want exactly one about gt-a T1", town.sent)
	}
}
