package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/mayor"
	"github.com/steveyegge/gastown/internal/planflow"
	"github.com/steveyegge/gastown/internal/rig"
	"github.com/steveyegge/gastown/internal/style"
	"github.com/steveyegge/gastown/internal/tmux"
	"github.com/steveyegge/gastown/internal/witness"
	"github.com/steveyegge/gastown/internal/workspace"
)

var (
	planRig, planBase, planReason, planMessage, planFile, planTasksFile, planNotesFile string
	planExtra, planDirect, planAccept, planReject, planJSON                            bool
)

var planCmd = &cobra.Command{
	Use:     "plan",
	GroupID: GroupWork,
	Short:   "Plan work with Claude, approve it, then code it locally",
	Long: `Plan work with Claude, approve it, then code it with the local model.

  request  ->  Claude plans  ->  you approve  ->  local model codes each task
                                                  Claude reviews each task
                                                  accepted work lands on plan/<id>

The daemon runs 'gt plan tick' to move work between stages.`,
	RunE: requireSubcommand,
}

var planRequestCmd = &cobra.Command{
	Use: "request <bead>", Short: "Ask Claude to plan a bead", Args: cobra.ExactArgs(1), RunE: runPlanRequest,
}
var planSubmitCmd = &cobra.Command{
	Use: "submit <bead>", Short: "Submit a finished plan for approval (planner)", Args: cobra.ExactArgs(1), RunE: runPlanSubmit,
}
var planListCmd = &cobra.Command{
	Use: "list", Short: "List plans and their status", Args: cobra.NoArgs, RunE: runPlanList,
}
var planShowCmd = &cobra.Command{
	Use: "show <bead>", Short: "Show a plan's status, tasks and document", Args: cobra.ExactArgs(1), RunE: runPlanShow,
}
var planApproveCmd = &cobra.Command{
	Use: "approve <bead>", Short: "Approve a plan for coding (human only)", Args: cobra.ExactArgs(1), RunE: runPlanApprove,
}
var planSendBackCmd = &cobra.Command{
	Use: "send-back <bead>", Short: "Return a plan to the planner with feedback (human only)", Args: cobra.ExactArgs(1), RunE: runPlanSendBack,
}
var planRetryCmd = &cobra.Command{
	Use: "retry <bead>", Short: "Resume a stopped plan, keeping accepted work (human only)", Args: cobra.ExactArgs(1), RunE: runPlanRetry,
}
var planReviewCmd = &cobra.Command{
	Use: "review <task-bead>", Short: "Accept or reject a coded task (reviewer)", Args: cobra.ExactArgs(1), RunE: runPlanReview,
}
var planTickCmd = &cobra.Command{
	Use: "tick", Short: "Advance plans and handle the Claude usage limit (daemon)", Args: cobra.NoArgs, RunE: runPlanTick,
}

func init() {
	planRequestCmd.Flags().StringVar(&planRig, "rig", "", "Rig whose code the plan is for (required)")
	planRequestCmd.Flags().StringVar(&planBase, "base", "", "Git ref to plan against (default: origin/<default branch>)")
	planRequestCmd.Flags().BoolVar(&planExtra, "extra", false, "Use Extra effort; needs --reason")
	planRequestCmd.Flags().StringVar(&planReason, "reason", "", "Why this needs special consideration")
	planSubmitCmd.Flags().StringVar(&planFile, "file", "", "Plan document (default: plans/<bead>/plan.md)")
	planSubmitCmd.Flags().StringVar(&planTasksFile, "tasks", "", "Task list (default: plans/<bead>/tasks.json)")
	planListCmd.Flags().BoolVar(&planJSON, "json", false, "Output as JSON")
	planApproveCmd.Flags().BoolVar(&planDirect, "direct", false, "Release an ordinary bead for coding without a plan")
	planSendBackCmd.Flags().StringVarP(&planMessage, "message", "m", "", "What to change (required)")
	planReviewCmd.Flags().BoolVar(&planAccept, "accept", false, "Merge into the plan branch if the verify commands pass")
	planReviewCmd.Flags().BoolVar(&planReject, "reject", false, "Send back with notes")
	planReviewCmd.Flags().StringVar(&planNotesFile, "notes-file", "", "Review notes (required with --reject)")
	planCmd.AddCommand(planRequestCmd, planSubmitCmd, planListCmd, planShowCmd, planApproveCmd, planSendBackCmd, planRetryCmd, planReviewCmd, planTickCmd)
	rootCmd.AddCommand(planCmd)
}

