// Package planflow tracks work that Claude plans, a human approves, a local
// model codes, and Claude reviews. It owns state rules only; callers perform
// the side effects (slinging, mail, tmux).
package planflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/steveyegge/gastown/internal/atomicfile"
	"github.com/steveyegge/gastown/internal/config"
)

// Plan statuses.
const (
	PlanQueued     = "queued"            // waiting for a planner
	PlanPlanning   = "planning"          // planner session dispatched
	PlanAwaiting   = "awaiting-approval" // waiting for the human
	PlanApproved   = "approved"          // tasks may be coded
	PlanComplete   = "complete"          // all tasks accepted
	PlanNeedsHuman = "needs-human"       // automatic attempts exhausted
)

// Task statuses.
const (
	TaskPending   = "pending"
	TaskCoding    = "coding"
	TaskCoded     = "coded"
	TaskReviewing = "reviewing"
	TaskAccepted  = "accepted"
	TaskReplan    = "replan"
)

// Formulas used for each stage.
const (
	FormulaPlan   = "mol-claude-plan"
	FormulaTask   = "mol-plan-task"
	FormulaReview = "mol-claude-review"
)

const (
	maxAttempts   = 2 // rejected coding attempts before the planner is asked again
	maxDispatches = 4 // consecutive launches of one stage without a result
)

// Task is one coding unit from an approved plan.
type Task struct {
	Key        string   `json:"key"`
	Bead       string   `json:"bead"`
	Title      string   `json:"title"`
	Needs      []string `json:"needs,omitempty"`
	Verify     []string `json:"verify"`
	Status     string   `json:"status"`
	Attempts   int      `json:"attempts,omitempty"`
	Replanned  bool     `json:"replanned,omitempty"`
	Dispatches int      `json:"dispatches,omitempty"`
	Head       string   `json:"head,omitempty"`
	ReviewBead string   `json:"review_bead,omitempty"`
	Feedback   string   `json:"feedback,omitempty"`
	// CodingSince is when the current coding attempt was first launched.
	CodingSince time.Time `json:"coding_since,omitzero"`
}

// Plan is one request moving through the workflow. ID is the source bead.
type Plan struct {
	ID         string    `json:"id"`
	Rig        string    `json:"rig"`
	Title      string    `json:"title"`
	Extra      bool      `json:"extra,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Base       string    `json:"base"`
	BaseSHA    string    `json:"base_sha,omitempty"`
	Status     string    `json:"status"`
	PlanBead   string    `json:"plan_bead"`
	Revise     string    `json:"revise,omitempty"` // task key being replanned
	Feedback   string    `json:"feedback,omitempty"`
	Dispatches int       `json:"dispatches,omitempty"`
	Tasks      []Task    `json:"tasks,omitempty"`
	ApprovedBy string    `json:"approved_by,omitempty"`
	ApprovedAt time.Time `json:"approved_at,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Ledger is the durable workflow state.
type Ledger struct {
	Version int              `json:"version"`
	Plans   map[string]*Plan `json:"plans"`
	// Direct holds beads a human released for coding without a plan.
	Direct map[string]string `json:"direct,omitempty"`
	// Agents maps "<rig>/<polecat>" to the hosted alias it was started with, so
	// a session restart cannot silently move planning onto the local model.
	Agents map[string]string `json:"agents,omitempty"`
}

// Branch is the local branch that accumulates accepted work.
func (p *Plan) Branch() string { return "plan/" + p.ID }

// TaskBranch pins the submitted commit of a task for review.
func (p *Plan) TaskBranch(key string) string { return "plan-task/" + p.ID + "/" + key }

// IsLocalBranch reports whether base names a workflow branch that exists only
// locally and must not be looked up under origin/.
func IsLocalBranch(base string) bool {
	return strings.HasPrefix(base, "plan/") || strings.HasPrefix(base, "plan-task/")
}

// Task returns the task with the given key.
func (p *Plan) Task(key string) *Task {
	for i := range p.Tasks {
		if p.Tasks[i].Key == key {
			return &p.Tasks[i]
		}
	}
	return nil
}

func (p *Plan) ready(t *Task) bool {
	for _, need := range t.Needs {
		if dep := p.Task(need); dep == nil || dep.Status != TaskAccepted {
			return false
		}
	}
	return true
}

// Dir returns the directory holding a plan's documents.
func Dir(townRoot, id string) string { return filepath.Join(townRoot, "plans", id) }

func ledgerPath(townRoot string) string { return filepath.Join(townRoot, "mayor", "plans.json") }

// Load reads the ledger without locking.
func Load(townRoot string) (*Ledger, error) {
	l := &Ledger{Version: 1}
	data, err := os.ReadFile(ledgerPath(townRoot))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(data, l); err != nil {
			return nil, fmt.Errorf("parsing plan ledger: %w", err)
		}
	}
	if l.Plans == nil {
		l.Plans = map[string]*Plan{}
	}
	if l.Direct == nil {
		l.Direct = map[string]string{}
	}
	if l.Agents == nil {
		l.Agents = map[string]string{}
	}
	return l, nil
}

