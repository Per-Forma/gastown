package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/mayor"
)

type fakeLimitTmux struct {
	agents, panes map[string]string
	nudged        []string
}

func (f *fakeLimitTmux) ListSessions() ([]string, error) {
	var out []string
	for s := range f.agents {
		out = append(out, s)
	}
	return out, nil
}
func (f *fakeLimitTmux) GetEnvironment(s, _ string) (string, error) {
	if f.agents[s] == "" {
		return "", errors.New("unset")
	}
	return f.agents[s], nil
}
func (f *fakeLimitTmux) CapturePane(s string, _ int) (string, error) { return f.panes[s], nil }
func (f *fakeLimitTmux) SendKeysRaw(string, string) error            { return nil }
func (f *fakeLimitTmux) NudgeSession(s, _ string) error {
	f.nudged = append(f.nudged, s)
	return nil
}

func TestMayorSwapsAtLimitAndReturns(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "mayor"), 0755); err != nil {
		t.Fatal(err)
	}
	roles := &config.ClaudeRoles{Mayor: "claude-mayor", MayorFallback: "opencode-local", Planner: "claude-planner"}
	hq := mayor.SessionName()
	restarts := 0
	old := restartMayor
	restartMayor = func(string) error { restarts++; return nil }
	t.Cleanup(func() { restartMayor = old })
	now := time.Date(2026, 12, 27, 15, 0, 0, 0, time.Local)
	f := &fakeLimitTmux{
		agents: map[string]string{hq: "claude-mayor", "gt-rust": "claude-planner", "gt-flint": "opencode-local", "other": ""},
		panes:  map[string]string{hq: "working", "gt-rust": "planning", "gt-flint": "You've hit your limit · resets 7pm"},
	}
	step := func(at time.Time, wantRestarts int, wantLimited bool) {
		t.Helper()
		if err := superviseClaudeLimit(root, roles, f, at); err != nil {
			t.Fatal(err)
		}
		if restarts != wantRestarts {
			t.Fatalf("restarts = %d, want %d", restarts, wantRestarts)
		}
		if got := config.CheckClaudeLimit(root, at) != nil; got != wantLimited {
			t.Fatalf("limited = %v, want %v", got, wantLimited)
		}
	}
	step(now, 0, false) // a local session quoting the message is ignored

	f.panes["gt-rust"] = "You've hit your limit · resets 7pm"
	step(now, 1, true) // seen by the planner, still swaps the Mayor
	f.agents[hq] = "opencode-local"
	step(now.Add(time.Hour), 1, true) // stable while limited

	step(now.Add(4*time.Hour+time.Minute), 2, false) // reset: Claude Mayor returns
	if len(f.nudged) != 1 || f.nudged[0] != "gt-rust" {
		t.Fatalf("nudged %v", f.nudged)
	}
	f.agents[hq] = "claude-mayor"
	step(now.Add(4*time.Hour+4*time.Minute), 2, false) // old text on screen is stale
}

func TestUnknownResetIsNotExtendedForever(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "mayor"), 0755); err != nil {
		t.Fatal(err)
	}
	roles := &config.ClaudeRoles{Planner: "claude-planner"}
	f := &fakeLimitTmux{agents: map[string]string{"gt-rust": "claude-planner"}, panes: map[string]string{"gt-rust": "You've hit your limit"}}
	now := time.Now()
	for i := 0; i < 5; i++ {
		if err := superviseClaudeLimit(root, roles, f, now.Add(time.Duration(i*10)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	l, err := config.LoadClaudeLimit(root)
	if err != nil || !l.Until.Equal(now.Add(time.Hour)) {
		t.Fatalf("until = %v err = %v, want %v", l, err, now.Add(time.Hour))
	}
}

func TestOnlyHumansApprove(t *testing.T) {
	t.Setenv("GT_POLECAT", "")
	t.Setenv("GT_ROLE", "mayor")
	for name, run := range map[string]func() error{
		"approve":   func() error { return runPlanApprove(nil, []string{"x"}) },
		"send-back": func() error { return runPlanSendBack(nil, []string{"x"}) },
		"retry":     func() error { return runPlanRetry(nil, []string{"x"}) },
	} {
		if err := run(); err == nil || err.Error() != "only the human overseer can do this (running as mayor)" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestBaseBranchOverrideReplacesRigDefault(t *testing.T) {
	vars := mergeFormulaVars([]string{"base_branch=main", "test_command=go test"}, []string{"feature=x", "base_branch=plan/gt-src"})
	if got := strings.Join(vars, "\n"); extractFormulaVar(got, "base_branch") != "plan/gt-src" || strings.Contains(got, "=main") {
		t.Fatalf("vars = %v", vars)
	}
}