// requireHuman keeps agents from approving their own plans. Every Gas Town
// session exports GT_ROLE; an ordinary terminal does not.
func requireHuman() error {
	if role := os.Getenv("GT_ROLE"); role != "" {
		return fmt.Errorf("only the human overseer can do this (running as %s)", role)
	}
	if os.Getenv("GT_POLECAT") != "" {
		return errors.New("only the human overseer can do this")
	}
	return nil
}

func rigDir(townRoot, rig string) string { return filepath.Join(townRoot, rig) }

// createRigBead creates a bead in the rig's own database.
func createRigBead(townRoot, rig, title, body string, labels ...string) (string, error) {
	out, err := BdCmd("create", "--title", title, "--type", "task", "--priority", "1",
		"--labels", strings.Join(labels, ","), "--body-file", "-", "--silent").
		Dir(rigDir(townRoot, rig)).WithAutoCommit().Stdin(strings.NewReader(body)).Output()
	id := strings.TrimSpace(string(out))
	if err != nil || id == "" {
		return "", fmt.Errorf("creating bead %q in %s: %w (%s)", title, rig, err, id)
	}
	return id, nil
}

func updateRigBead(townRoot, rig, bead string, args ...string) error {
	return BdCmd(append([]string{"update", bead}, args...)...).Dir(rigDir(townRoot, rig)).WithAutoCommit().Run()
}

// notifyHuman is a variable so tests do not alert anyone.
var notifyHuman = func(townRoot, subject, body string) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(exe, "mail", "send", "--human", "-s", subject, "-m", body)
	cmd.Dir = townRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		style.PrintWarning("could not mail the overseer: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if osa, err := exec.LookPath("osascript"); err == nil {
		_ = exec.Command(osa, "-e", "on run argv", "-e", "display notification (item 1 of argv) with title \"Gas Town\"",
			"-e", "end run", subject).Run()
	}
}

func runPlanRequest(_ *cobra.Command, args []string) error {
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	bead := args[0]
	if _, ok := IsRigName(planRig); !ok {
		return fmt.Errorf("--rig must name a rig (got %q)", planRig)
	}
	if planExtra && strings.TrimSpace(planReason) == "" {
		return errors.New("--extra needs --reason: say what special consideration this work needs")
	}
	info, err := getBeadInfoFromTownRoot(townRoot, bead)
	if err != nil {
		return err
	}
	if l, err := planflow.Load(townRoot); err != nil {
		return err
	} else if old := l.Plans[bead]; old != nil {
		return fmt.Errorf("%s already has a plan (%s); see: gt plan show %s", bead, old.Status, bead)
	}
	base := planBase
	if base == "" {
		branch := "main"
		if rc, err := rig.LoadRigConfig(rigDir(townRoot, planRig)); err == nil && rc.DefaultBranch != "" {
			branch = rc.DefaultBranch
		}
		base = "origin/" + branch
	}
	if err := os.MkdirAll(planflow.Dir(townRoot, bead), 0755); err != nil {
		return err
	}
	body := fmt.Sprintf("Write an implementation plan for %s: %s\n\nPlan against branch plan/%s (based on %s).\nDocuments go in %s.\n",
		bead, info.Title, bead, base, planflow.Dir(townRoot, bead))
	if planExtra {
		body += "\nSpecial consideration: " + planReason + "\n"
	}
	planBead, err := createRigBead(townRoot, planRig, "Plan: "+info.Title, body, "stage-plan")
	if err != nil {
		return err
	}
	p := planflow.Plan{ID: bead, Rig: planRig, Title: info.Title, Extra: planExtra, Reason: planReason, Base: base, PlanBead: planBead}
	if err := planflow.Update(townRoot, func(l *planflow.Ledger) error { return l.Request(p) }); err != nil {
		return err
	}
	fmt.Printf("%s Queued %s for planning (%s)\n", style.Bold.Render("✓"), bead, planBead)
	return nil
}