// Update runs fn under an exclusive lock and saves the ledger if it succeeds.
func Update(townRoot string, fn func(*Ledger) error) error {
	dir := filepath.Join(townRoot, "mayor", ".runtime")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	fl := flock.New(filepath.Join(dir, "plans.lock"))
	if err := fl.Lock(); err != nil {
		return fmt.Errorf("locking plan ledger: %w", err)
	}
	defer func() { _ = fl.Unlock() }()
	l, err := Load(townRoot)
	if err != nil {
		return err
	}
	if err := fn(l); err != nil {
		return err
	}
	return atomicfile.WriteJSON(ledgerPath(townRoot), l)
}

// Ref locates what a bead means to the workflow.
type Ref struct {
	Plan  *Plan
	Task  *Task
	Stage string // "plan", "task", "review" or "source"
}

// Find returns the workflow role of a bead, or nil when it has none.
func (l *Ledger) Find(bead string) *Ref {
	for _, p := range l.Plans {
		if p.PlanBead == bead {
			return &Ref{Plan: p, Stage: "plan"}
		}
		for i := range p.Tasks {
			t := &p.Tasks[i]
			if t.Bead == bead {
				return &Ref{Plan: p, Task: t, Stage: "task"}
			}
			if t.ReviewBead != "" && t.ReviewBead == bead {
				return &Ref{Plan: p, Task: t, Stage: "review"}
			}
		}
		if p.ID == bead {
			return &Ref{Plan: p, Stage: "source"}
		}
	}
	return nil
}

// BaseFor returns the local branch a planned bead starts from, or "".
func BaseFor(townRoot, bead string) string {
	l, err := Load(townRoot)
	if err != nil || bead == "" {
		return ""
	}
	ref := l.Find(bead)
	if ref == nil {
		return ""
	}
	switch ref.Stage {
	case "plan", "task":
		return ref.Plan.Branch()
	case "review":
		return ref.Plan.TaskBranch(ref.Task.Key)
	}
	return ""
}

// Decision is how an authorized bead must be dispatched. Zero values mean the
// workflow has no opinion.
type Decision struct {
	Agent      string
	Formula    string
	BaseBranch string
	Merge      string
	ReviewOnly bool
}

