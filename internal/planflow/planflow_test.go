package planflow

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/config"
)

func town(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	claude := func(effort string) *config.RuntimeConfig {
		return &config.RuntimeConfig{Provider: "claude", Hosted: true, Command: "claude", Args: []string{"--model", "claude-opus-5-6", "--effort", effort}}
	}
	s := &config.TownSettings{Type: "town-settings", Version: 1, DefaultAgent: "opencode-local",
		HostedPolicy: &config.HostedPolicy{Enabled: true, LocalAgents: []string{"opencode-local"}, PersistentAgent: "opencode-local",
			ClaudeRoles: &config.ClaudeRoles{Mayor: "cm", MayorFallback: "opencode-local", Planner: "cp", PlannerExtra: "cpx", Reviewer: "cr", PlanRequiredRigs: []string{"gastown"}}},
		Agents: map[string]*config.RuntimeConfig{
			"opencode-local": {Provider: "opencode", Command: "opencode", Args: []string{}},
			"cm":             claude("high"), "cp": claude("high"), "cpx": claude("xhigh"), "cr": claude("high"),
		}}
	data, _ := json.Marshal(s)
	for _, d := range []string{"settings", "mayor"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(config.TownSettingsPath(root), data, 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

func seed(t *testing.T, root string) {
	t.Helper()
	err := Update(root, func(l *Ledger) error {
		if err := l.Request(Plan{ID: "gt-src", Rig: "gastown", Title: "x", PlanBead: "gt-plan", Base: "main"}); err != nil {
			return err
		}
		return l.Plans["gt-src"].Submit([]Task{{Key: "T1", Bead: "gt-1", Verify: []string{"true"}}, {Key: "T2", Bead: "gt-2", Needs: []string{"T1"}, Verify: []string{"true"}}})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func edit(t *testing.T, root string, fn func(*Plan)) {
	t.Helper()
	if err := Update(root, func(l *Ledger) error { fn(l.Plans["gt-src"]); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestAuthorizeGate(t *testing.T) {
	root := town(t)
	now := time.Now()
	seed(t, root)
	check := func(name, rig, bead, agent string, leased bool, want string) Decision {
		t.Helper()
		d, err := Authorize(root, rig, bead, agent, leased, now)
		if want == "" && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: got %v, want %q", name, err, want)
		}
		return d
	}
	check("unplanned work", "gastown", "gt-x", "", false, "no approved plan")
	check("recovery lease", "gastown", "gt-x", "opencode-go", true, "")
	check("other rig", "shortener", "sh-x", "", false, "")
	check("before approval", "gastown", "gt-1", "", false, "cannot be coded yet")
	edit(t, root, func(p *Plan) { _ = p.Approve("human", now) })
	d := check("approved", "gastown", "gt-1", "", false, "")
	if d.Formula != FormulaTask || d.BaseBranch != "plan/gt-src" || d.Merge != "local" || d.Agent != "" {
		t.Errorf("task decision: %+v", d)
	}
	check("dependency", "gastown", "gt-2", "", false, "waiting for T1")
	check("coding on claude", "gastown", "gt-1", "cp", false, "local model")
	check("wrong rig", "shortener", "gt-1", "", false, "belongs to rig")
	edit(t, root, func(p *Plan) { p.Tasks[0].Status = TaskCoded; p.Tasks[0].ReviewBead = "gt-r" })
	check("awaiting review", "gastown", "gt-1", "", false, "already coded")
	if d := check("review", "gastown", "gt-r", "", false, ""); d.Agent != "cr" || !d.ReviewOnly {
		t.Errorf("review decision: %+v", d)
	}
	check("review on local model", "gastown", "gt-r", "opencode-local", false, "must run on cr")
	edit(t, root, func(p *Plan) { p.Status = PlanQueued; p.Extra = true })
	if d := check("extra plan", "gastown", "gt-plan", "", false, ""); d.Agent != "cpx" {
		t.Errorf("extra plan agent: %+v", d)
	}
	if err := config.SaveClaudeLimit(root, config.ClaudeLimit{Until: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := Authorize(root, "gastown", "gt-plan", "", false, now); !errors.Is(err, config.ErrClaudeLimited) {
		t.Errorf("limited plan: %v", err)
	}
}

func TestBaseFor(t *testing.T) {
	root := town(t)
	seed(t, root)
	edit(t, root, func(p *Plan) { p.Tasks[0].ReviewBead = "gt-r" })
	for bead, want := range map[string]string{"gt-plan": "plan/gt-src", "gt-1": "plan/gt-src", "gt-r": "plan-task/gt-src/T1", "gt-other": "", "": ""} {
		if got := BaseFor(root, bead); got != want {
			t.Errorf("BaseFor(%q) = %q, want %q", bead, got, want)
		}
	}
}

func TestSchedulingAndRejectionLadder(t *testing.T) {
	root := town(t)
	seed(t, root)
	l, _ := Load(root)
	p := l.Plans["gt-src"]
	if got := l.Next(true); len(got) != 0 {
		t.Fatalf("dispatched before approval: %v", got)
	}
	_ = p.Approve("human", time.Now())
	code := func() {
		t.Helper()
		got := l.Next(false)
		if len(got) != 1 || got[0] != (Action{"task", "gt-src", "T1"}) {
			t.Fatalf("next: %v", got)
		}
		if err := l.MarkDispatched(got[0]); err != nil {
			t.Fatal(err)
		}
		if got := l.Next(false); len(got) != 0 {
			t.Fatalf("second coder started: %v", got)
		}
		_ = p.Tasks[0].Coded("abc")
		if got := l.Next(false); len(got) != 0 {
			t.Fatalf("review started while limited: %v", got)
		}
		if got := l.Next(true); len(got) != 1 || got[0].Stage != "review" {
			t.Fatalf("review: %v", got)
		}
	}
	code()
	p.Reject(&p.Tasks[0], "bad")
	code()
	p.Reject(&p.Tasks[0], "bad again")
	if p.Status != PlanQueued || p.Revise != "T1" {
		t.Fatalf("after two rejections: %+v", p)
	}
	if err := p.Submit([]Task{{Key: "T1", Title: "clearer", Verify: []string{"true"}}}); err != nil {
		t.Fatal(err)
	}
	if p.Status != PlanAwaiting || p.Tasks[0].Bead != "gt-1" {
		t.Fatalf("revision must wait for approval and keep its bead: %+v", p)
	}
	_ = p.Approve("human", time.Now())
	code()
	p.Reject(&p.Tasks[0], "x")
	code()
	p.Reject(&p.Tasks[0], "y")
	if p.Status != PlanNeedsHuman {
		t.Fatalf("status %s", p.Status)
	}
}

func TestLaunchLoopStops(t *testing.T) {
	root := town(t)
	seed(t, root)
	l, _ := Load(root)
	_ = l.Plans["gt-src"].Approve("human", time.Now())
	var err error
	for i := 0; i < 10 && err == nil; i++ {
		err = l.MarkDispatched(Action{"task", "gt-src", "T1"})
		l.Requeue(func(string) bool { return true })
	}
	if !errors.Is(err, ErrExhausted) || l.Plans["gt-src"].Status != PlanNeedsHuman {
		t.Fatalf("err=%v status=%s", err, l.Plans["gt-src"].Status)
	}
	if err := l.Plans["gt-src"].Retry(); err != nil || l.Plans["gt-src"].Status != PlanApproved {
		t.Fatalf("retry: err=%v status=%s", err, l.Plans["gt-src"].Status)
	}
	if got := l.Next(true); len(got) != 1 {
		t.Fatalf("retry does not resume: %v", got)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := Git(dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDependentTaskSeesAcceptedWork(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "root")
	p := &Plan{ID: "gt-src"}
	if _, err := EnsureBranch(repo, p.Branch(), "main"); err != nil {
		t.Fatal(err)
	}
	commit := func(branch, file, body string) string {
		git(t, repo, "checkout", "-q", "-b", branch, p.Branch())
		if err := os.WriteFile(filepath.Join(repo, file), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		git(t, repo, "add", file)
		git(t, repo, "commit", "-q", "-m", file)
		return git(t, repo, "rev-parse", "HEAD")
	}
	empty := git(t, repo, "rev-parse", p.Branch())
	if err := PinTask(repo, p, "T1", empty); err == nil {
		t.Error("accepted a submission with no commits")
	}
	t1 := &Task{Key: "T1", Head: commit("w1", "a.txt", "one\n"), Verify: []string{"test -f a.txt", "false"}}
	if err := PinTask(repo, p, "T1", t1.Head); err != nil {
		t.Fatal(err)
	}
	failure, err := MergeVerified(repo, p, t1)
	if err != nil || !strings.Contains(failure, "verify command failed: false") {
		t.Fatalf("failure=%q err=%v", failure, err)
	}
	if git(t, repo, "rev-parse", p.Branch()) != empty {
		t.Fatal("plan branch moved after a failed verification")
	}
	t1.Verify = []string{"test -f a.txt"}
	if failure, err := MergeVerified(repo, p, t1); err != nil || failure != "" {
		t.Fatalf("failure=%q err=%v", failure, err)
	}
	stale := commit("w2", "b.txt", "x")
	if git(t, repo, "show", stale+":a.txt") != "one" {
		t.Error("dependent task does not see accepted work")
	}
	if PathExists(repo, p.Branch(), "missing") || !PathExists(repo, p.Branch(), "a.txt") {
		t.Error("PathExists is wrong")
	}
	if got := git(t, repo, "worktree", "list"); strings.Contains(got, "gt-plan-verify") {
		t.Errorf("scratch worktree left behind: %s", got)
	}
}

func goodTask(key string, needs ...string) TaskSpec {
	spec := ""
	for _, h := range requiredSpecHeadings {
		spec += "## " + h + "\ntext\n"
	}
	return TaskSpec{Key: key, Title: "Do it", Needs: needs, Files: []FileRef{{"a.go", "modify"}},
		TestFiles: []string{"a_test.go"}, Verify: []string{"go test ./a"}, Spec: spec + "```\nx\n```\n"}
}

func TestValidateSubmission(t *testing.T) {
	doc := "# Context\n# Out of scope\n# Task list\n"
	exists := func(p string) bool { return p == "a.go" }
	if got := ValidateSubmission(doc, []TaskSpec{goodTask("T1"), goodTask("T2", "T1")}, "", nil, exists); len(got) != 0 {
		t.Fatalf("valid plan refused: %v", got)
	}
	cases := map[string]func(*TaskSpec){
		"does not exist":          func(s *TaskSpec) { s.Files[0].Path = "invented.go" },
		"exact verify command":    func(s *TaskSpec) { s.Verify = nil },
		"needs test_files":        func(s *TaskSpec) { s.TestFiles = nil },
		"no pseudocode block":     func(s *TaskSpec) { s.Spec = strings.ReplaceAll(s.Spec, "```", "") },
		"heading \"Tests first\"": func(s *TaskSpec) { s.Spec = strings.ReplaceAll(s.Spec, "## Tests first", "") },
		"not an earlier task":     func(s *TaskSpec) { s.Needs = []string{"T9"} },
	}
	for want, mutate := range cases {
		task := goodTask("T1")
		mutate(&task)
		if got := strings.Join(ValidateSubmission(doc, []TaskSpec{task}, "", nil, exists), "\n"); !strings.Contains(got, want) {
			t.Errorf("want %q, got %q", want, got)
		}
	}
}

func TestDetectLimit(t *testing.T) {
	loc, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Skip(err)
	}
	now := time.Date(2026, 12, 27, 15, 0, 0, 0, loc)
	cases := []struct {
		name, pane string
		limited    bool
		want       time.Time
	}{
		{"working", "Reviewing code\n❯", false, time.Time{}},
		{"mentions limits", "the rate limit handler resets the counter", false, time.Time{}},
		{"session", "You've hit your limit · resets 7pm (America/Denver)\n❯", true, time.Date(2026, 12, 27, 19, 0, 0, 0, loc)},
		{"curly quote and minutes", "You’ve hit your session limit · resets 7:30pm (America/Denver)", true, time.Date(2026, 12, 27, 19, 30, 0, 0, loc)},
		{"weekly", "You've hit your weekly limit · resets Jan 2, 9am (America/Denver)", true, time.Date(2027, 1, 2, 9, 0, 0, 0, loc)},
		{"weekly without date", "You've hit your weekly limit · resets 9am (America/Denver)", true, time.Date(2026, 12, 28, 9, 0, 0, 0, loc)},
		{"weekly just reset", "You've hit your weekly limit · resets 2:30pm (America/Denver)", false, time.Time{}},
		{"already reset", "You've hit your limit · resets 2pm (America/Denver)", false, time.Time{}},
		{"unknown reset", "You've hit your limit", true, now.Add(time.Hour)},
	}
	for _, tc := range cases {
		until, _, limited := DetectLimit(tc.pane, now)
		if limited != tc.limited || (limited && !until.Equal(tc.want)) {
			t.Errorf("%s: limited=%v until=%v", tc.name, limited, until)
		}
	}
}

func TestRestartKeepsHostedAgent(t *testing.T) {
	root := town(t)
	if err := RecordAgent(root, "gastown/rust", "cp"); err != nil {
		t.Fatal(err)
	}
	if got := RecordedAgent(root, "gastown/rust"); got != "cp" {
		t.Fatalf("got %q", got)
	}
	if err := RecordAgent(root, "gastown/rust", ""); err != nil {
		t.Fatal(err)
	}
	if got := RecordedAgent(root, "gastown/rust"); got != "" {
		t.Fatalf("stale agent %q would run coding work on Claude", got)
	}
}

func TestCodingSince(t *testing.T) {
	p := &Plan{ID: "gt-a", Status: PlanApproved, Tasks: []Task{{Key: "T1", Bead: "gt-1", Status: TaskPending}}}
	l := &Ledger{Plans: map[string]*Plan{"gt-a": p}}
	task := &p.Tasks[0]
	launch := func() {
		t.Helper()
		if err := l.MarkDispatched(Action{Stage: "task", Plan: "gt-a", Task: "T1"}); err != nil {
			t.Fatal(err)
		}
	}

	launch()
	if task.CodingSince.IsZero() {
		t.Fatal("first launch did not record a start time")
	}

	first := time.Now().Add(-30 * time.Minute)
	task.CodingSince = first
	l.Requeue(func(string) bool { return true })
	launch()
	if !task.CodingSince.Equal(first) {
		t.Errorf("relaunch of a vanished worker moved the start to %s", task.CodingSince)
	}

	if err := task.Coded("abc"); err != nil {
		t.Fatal(err)
	}
	p.Reject(task, "bad")
	launch()
	if task.CodingSince.Equal(first) {
		t.Error("a new attempt after a rejection kept the old start time")
	}

	// A task launched by an older gt has no start time.
	task.CodingSince = time.Time{}
	l.Requeue(func(string) bool { return true })
	launch()
	if task.CodingSince.IsZero() {
		t.Error("relaunch did not fill in a missing start time")
	}

	data, err := json.Marshal([]Task{{Key: "T1"}, *task})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), `"coding_since"`); got != 1 {
		t.Errorf("coding_since appears %d times, want only on the launched task: %s", got, data)
	}
}