func readPlanFiles(townRoot, id string) (string, []planflow.TaskSpec, error) {
	docPath, tasksPath := planFile, planTasksFile
	if docPath == "" {
		docPath = filepath.Join(planflow.Dir(townRoot, id), "plan.md")
	}
	if tasksPath == "" {
		tasksPath = filepath.Join(planflow.Dir(townRoot, id), "tasks.json")
	}
	doc, err := os.ReadFile(docPath)
	if err != nil {
		return "", nil, err
	}
	data, err := os.ReadFile(tasksPath)
	if err != nil {
		return "", nil, err
	}
	var specs []planflow.TaskSpec
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&specs); err != nil {
		return "", nil, fmt.Errorf("parsing %s: %w", tasksPath, err)
	}
	return string(doc), specs, nil
}

func taskBody(p *planflow.Plan, townRoot string, s planflow.TaskSpec) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s of plan %s. Full plan: %s\n\n%s\n\n## Files\n", s.Key, p.ID, filepath.Join(planflow.Dir(townRoot, p.ID), "plan.md"), strings.TrimSpace(s.Spec))
	for _, f := range s.Files {
		fmt.Fprintf(&b, "- %s: %s\n", f.Action, f.Path)
	}
	for _, f := range s.TestFiles {
		fmt.Fprintf(&b, "- test: %s\n", f)
	}
	if s.NoTestReason != "" {
		fmt.Fprintf(&b, "\nNo new test because: %s\n", s.NoTestReason)
	}
	b.WriteString("\n## Verify commands\n```bash\n" + strings.Join(s.Verify, "\n") + "\n```\n")
	return b.String()
}

func runPlanSubmit(_ *cobra.Command, args []string) error {
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	l, err := planflow.Load(townRoot)
	if err != nil {
		return err
	}
	ref := l.Find(args[0])
	if ref == nil {
		return fmt.Errorf("no plan for %s", args[0])
	}
	p := ref.Plan
	if p.Status != planflow.PlanPlanning && p.Status != planflow.PlanQueued {
		return fmt.Errorf("plan %s is %s; it is not being planned", p.ID, p.Status)
	}
	doc, specs, err := readPlanFiles(townRoot, p.ID)
	if err != nil {
		return err
	}
	if p.Revise != "" { // a revision replaces one task
		var only []planflow.TaskSpec
		for _, s := range specs {
			if s.Key == p.Revise {
				only = append(only, s)
			}
		}
		specs = only
	}
	repo := planflow.RepoDir(townRoot, p.Rig)
	problems := planflow.ValidateSubmission(doc, specs, p.Revise, p.Tasks, func(path string) bool {
		return planflow.PathExists(repo, p.Branch(), path)
	})
	if len(problems) > 0 {
		return fmt.Errorf("plan refused, fix these and submit again:\n  - %s", strings.Join(problems, "\n  - "))
	}

	tasks := make([]planflow.Task, 0, len(specs))
	if p.Revise != "" {
		old := p.Task(p.Revise)
		if err := BdCmd("update", old.Bead, "--title", specs[0].Title, "--body-file", "-").
			Dir(rigDir(townRoot, p.Rig)).WithAutoCommit().Stdin(strings.NewReader(taskBody(p, townRoot, specs[0]))).Run(); err != nil {
			return fmt.Errorf("updating %s: %w", old.Bead, err)
		}
		tasks = append(tasks, planflow.Task{Key: p.Revise, Title: specs[0].Title, Verify: specs[0].Verify})
	} else {
		var created []string
		closeCreated := func(ids []string, why string) {
			for _, id := range ids {
				_ = BdCmd("close", id, "--reason", why, "--force").Dir(rigDir(townRoot, p.Rig)).WithAutoCommit().Run()
			}
		}
		ids := map[string]string{}
		for _, s := range specs {
			id, err := createRigBead(townRoot, p.Rig, s.Title, taskBody(p, townRoot, s), "stage-task", "plan-"+p.ID)
			if err != nil {
				closeCreated(created, "plan submission failed")
				return err
			}
			created = append(created, id)
			ids[s.Key] = id
			for _, need := range s.Needs {
				if err := BdCmd("dep", "add", id, ids[need]).Dir(rigDir(townRoot, p.Rig)).WithAutoCommit().Run(); err != nil {
					closeCreated(created, "plan submission failed")
					return fmt.Errorf("linking %s to %s: %w", s.Key, need, err)
				}
			}
			tasks = append(tasks, planflow.Task{Key: s.Key, Bead: id, Title: s.Title, Needs: s.Needs, Verify: s.Verify})
		}
		var replaced []string
		for _, t := range p.Tasks {
			replaced = append(replaced, t.Bead)
		}
		closeCreated(replaced, "replaced by a revised plan")
	}
	if err := planflow.Update(townRoot, func(l *planflow.Ledger) error { return l.Plans[p.ID].Submit(tasks) }); err != nil {
		return err
	}
	addStageEvidence(p.PlanBead, "pass", "plan submitted")
	notifyHuman(townRoot, "Plan ready for approval: "+p.Title,
		fmt.Sprintf("Read it:    gt plan show %s\nApprove:    gt plan approve %s\nSend back:  gt plan send-back %s -m \"what to change\"", p.ID, p.ID, p.ID))
	fmt.Printf("%s Plan %s submitted with %d task(s); waiting for human approval. Now run: gt done\n", style.Bold.Render("✓"), p.ID, len(tasks))
	return nil
}