// Authorize is the single gate for dispatching a bead to a rig worker.
func Authorize(townRoot, rig, bead, agent string, leased bool, now time.Time) (Decision, error) {
	policy, err := config.LoadHostedPolicy(townRoot)
	if err != nil {
		return Decision{}, err
	}
	if policy == nil || policy.ClaudeRoles == nil {
		return Decision{}, nil
	}
	roles := policy.ClaudeRoles
	l, err := Load(townRoot)
	if err != nil {
		return Decision{}, err
	}
	ref := l.Find(bead)
	if ref == nil || ref.Stage == "source" {
		if !roles.RequiresPlan(rig) || leased || l.Direct[bead] != "" {
			return Decision{}, nil
		}
		if ref != nil {
			return Decision{}, fmt.Errorf("%s is being handled by a plan (%s); its tasks are dispatched automatically", bead, ref.Plan.Status)
		}
		return Decision{}, fmt.Errorf("%s has no approved plan; rig %s requires one. Run: gt plan request %s --rig %s", bead, rig, bead, rig)
	}
	p, t := ref.Plan, ref.Task
	if rig != p.Rig {
		return Decision{}, fmt.Errorf("%s belongs to rig %s, not %s", bead, p.Rig, rig)
	}
	switch ref.Stage {
	case "plan", "review":
		want := roles.Reviewer
		d := Decision{Formula: FormulaReview, ReviewOnly: true}
		if ref.Stage == "plan" {
			if p.Status != PlanQueued && p.Status != PlanPlanning {
				return Decision{}, fmt.Errorf("plan %s is %s; nothing to plan", p.ID, p.Status)
			}
			want = roles.Planner
			if p.Extra {
				want = roles.PlannerExtra
			}
			d.Formula, d.BaseBranch = FormulaPlan, p.Branch()
		} else {
			if t.Status != TaskCoded && t.Status != TaskReviewing {
				return Decision{}, fmt.Errorf("task %s is %s; nothing to review", t.Key, t.Status)
			}
			d.BaseBranch = p.TaskBranch(t.Key)
		}
		if want == "" {
			return Decision{}, fmt.Errorf("no Claude agent configured for %s work", ref.Stage)
		}
		if agent != "" && agent != want {
			return Decision{}, fmt.Errorf("%s work must run on %s, not %s", ref.Stage, want, agent)
		}
		if err := config.CheckClaudeLimit(townRoot, now); err != nil {
			return Decision{}, err
		}
		d.Agent = want
		return d, nil
	default:
		if p.Status != PlanApproved {
			return Decision{}, fmt.Errorf("plan %s is %s; task %s cannot be coded yet", p.ID, p.Status, t.Key)
		}
		if t.Status != TaskPending && t.Status != TaskCoding {
			return Decision{}, fmt.Errorf("task %s is already %s", t.Key, t.Status)
		}
		if !p.ready(t) {
			return Decision{}, fmt.Errorf("task %s is waiting for %s", t.Key, strings.Join(t.Needs, ", "))
		}
		if roles.OnDemand(agent) || (roles.Mayor != "" && agent == roles.Mayor) {
			return Decision{}, fmt.Errorf("coding tasks run on the local model, not %s", agent)
		}
		return Decision{Formula: FormulaTask, BaseBranch: p.Branch(), Merge: "local"}, nil
	}
}

// Request registers a plan. The caller has already created planBead.
func (l *Ledger) Request(p Plan) error {
	if old := l.Plans[p.ID]; old != nil && old.Status != PlanComplete {
		return fmt.Errorf("%s already has a plan (%s)", p.ID, old.Status)
	}
	p.Status, p.UpdatedAt = PlanQueued, time.Now()
	l.Plans[p.ID] = &p
	return nil
}

// Submit stores a finished plan and stops for approval.
func (p *Plan) Submit(tasks []Task) error {
	if p.Status != PlanPlanning && p.Status != PlanQueued {
		return fmt.Errorf("plan %s is %s; it is not being planned", p.ID, p.Status)
	}
	if p.Revise != "" {
		t := p.Task(p.Revise)
		if len(tasks) != 1 || t == nil || tasks[0].Key != p.Revise {
			return fmt.Errorf("this is a revision: submit only task %s", p.Revise)
		}
		t.Title, t.Verify = tasks[0].Title, tasks[0].Verify
		t.Status, t.Attempts, t.Dispatches, t.Replanned = TaskPending, 0, 0, true
	} else {
		for i := range tasks {
			tasks[i].Status = TaskPending
		}
		p.Tasks = tasks
	}
	p.Status, p.Revise, p.Feedback, p.Dispatches, p.UpdatedAt = PlanAwaiting, "", "", 0, time.Now()
	return nil
}