// addStageEvidence writes the comment 'gt done' needs to close a review-only bead.
func addStageEvidence(bead, verdict, summary string) {
	if os.Getenv("GT_ROLE") == "" {
		return
	}
	head, err := currentReviewEvidenceHead()
	if err != nil {
		style.PrintWarning("could not read HEAD for completion evidence: %v", err)
		return
	}
	text := fmt.Sprintf("PR-SHERIFF-EVIDENCE: review complete\nhead_sha: %s\nverdict: %s\nsummary: %s", head, verdict, summary)
	if err := BdCmd("comments", "add", bead, text).WithRouting().WithAutoCommit().Run(); err != nil {
		style.PrintWarning("could not record completion evidence on %s: %v", bead, err)
	}
}

func runPlanList(_ *cobra.Command, _ []string) error {
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	l, err := planflow.Load(townRoot)
	if err != nil {
		return err
	}
	if planJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(l.Plans)
	}
	if limit := config.CheckClaudeLimit(townRoot, time.Now()); limit != nil {
		fmt.Println(style.Warning.Render(limit.Error()))
	}
	if len(l.Plans) == 0 {
		fmt.Println("No plans. Start one with: gt plan request <bead> --rig <rig>")
	}
	for id, p := range l.Plans {
		accepted := 0
		for _, t := range p.Tasks {
			if t.Status == planflow.TaskAccepted {
				accepted++
			}
		}
		fmt.Printf("%-12s %-18s %d/%d tasks  %s\n", id, p.Status, accepted, len(p.Tasks), p.Title)
	}
	return nil
}

func runPlanShow(_ *cobra.Command, args []string) error {
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	l, err := planflow.Load(townRoot)
	if err != nil {
		return err
	}
	ref := l.Find(args[0])
	if ref == nil {
		return fmt.Errorf("no plan for %s", args[0])
	}
	p := ref.Plan
	effort := "High"
	if p.Extra {
		effort = "Extra: " + p.Reason
	}
	fmt.Printf("%s  %s\nStatus: %s\nEffort: %s\nBranch: %s (from %s)\n", style.Bold.Render(p.ID), p.Title, p.Status, effort, p.Branch(), p.Base)
	if p.Feedback != "" {
		fmt.Printf("Feedback: %s\n", p.Feedback)
	}
	for _, t := range p.Tasks {
		fmt.Printf("  %-4s %-10s %-10s %s\n", t.Key, t.Status, t.Bead, t.Title)
		for _, v := range t.Verify {
			fmt.Printf("         verify: %s\n", v)
		}
	}
	if doc, err := os.ReadFile(filepath.Join(planflow.Dir(townRoot, p.ID), "plan.md")); err == nil {
		fmt.Printf("\n%s\n", doc)
	}
	return nil
}

func runPlanApprove(_ *cobra.Command, args []string) error {
	if err := requireHuman(); err != nil {
		return err
	}
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	by := os.Getenv("USER")
	err = planflow.Update(townRoot, func(l *planflow.Ledger) error {
		ref := l.Find(args[0])
		if planDirect {
			if ref != nil {
				return fmt.Errorf("%s belongs to plan %s; approve the plan instead", args[0], ref.Plan.ID)
			}
			l.Direct[args[0]] = by
			return nil
		}
		if ref == nil {
			return fmt.Errorf("no plan for %s", args[0])
		}
		return ref.Plan.Approve(by, time.Now())
	})
	if err != nil {
		return err
	}
	fmt.Printf("%s Approved %s\n", style.Bold.Render("✓"), args[0])
	return nil
}

func runPlanSendBack(_ *cobra.Command, args []string) error {
	if err := requireHuman(); err != nil {
		return err
	}
	if strings.TrimSpace(planMessage) == "" {
		return errors.New("say what to change with -m")
	}
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	if err := planflow.Update(townRoot, func(l *planflow.Ledger) error {
		ref := l.Find(args[0])
		if ref == nil {
			return fmt.Errorf("no plan for %s", args[0])
		}
		return ref.Plan.SendBack(planMessage)
	}); err != nil {
		return err
	}
	fmt.Printf("%s Sent %s back to the planner\n", style.Bold.Render("✓"), args[0])
	return nil
}

func runPlanRetry(_ *cobra.Command, args []string) error {
	if err := requireHuman(); err != nil {
		return err
	}
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	return planflow.Update(townRoot, func(l *planflow.Ledger) error {
		ref := l.Find(args[0])
		if ref == nil {
			return fmt.Errorf("no plan for %s", args[0])
		}
		return ref.Plan.Retry()
	})
}

func runPlanReview(_ *cobra.Command, args []string) error {
	if planAccept == planReject {
		return errors.New("choose exactly one of --accept or --reject")
	}
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	notes := ""
	if planNotesFile != "" {
		data, err := os.ReadFile(planNotesFile)
		if err != nil {
			return err
		}
		notes = strings.TrimSpace(string(data))
	}
	if planReject && notes == "" {
		return errors.New("--reject needs --notes-file with exact, actionable problems")
	}
	l, err := planflow.Load(townRoot)
	if err != nil {
		return err
	}
	ref := l.Find(args[0])
	if ref == nil || ref.Task == nil {
		return fmt.Errorf("%s is not a planned task", args[0])
	}
	p, t := ref.Plan, ref.Task
	if t.Status != planflow.TaskReviewing && t.Status != planflow.TaskCoded {
		return fmt.Errorf("task %s is %s; nothing to review", t.Key, t.Status)
	}
	if planAccept {
		fmt.Printf("Merging %s into %s and running its verify commands...\n", t.Key, p.Branch())
		failure, err := planflow.MergeVerified(planflow.RepoDir(townRoot, p.Rig), p, t)
		if err != nil {
			return err
		}
		if failure != "" {
			planAccept, notes = false, "The reviewer accepted this, but independent verification failed.\n"+failure
		}
	}
	var after planflow.Plan
	if err := planflow.Update(townRoot, func(l *planflow.Ledger) error {
		p := l.Plans[p.ID]
		if planAccept {
			p.Accept(p.Task(t.Key))
		} else {
			p.Reject(p.Task(t.Key), notes)
		}
		after = *p
		return nil
	}); err != nil {
		return err
	}
	if planAccept {
		if err := BdCmd("close", t.Bead, "--reason", "Reviewed and merged into "+p.Branch(), "--force").
			Dir(rigDir(townRoot, p.Rig)).WithAutoCommit().Run(); err != nil {
			style.PrintWarning("could not close %s: %v", t.Bead, err)
		}
		addStageEvidence(t.ReviewBead, "pass", "accepted "+t.Key)
		fmt.Printf("%s %s verified and merged into %s. Now run: gt done\n", style.Bold.Render("✓"), t.Key, p.Branch())
	} else {
		addStageEvidence(t.ReviewBead, "block", "rejected "+t.Key)
		fmt.Printf("%s %s sent back:\n%s\nNow run: gt done\n", style.Warning.Render("✗"), t.Key, notes)
	}
	switch after.Status {
	case planflow.PlanComplete:
		notifyHuman(townRoot, "Plan finished: "+p.Title, fmt.Sprintf("All tasks are reviewed and merged on local branch %s in %s.\nNothing has been pushed.", p.Branch(), planflow.RepoDir(townRoot, p.Rig)))
	case planflow.PlanNeedsHuman:
		notifyHuman(townRoot, "Plan needs you: "+p.Title, fmt.Sprintf("Task %s failed after a replan.\nSee: gt plan show %s\n\n%s", t.Key, p.ID, notes))
	}
	return nil
}