// Approve releases a plan for coding.
func (p *Plan) Approve(by string, now time.Time) error {
	if p.Status != PlanAwaiting {
		return fmt.Errorf("plan %s is %s, not %s", p.ID, p.Status, PlanAwaiting)
	}
	p.Status, p.ApprovedBy, p.ApprovedAt, p.UpdatedAt = PlanApproved, by, now, now
	return nil
}

// SendBack returns an unapproved plan to the planner with feedback.
func (p *Plan) SendBack(feedback string) error {
	if p.Status != PlanAwaiting && p.Status != PlanNeedsHuman {
		return fmt.Errorf("plan %s is %s; only a submitted plan can be sent back", p.ID, p.Status)
	}
	if p.Revise == "" {
		for _, t := range p.Tasks {
			if t.Status != TaskPending {
				return fmt.Errorf("plan %s already has work done; use 'gt plan retry %s'", p.ID, p.ID)
			}
		}
	}
	p.Status, p.Feedback, p.Dispatches, p.UpdatedAt = PlanQueued, feedback, 0, time.Now()
	return nil
}

// Retry resumes a plan that stopped for a human, keeping accepted work.
func (p *Plan) Retry() error {
	if p.Status != PlanNeedsHuman {
		return fmt.Errorf("plan %s is %s; only a stopped plan can be retried", p.ID, p.Status)
	}
	p.Status = PlanQueued
	if p.Revise == "" && len(p.Tasks) > 0 {
		p.Status, p.Feedback = PlanApproved, ""
	}
	p.Dispatches, p.UpdatedAt = 0, time.Now()
	for i := range p.Tasks {
		p.Tasks[i].Dispatches = 0
	}
	return nil
}

// Coded records a finished coding attempt.
func (t *Task) Coded(head string) error {
	if t.Status != TaskCoding && t.Status != TaskPending {
		return fmt.Errorf("task %s is %s, not being coded", t.Key, t.Status)
	}
	t.Status, t.Head, t.ReviewBead, t.Dispatches = TaskCoded, head, "", 0
	return nil
}

// Accept marks a task merged into the plan branch.
func (p *Plan) Accept(t *Task) {
	t.Status, t.Feedback, t.Dispatches = TaskAccepted, "", 0
	p.UpdatedAt = time.Now()
	for i := range p.Tasks {
		if p.Tasks[i].Status != TaskAccepted {
			return
		}
	}
	p.Status = PlanComplete
}

// Reject returns a task to the coder, then once to the planner, then a human.
func (p *Plan) Reject(t *Task, feedback string) {
	t.Attempts++
	t.Feedback, t.Dispatches, p.UpdatedAt = feedback, 0, time.Now()
	switch {
	case t.Attempts < maxAttempts:
		t.Status = TaskPending
	case !t.Replanned:
		t.Status = TaskReplan
		p.Status, p.Revise, p.Feedback, p.Dispatches = PlanQueued, t.Key, feedback, 0
	default:
		t.Status = TaskReplan
		p.Status, p.Revise, p.Feedback = PlanNeedsHuman, t.Key, feedback
	}
}

// Escalate skips remaining coding attempts for a task the coder cannot do.
func (p *Plan) Escalate(t *Task, feedback string) {
	t.Attempts = maxAttempts - 1
	p.Reject(t, feedback)
}

// Action is one dispatch the scheduler should perform.
type Action struct {
	Stage string // "plan", "task" or "review"
	Plan  string
	Task  string
}

// Requeue returns stages whose worker vanished to their waiting state.
func (l *Ledger) Requeue(gone func(bead string) bool) {
	for _, p := range l.Plans {
		if p.Status == PlanPlanning && gone(p.PlanBead) {
			p.Status = PlanQueued
		}
		for i := range p.Tasks {
			t := &p.Tasks[i]
			if t.Status == TaskCoding && gone(t.Bead) {
				t.Status = TaskPending
			}
			if t.Status == TaskReviewing && gone(t.ReviewBead) {
				t.Status = TaskCoded
			}
		}
	}
}