// recordPlanSubmission is called by 'gt done' when a coder finishes. It reports
// whether the bead was a planned task whose commit is now pinned for review.
func recordPlanSubmission(townRoot, bead, head string) bool {
	l, err := planflow.Load(townRoot)
	if err != nil {
		style.PrintWarning("could not read plan ledger: %v", err)
		return false
	}
	ref := l.Find(bead)
	if ref == nil || ref.Stage != "task" {
		return false
	}
	pinErr := planflow.PinTask(planflow.RepoDir(townRoot, ref.Plan.Rig), ref.Plan, ref.Task.Key, head)
	err = planflow.Update(townRoot, func(l *planflow.Ledger) error {
		p := l.Plans[ref.Plan.ID]
		t := p.Task(ref.Task.Key)
		if pinErr != nil {
			p.Reject(t, "Submission refused: "+pinErr.Error())
			return nil
		}
		return t.Coded(head)
	})
	if err != nil {
		style.PrintWarning("could not record planned task %s: %v", bead, err)
		return false
	}
	return pinErr == nil
}

// planTaskReassigned reports that a planned task has moved to another worker.
// A crashed coder can be revived after its task was dispatched again.
func planTaskReassigned(townRoot, bead, worker string) bool {
	if planflow.BaseFor(townRoot, bead) == "" {
		return false
	}
	info, err := getBeadInfoFromTownRoot(townRoot, bead)
	return err == nil && info.Assignee != "" && worker != "" &&
		strings.TrimRight(info.Assignee, "/") != strings.TrimRight(worker, "/")
}

// recordPlanProblem sends a task straight back to the planner when the coder
// reports that the plan does not match reality. More coding attempts cannot help.
func recordPlanProblem(townRoot, bead, exitType string) {
	if err := planflow.Update(townRoot, func(l *planflow.Ledger) error {
		ref := l.Find(bead)
		if ref == nil || ref.Stage != "task" {
			return nil
		}
		ref.Plan.Escalate(ref.Task, fmt.Sprintf("The coder stopped with %s instead of coding. Its report is in the notes of %s.", exitType, bead))
		return nil
	}); err != nil {
		style.PrintWarning("could not return %s to the planner: %v", bead, err)
	}
}

// planGateRig returns the rig whose workers a sling target would use, or "".
func planGateRig(target string) string {
	target = strings.TrimRight(target, "/")
	if rig, ok := IsRigName(target); ok {
		return rig
	}
	if i := strings.Index(target, "/"); i > 0 {
		if rig, ok := IsRigName(target[:i]); ok {
			return rig
		}
	}
	return ""
}

// beadWorkerGone reports that nobody is working on a dispatched bead.
func beadWorkerGone(townRoot string) func(string) bool {
	return func(bead string) bool {
		info, err := getBeadInfoFromTownRoot(townRoot, bead)
		if err != nil {
			return false
		}
		switch info.Status {
		case "open", "closed":
			return true
		case "hooked", "in_progress":
			return info.Assignee == "" || isHookedAgentDeadFn(info.Assignee)
		}
		return false
	}
}

func runPlanTick(_ *cobra.Command, _ []string) error {
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	policy, err := config.LoadHostedPolicy(townRoot)
	if err != nil || policy == nil || policy.ClaudeRoles == nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(townRoot, "mayor", ".runtime"), 0755); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(townRoot, "mayor", ".runtime", "plan-tick.lock"))
	if ok, err := lock.TryLock(); err != nil || !ok {
		return err
	}
	defer func() { _ = lock.Unlock() }()

	if err := superviseClaudeLimit(townRoot, policy.ClaudeRoles, tmux.NewTmux(), time.Now()); err != nil {
		style.PrintWarning("Claude limit check: %v", err)
	}
	var actions []planflow.Action
	gone := beadWorkerGone(townRoot)
	if err := planflow.Update(townRoot, func(l *planflow.Ledger) error {
		l.Requeue(gone)
		actions = l.Next(config.CheckClaudeLimit(townRoot, time.Now()) == nil)
		return nil
	}); err != nil {
		return err
	}
	for _, a := range actions {
		if err := dispatchPlanAction(townRoot, a); err != nil {
			style.PrintWarning("%s %s %s: %v", a.Stage, a.Plan, a.Task, err)
		}
	}
	return nil
}

func dispatchPlanAction(townRoot string, a planflow.Action) error {
	l, err := planflow.Load(townRoot)
	if err != nil {
		return err
	}
	p := l.Plans[a.Plan]
	t := p.Task(a.Task)
	bead, args := p.PlanBead, p.Feedback
	switch a.Stage {
	case "plan":
		repo := planflow.RepoDir(townRoot, p.Rig)
		sha, err := planflow.EnsureBranch(repo, p.Branch(), p.Base)
		if err != nil {
			return err
		}
		if p.Revise != "" {
			args = fmt.Sprintf("REVISION of task %s only. The local coder failed it twice. Feedback:\n%s", p.Revise, p.Feedback)
		}
		if p.BaseSHA == "" {
			if err := planflow.Update(townRoot, func(l *planflow.Ledger) error { l.Plans[p.ID].BaseSHA = sha; return nil }); err != nil {
				return err
			}
		}
	case "task":
		bead, args = t.Bead, ""
		if t.Feedback != "" {
			args = "A previous attempt was rejected. Fix exactly this:\n" + t.Feedback
		}
	case "review":
		args = ""
		bead = t.ReviewBead
		if bead == "" {
			body := fmt.Sprintf("Review task %s (%s) of plan %s.\n\nTask spec: bd show %s\nDiff:      git diff %s...%s\nPlan:      %s\n",
				t.Key, t.Bead, p.ID, t.Bead, p.Branch(), p.TaskBranch(t.Key), filepath.Join(planflow.Dir(townRoot, p.ID), "plan.md"))
			if bead, err = createRigBead(townRoot, p.Rig, "Review: "+t.Title, body, "stage-review"); err != nil {
				return err
			}
			if err := planflow.Update(townRoot, func(l *planflow.Ledger) error {
				l.Plans[p.ID].Task(t.Key).ReviewBead = bead
				return nil
			}); err != nil {
				return err
			}
		}
	}

	var markErr error
	if err := planflow.Update(townRoot, func(l *planflow.Ledger) error {
		markErr = l.MarkDispatched(a) // persist the needs-human transition too
		return nil
	}); err != nil {
		return err
	}
	if markErr != nil {
		notifyHuman(townRoot, "Plan needs you: "+p.Title, fmt.Sprintf("%s %s was %v.\nSee: gt plan show %s", a.Stage, a.Task, markErr, p.ID))
		return markErr
	}

	// The workflow has its own attempt limits, so start from a clean assignment.
	if err := updateRigBead(townRoot, p.Rig, bead, "--status=open", "--assignee="); err != nil {
		return fmt.Errorf("resetting %s: %w", bead, err)
	}
	if err := witness.ResetBeadRespawnCount(townRoot, bead); err != nil {
		style.PrintWarning("could not reset respawn count for %s: %v", bead, err)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	slingArgs := []string{"sling", bead, p.Rig, "--no-convoy", "--no-boot"}
	if args != "" {
		slingArgs = append(slingArgs, "--args", args)
	}
	cmd := exec.Command(exe, slingArgs...)
	cmd.Dir = townRoot
	cmd.Env = filterEnvKey(filterEnvKey(os.Environ(), "GT_ROLE"), "GT_POLECAT")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("dispatching %s: %w\n%s", bead, err, strings.TrimSpace(string(out)))
	}
	fmt.Printf("%s Dispatched %s for %s %s\n", style.Bold.Render("→"), a.Stage, p.ID, a.Task)
	return nil
}