// Next picks what to dispatch now: at most one Claude session and one coding
// task at a time, so the usage limit and local model slots are not flooded.
func (l *Ledger) Next(claudeAvailable bool) []Action {
	ids := make([]string, 0, len(l.Plans))
	claudeBusy, codingBusy := false, false
	for id, p := range l.Plans {
		ids = append(ids, id)
		claudeBusy = claudeBusy || p.Status == PlanPlanning
		for _, t := range p.Tasks {
			claudeBusy = claudeBusy || t.Status == TaskReviewing
			codingBusy = codingBusy || t.Status == TaskCoding
		}
	}
	sort.Strings(ids)
	var claude, coding *Action
	for _, id := range ids {
		p := l.Plans[id]
		if p.Status == PlanApproved {
			for i := range p.Tasks {
				t := &p.Tasks[i]
				// Reviews outrank new plans: they unblock work in progress.
				if t.Status == TaskCoded && (claude == nil || claude.Stage == "plan") {
					claude = &Action{"review", id, t.Key}
				}
				if t.Status == TaskPending && p.ready(t) && coding == nil {
					coding = &Action{"task", id, t.Key}
				}
			}
		}
		if p.Status == PlanQueued && claude == nil {
			claude = &Action{Stage: "plan", Plan: id}
		}
	}
	var out []Action
	if claude != nil && claudeAvailable && !claudeBusy {
		out = append(out, *claude)
	}
	if coding != nil && !codingBusy {
		out = append(out, *coding)
	}
	return out
}

// ErrExhausted means a stage was launched repeatedly without any result.
var ErrExhausted = errors.New("launched repeatedly without a result")

// MarkDispatched records a launch and trips to needs-human on a launch loop.
func (l *Ledger) MarkDispatched(a Action) error {
	p := l.Plans[a.Plan]
	if p == nil {
		return fmt.Errorf("unknown plan %s", a.Plan)
	}
	n := &p.Dispatches
	t := p.Task(a.Task)
	if t != nil {
		n = &t.Dispatches
	}
	*n++
	p.UpdatedAt = time.Now()
	if *n > maxDispatches {
		p.Status = PlanNeedsHuman
		p.Feedback = fmt.Sprintf("%s %s %s", a.Stage, a.Task, ErrExhausted)
		return ErrExhausted
	}
	switch a.Stage {
	case "plan":
		p.Status = PlanPlanning
	case "task":
		t.Status = TaskCoding
		// Relaunching a worker that vanished does not restart the clock.
		if t.Dispatches == 1 || t.CodingSince.IsZero() {
			t.CodingSince = p.UpdatedAt
		}
	case "review":
		t.Status = TaskReviewing
	}
	return nil
}

// RecordAgent remembers (or, for local agents, forgets) a polecat's hosted alias.
func RecordAgent(townRoot, address, agent string) error {
	policy, err := config.LoadHostedPolicy(townRoot)
	if err != nil || policy == nil || policy.ClaudeRoles == nil {
		return err
	}
	return Update(townRoot, func(l *Ledger) error {
		if policy.ClaudeRoles.OnDemand(agent) {
			l.Agents[address] = agent
		} else {
			delete(l.Agents, address)
		}
		return nil
	})
}

// RecordedAgent returns the hosted alias a polecat must be restarted with.
func RecordedAgent(townRoot, address string) string {
	policy, err := config.LoadHostedPolicy(townRoot)
	if err != nil || policy == nil || policy.ClaudeRoles == nil {
		return ""
	}
	l, err := Load(townRoot)
	if err != nil || !policy.ClaudeRoles.OnDemand(l.Agents[address]) {
		return ""
	}
	return l.Agents[address]
}