// limitTmux is the part of tmux the limit supervisor needs.
type limitTmux interface {
	ListSessions() ([]string, error)
	GetEnvironment(session, key string) (string, error)
	CapturePane(session string, lines int) (string, error)
	SendKeysRaw(session, keys string) error
	NudgeSession(session, message string) error
}

// restartMayor is a variable so tests do not touch a real session.
var restartMayor = func(townRoot string) error {
	mgr := mayor.NewManager(townRoot)
	if err := mgr.Stop(); err != nil && !errors.Is(err, mayor.ErrNotRunning) {
		return err
	}
	return mgr.Start("") // resolves to Claude or the fallback from limit state
}

// superviseClaudeLimit records usage limits seen in Claude sessions, swaps the
// Mayor to its local fallback while limited, and resumes everything on reset.
func superviseClaudeLimit(townRoot string, roles *config.ClaudeRoles, t limitTmux, now time.Time) error {
	sessions, err := t.ListSessions()
	if err != nil {
		return err
	}
	previous, err := config.LoadClaudeLimit(townRoot)
	if err != nil {
		return err
	}
	expired := previous != nil && !now.Before(previous.Until)
	agents := map[string]string{}
	for _, s := range sessions {
		if agent, err := t.GetEnvironment(s, "GT_AGENT"); err == nil {
			agents[s] = strings.TrimSpace(agent)
		}
	}
	if expired {
		if err := config.ClearClaudeLimit(townRoot); err != nil {
			return err
		}
		for s, agent := range agents {
			if roles.OnDemand(agent) { // planner/reviewer sessions waited in place
				_ = t.SendKeysRaw(s, "Escape")
				if err := t.NudgeSession(s, "The Claude usage limit has reset. Continue your current work from where you stopped."); err != nil {
					style.PrintWarning("could not resume %s: %v", s, err)
				}
			}
		}
	} else {
		for s, agent := range agents {
			if !roles.OnDemand(agent) && agent != roles.Mayor {
				continue
			}
			pane, err := t.CapturePane(s, 30)
			if err != nil {
				continue
			}
			until, message, limited := planflow.DetectLimit(pane, now)
			if !limited || (previous != nil && !until.After(previous.Until)) {
				continue
			}
			// Without a stated reset time, keep the first estimate instead of
			// pushing it back on every check.
			if previous != nil && until.Equal(now.Add(time.Hour)) {
				continue
			}
			previous = &config.ClaudeLimit{Until: until, Detected: now, Session: s, Message: message}
			if err := config.SaveClaudeLimit(townRoot, *previous); err != nil {
				return err
			}
			fmt.Printf("Claude usage limit until %s (seen in %s)\n", until.Local().Format("Mon 15:04"), s)
		}
	}
	limited := !expired && previous != nil
	mayorAgent, running := agents[mayor.SessionName()]
	if roles.Mayor == "" || !running {
		return nil
	}
	if (limited && mayorAgent == roles.Mayor) || (!limited && mayorAgent == roles.MayorFallback) {
		return restartMayor(townRoot)
	}
	return nil
}
