package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/hosted"
	"github.com/steveyegge/gastown/internal/workspace"
)

var hostedCmd = &cobra.Command{Use: "hosted", Short: "Manage bounded hosted-model escalation", RunE: requireSubcommand}
var hostedLeaseCmd = &cobra.Command{Use: "lease", Short: "Manage one-use hosted leases", RunE: requireSubcommand}
var hostedEvalCmd = &cobra.Command{Use: "eval", Short: "Manage automatic hosted-model evaluations", RunE: requireSubcommand}

var (
	hostedJSON                                                                                         bool
	hIncident, hFingerprint, hClass, hEvidence, hDossier, hCheck, hVerifier, hModel, hPriority, hOwner string
	hAttempts                                                                                          int
	hEstimate                                                                                          float64
	hClasses                                                                                           string
	hOutcome, hReason                                                                                  string
	hUseful                                                                                            bool
	hEvidenceFile                                                                                      string
	hActiveWork                                                                                        bool
	hElapsedMinutes                                                                                    int
	hEvaluationReason                                                                                  string
	hEvaluationForce                                                                                   bool
	hAgent, hRuntime, hFamily, hSelectionIntent, hSourceFamily                                         string
	hReservation                                                                                       float64
	hRoutePriority                                                                                     int
	hRecommendLimit                                                                                    int
	hRecommendClass                                                                                    string
	hBaselineModel                                                                                     string
)

func hostedBroker() (*hosted.Broker, error) {
	root, err := workspace.FindFromCwdOrError()
	if err != nil {
		return nil, err
	}
	return hosted.New(root), nil
}

func printJSON(v any) error {
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	return e.Encode(v)
}

var hostedStatusCmd = &cobra.Command{Use: "status", Short: "Show spend, reservations, circuits, and outcomes", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	s, err := b.GetStatus()
	if err != nil {
		return err
	}
	if hostedJSON {
		return printJSON(s)
	}
	fmt.Printf("Recorded OpenCode Go usage estimate: $%.2f (5h), $%.2f (week), $%.2f (month)\n", s.Spend.FiveHours, s.Spend.Weekly, s.Spend.Monthly)
	for _, route := range s.RouteBudgets {
		label := "documented"
		if route.Estimated {
			label = "estimated fallback"
		}
		fmt.Printf("  %s: $%.2f/$%.2f, $%.2f/$%.2f, $%.2f/$%.2f (%s)\n", route.Model, route.Spend.FiveHours, route.Limits.FiveHours, route.Spend.Weekly, route.Limits.Weekly, route.Spend.Monthly, route.Limits.Monthly, label)
	}
	fmt.Printf("Active reservations: $%.2f; recent outcomes: %d\n", s.Spend.Reservations, len(s.State.Outcomes))
	return nil
}}

var hostedCatalogCmd = &cobra.Command{Use: "catalog", Short: "Show discovered and qualified hosted models", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	c, err := b.Catalog()
	if err != nil {
		return err
	}
	if hostedJSON {
		return printJSON(c)
	}
	report, recErr := b.Recommend(hosted.SurplusAssist, 5)
	if recErr != nil {
		return recErr
	}
	accessible, eligible := 0, 0
	for _, m := range c.Candidates {
		if m.Accessible {
			accessible++
		}
		if m.EvaluationEligible {
			eligible++
		}
	}
	fmt.Printf("Catalog v%d updated: %s; %d models, %d accessible, %d evaluation-eligible\n", c.Version, c.UpdatedAt.Format(time.RFC3339), len(c.Candidates), accessible, eligible)
	fmt.Printf("Town action: %s\n", report.TownAction)
	for _, item := range report.Candidates {
		fmt.Printf("  %-15s %-40s %s\n", item.Disposition, item.Model, item.NextAction)
	}
	return nil
}}

var hostedRecommendCmd = &cobra.Command{Use: "recommend", Short: "Explain whether and how the town should use a hosted model", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	report, err := b.Recommend(hosted.Class(hRecommendClass), hRecommendLimit)
	if err != nil {
		return err
	}
	if hostedJSON {
		return printJSON(report)
	}
	fmt.Printf("Town action: %s\n", report.TownAction)
	fmt.Printf("Catalog: %s; monitor: %s; evaluator: %s; qualifying incident: %t\n", report.Health.Catalog, report.Health.Monitor, report.Health.Evaluator, report.QualifyingIncident)
	for _, item := range report.Candidates {
		fmt.Printf("  %-15s %-40s %s\n", item.Disposition, item.Model, item.NextAction)
	}
	return nil
}}

func sendHostedAlert(root, subject, body string, permanent bool) {
	bin, err := os.Executable()
	if err == nil {
		args := []string{"mail", "send", "--human"}
		if permanent {
			args = append(args, "--permanent")
		}
		args = append(args, "--subject", subject, "--message", body)
		c := exec.Command(bin, args...)
		c.Dir = root
		_ = c.Run()
	}
	escaped := strings.ReplaceAll(subject, "\"", "\\\"")
	_ = exec.Command("osascript", "-e", fmt.Sprintf("display notification \"%s\" with title \"Gas Town hosted models\"", escaped)).Run()
}

var hostedScanCmd = &cobra.Command{Use: "scan", Short: "Refresh OpenCode Go and Models.dev catalogs", RunE: func(cmd *cobra.Command, args []string) error {
	root, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	r, err := hosted.ScanCatalog(root)
	if err != nil {
		return err
	}
	if !r.PromotionBlocked {
		b := hosted.New(root)
		enqueued, enqueueErr := b.EnqueueDueEvaluations()
		if enqueueErr != nil {
			r.Catalog.Errors = append(r.Catalog.Errors, "evaluation enqueue: "+enqueueErr.Error())
		} else {
			r.EvaluationEnqueue = &enqueued
		}
	}
	b := hosted.New(root)
	prior, _ := hosted.LoadRecommendationSnapshot(root)
	report, recommendErr := b.Recommend(hosted.SurplusAssist, 5)
	if recommendErr != nil {
		return recommendErr
	}
	_, _ = hosted.SaveRecommendationSnapshot(root, report)
	var critical []string
	for _, e := range r.Events {
		if e.Immediate {
			critical = append(critical, e.Message)
		}
	}
	now := time.Now()
	if !r.Catalog.LastGoSuccess.IsZero() && !r.Catalog.LastGlobalSuccess.IsZero() && now.Sub(r.Catalog.LastGoSuccess) > hosted.CatalogStaleAfter && now.Sub(r.Catalog.LastGlobalSuccess) > hosted.CatalogStaleAfter {
		critical = append(critical, "all hosted catalog sources are stale")
	}
	if report.Health.Evaluator != "healthy" && report.Health.Evaluator != "unknown" {
		critical = append(critical, "hosted evaluator health: "+report.Health.Evaluator)
	}
	top := ""
	for _, item := range report.Candidates {
		if item.Disposition == "ready" {
			top = item.Model
			break
		}
	}
	if prior.Version > 0 && top != prior.TopUsableModel {
		critical = append(critical, fmt.Sprintf("top usable recommendation changed from %q to %q", prior.TopUsableModel, top))
	}
	if len(critical) > 0 {
		key := strings.Join(critical, "|")
		if notify, _ := hosted.ShouldNotifyCritical(root, key, report.Fingerprint, now); notify {
			sendHostedAlert(root, "Hosted model advisor requires attention", strings.Join(critical, "\n"), true)
		}
	}
	if hostedJSON {
		return printJSON(r)
	}
	fmt.Printf("catalog scan complete: %d changes", len(r.Events))
	if r.EvaluationEnqueue != nil {
		fmt.Printf("; %d evaluations queued", len(r.EvaluationEnqueue.Queued))
	}
	if r.PromotionBlocked {
		fmt.Print("; promotion blocked because a refresh failed")
	}
	if len(critical) > 0 {
		fmt.Printf("; %d actionable alert(s)", len(critical))
	}
	fmt.Println()
	return nil
}}

var hostedDigestCmd = &cobra.Command{Use: "digest", Short: "Send the daily model-market digest", RunE: func(cmd *cobra.Command, args []string) error {
	root, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	_, err = hosted.TakeDigest(root)
	if err != nil {
		return err
	}
	b := hosted.New(root)
	report, err := b.Recommend(hosted.SurplusAssist, 5)
	if err != nil {
		return err
	}
	notify, err := hosted.ShouldNotifyDigest(root, report.Fingerprint, time.Now())
	if err != nil {
		return err
	}
	if !notify {
		fmt.Println("recommendation unchanged; daily digest suppressed")
		return nil
	}
	lines := []string{"Town action: " + report.TownAction}
	for _, item := range report.Candidates {
		blocker := ""
		if len(item.ReasonCodes) > 0 {
			blocker = " [" + strings.Join(item.ReasonCodes, ",") + "]"
		}
		lines = append(lines, fmt.Sprintf("%s: %s%s — %s", item.Disposition, item.Model, blocker, item.NextAction))
	}
	sendHostedAlert(root, "Daily hosted model advisor digest", strings.Join(lines, "\n"), false)
	fmt.Println("daily hosted model advisor digest sent")
	return nil
}}

var hostedAcquireCmd = &cobra.Command{Use: "acquire", Short: "Request an incident-scoped hosted lease", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	l, err := b.Acquire(hosted.Request{IncidentID: hIncident, Fingerprint: hFingerprint, Class: hosted.Class(hClass), LocalAttempts: hAttempts, LocalEvidence: hEvidence, Dossier: hDossier, SuccessCheck: hCheck, Verifier: hVerifier, Model: hModel, EstimatedCost: hEstimate, Priority: hPriority, Owner: hOwner, ActiveWork: hActiveWork, ElapsedMinutes: hElapsedMinutes, SelectionIntent: hSelectionIntent, SourceFamily: hSourceFamily})
	if err != nil {
		return err
	}
	return printJSON(l)
}}

var hostedConsumeCmd = &cobra.Command{Use: "consume <lease-id>", Args: cobra.ExactArgs(1), Short: "Atomically consume a lease at launch", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	l, err := b.Consume(args[0], hOwner)
	if err != nil {
		return err
	}
	return printJSON(l)
}}

var hostedCompleteCmd = &cobra.Command{Use: "complete <lease-id>", Args: cobra.ExactArgs(1), Short: "Record an objectively verified hosted outcome", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	if err := b.Complete(args[0], hOwner, hOutcome, hUseful); err != nil {
		return err
	}
	fmt.Println("hosted lease completed")
	return nil
}}

var hostedReleaseCmd = &cobra.Command{Use: "release <lease-id>", Args: cobra.ExactArgs(1), Short: "Release a reservation after launch failure, timeout, crash, or rejection", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	if err := b.Release(args[0], hOwner, hReason); err != nil {
		return err
	}
	fmt.Println("hosted lease released; routing is local")
	return nil
}}

func parseHostedClasses(raw string) ([]hosted.Class, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("--classes is required")
	}
	var out []hosted.Class
	for _, v := range strings.Split(raw, ",") {
		c := hosted.Class(strings.TrimSpace(v))
		switch c {
		case hosted.InfrastructureTriage, hosted.ModelCrashContinuation, hosted.ValidationRepair, hosted.SurplusAssist, hosted.DiversityAssist:
			out = append(out, c)
		default:
			return nil, fmt.Errorf("unknown hosted class %q", c)
		}
	}
	return out, nil
}

var hostedApproveCmd = &cobra.Command{Use: "approve <provider/model>", Args: cobra.ExactArgs(1), Short: "Approve a model for explicit repair/emergency classes", RunE: func(cmd *cobra.Command, args []string) error {
	classes, err := parseHostedClasses(hClasses)
	if err != nil {
		return err
	}
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	if err := b.SetRouteApproval(args[0], hAgent, hRuntime, hFamily, hReservation, hRoutePriority, classes, false); err != nil {
		return err
	}
	fmt.Printf("approved %s for %s\n", args[0], hClasses)
	return nil
}}
var hostedRevokeCmd = &cobra.Command{Use: "revoke <provider/model>", Args: cobra.ExactArgs(1), Short: "Immediately block new leases for a model", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	if err := b.Revoke(args[0]); err != nil {
		return err
	}
	fmt.Printf("revoked %s\n", args[0])
	return nil
}}
var hostedRejectCmd = &cobra.Command{Use: "reject <provider/model>", Args: cobra.ExactArgs(1), Short: "Record a failed candidate evaluation", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	if err := b.RejectCandidate(args[0], hReason); err != nil {
		return err
	}
	fmt.Printf("rejected %s\n", args[0])
	return nil
}}

var hostedEvalStatusCmd = &cobra.Command{Use: "status", Short: "Show the hosted evaluation queue and weekly budget", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	status, err := b.EvaluationStatus()
	if err != nil {
		return err
	}
	if hostedJSON {
		return printJSON(status)
	}
	fmt.Printf("Evaluation budget: $%.4f used, $%.4f reserved, $%.4f remaining; queued=%d deferred=%d\n", status.WeeklyActual, status.Reserved, status.Remaining, status.Queued, status.Deferred)
	if status.Active != nil {
		fmt.Printf("Active evaluation: %s (%s)\n", status.Active.JobID, status.Active.Model)
	}
	return nil
}}

var hostedEvalEnqueueCmd = &cobra.Command{Use: "enqueue <provider/model>", Args: cobra.ExactArgs(1), Short: "Queue an already-eligible hosted candidate", RunE: func(cmd *cobra.Command, args []string) error {
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	job, err := b.EnqueueEvaluation(args[0], hEvaluationReason, hEvaluationForce)
	if err != nil {
		return err
	}
	if hostedJSON {
		return printJSON(job)
	}
	fmt.Printf("queued %s as %s\n", job.Model, job.ID)
	return nil
}}

func hostedEvaluationRoot() (string, error) {
	for _, key := range []string{"GT_HOSTED_EVAL_ROOT", "GT_GASTOWN_SOURCE"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			if key == "GT_GASTOWN_SOURCE" {
				value = filepath.Join(value, "gt-model-eval")
			}
			if _, err := os.Stat(filepath.Join(value, "scripts", "hosted-eval.py")); err == nil {
				return value, nil
			}
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		for _, value := range []string{filepath.Join(cwd, "gt-model-eval"), cwd} {
			if _, statErr := os.Stat(filepath.Join(value, "scripts", "hosted-eval.py")); statErr == nil {
				return value, nil
			}
		}
	}
	return "", errors.New("hosted evaluator not found; set GT_HOSTED_EVAL_ROOT to the reviewed gt-model-eval directory")
}

func evaluationDBSummary(job hosted.EvaluationJob) (float64, []string) {
	db := filepath.Join(job.ArtifactPath, "runtime-home", ".local", "share", "opencode", "opencode.db")
	if _, err := os.Stat(db); err != nil {
		return 0, nil
	}
	out, err := exec.Command("sqlite3", db, "select coalesce(sum(cost),0) from session;").Output()
	if err != nil {
		return 0, nil
	}
	cost, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	idOutput, _ := exec.Command("sqlite3", db, "select id from session order by time_created;").Output()
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(idOutput)), "\n") {
		if value := strings.TrimSpace(line); value != "" {
			ids = append(ids, value)
		}
	}
	return cost, ids
}

func scrubEvaluationCredential(job hosted.EvaluationJob) {
	_ = os.Remove(filepath.Join(job.ArtifactPath, "runtime-home", ".local", "share", "opencode", "auth.json"))
}

func evaluationStage(job hosted.EvaluationJob) string {
	data, err := os.ReadFile(filepath.Join(job.ArtifactPath, "run-status.json"))
	if err != nil {
		return job.Stage
	}
	var status struct {
		Stage string `json:"stage"`
	}
	if json.Unmarshal(data, &status) == nil && status.Stage != "" {
		return status.Stage
	}
	return job.Stage
}

var hostedEvalRunNextCmd = &cobra.Command{Use: "run-next", Short: "Run the next eligible hosted evaluation job", RunE: func(cmd *cobra.Command, args []string) error {
	root, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	b := hosted.New(root)
	job, err := b.ClaimNextEvaluation()
	if err != nil {
		return err
	}
	evalRoot, err := hostedEvaluationRoot()
	if err != nil {
		_ = b.DeferEvaluation(job.ID, "configuration", err.Error(), 0, nil)
		return err
	}
	runner := filepath.Join(evalRoot, "scripts", "hosted-eval.py")
	child := exec.Command("python3", runner,
		"--town-root", root,
		"--job-id", job.ID,
		"--model", job.Model,
		"--catalog-fingerprint", job.CatalogFingerprint,
		"--output", job.ArtifactPath,
	)
	child.Dir = evalRoot
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	child.Env = append(os.Environ(), "GT_HOSTED_EVAL_JOB_ID="+job.ID)
	if err := child.Start(); err != nil {
		_ = b.DeferEvaluation(job.ID, "launch", err.Error(), 0, nil)
		return err
	}
	if err := b.SetEvaluationPID(job.ID, child.Process.Pid); err != nil {
		_ = child.Process.Kill()
		_ = b.DeferEvaluation(job.ID, "state", err.Error(), 0, nil)
		return err
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	deadline := time.NewTimer(3 * time.Hour)
	defer deadline.Stop()
	interrupted := false
	interruptReason := ""
	var childErr error
	waiting := true
	for waiting {
		select {
		case childErr = <-done:
			waiting = false
		case <-ticker.C:
			_ = b.HeartbeatEvaluation(job.ID, evaluationStage(*job))
			preempt, priority, preemptErr := b.EvaluationPreemptRequested(job.ID)
			_, powerErr := os.Stat(filepath.Join(root, ".portable-power-down"))
			if !interrupted && ((preemptErr == nil && preempt) || powerErr == nil) {
				interrupted = true
				interruptReason = "incident-preempted"
				if powerErr == nil {
					interruptReason = "power-down"
				} else if strings.EqualFold(priority, "P0") {
					interruptReason = "p0-preempted"
				}
				_ = child.Process.Signal(os.Interrupt)
			}
		case <-deadline.C:
			interrupted = true
			interruptReason = "worker-timeout"
			_ = child.Process.Signal(os.Interrupt)
			select {
			case childErr = <-done:
			case <-time.After(5 * time.Second):
				_ = child.Process.Kill()
				childErr = <-done
			}
			waiting = false
		}
	}
	scrubEvaluationCredential(*job)
	actualCost, sessionIDs := evaluationDBSummary(*job)
	evidencePath := filepath.Join(job.ArtifactPath, "hosted-qualification.json")
	if !interrupted {
		if evidence, loadErr := hosted.LoadQualification(evidencePath); loadErr == nil {
			if err := b.FinishEvaluation(job.ID, evidence, actualCost, sessionIDs); err != nil {
				return err
			}
			status, _ := b.EvaluationStatus()
			if hostedJSON {
				return printJSON(status)
			}
			fmt.Printf("hosted evaluation %s completed for %s\n", job.ID, job.Model)
			return nil
		}
	}
	failureClass := interruptReason
	if failureClass == "" {
		failureClass = "runner"
	}
	outcome := "hosted evaluator exited without complete qualification evidence"
	if childErr != nil {
		outcome += ": " + childErr.Error()
	}
	if err := b.DeferEvaluation(job.ID, failureClass, outcome, actualCost, sessionIDs); err != nil {
		return err
	}
	return fmt.Errorf("%s", outcome)
}}

var hostedEvalBaselineCmd = &cobra.Command{Use: "baseline", Short: "Generate a local-Qwen baseline with the hosted qualification suites", RunE: func(cmd *cobra.Command, args []string) error {
	root, err := workspace.FindFromCwdOrError()
	if err != nil {
		return err
	}
	evalRoot, err := hostedEvaluationRoot()
	if err != nil {
		return err
	}
	output := filepath.Join(root, "deacon", "hosted-eval", "baseline-runs", time.Now().UTC().Format("20060102T150405Z"))
	runner := filepath.Join(evalRoot, "scripts", "hosted-eval.py")
	child := exec.Command("python3", runner, "--town-root", root, "--job-id", "local-baseline", "--model", hBaselineModel, "--catalog-fingerprint", "local-baseline", "--output", output, "--baseline-only")
	child.Dir = evalRoot
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Run(); err != nil {
		return err
	}
	fmt.Printf("local-Qwen baseline recorded in %s\n", output)
	return nil
}}

var hostedQualifyCmd = &cobra.Command{Use: "qualify <provider/model>", Args: cobra.ExactArgs(1), Short: "Promote a passing gt-model-eval result to surplus-only service", RunE: func(cmd *cobra.Command, args []string) error {
	q, err := hosted.LoadQualification(hEvidenceFile)
	if err != nil {
		return err
	}
	if q.Model != "" && q.Model != args[0] {
		return fmt.Errorf("evidence model %s does not match %s", q.Model, args[0])
	}
	q.Model = args[0]
	b, err := hostedBroker()
	if err != nil {
		return err
	}
	if err := b.ApplyQualification(q); err != nil {
		return err
	}
	catalog, _ := b.Catalog()
	if catalog.Candidates[args[0]].Qualification == "qualified-surplus" {
		fmt.Printf("qualified %s for surplus-assist only\n", args[0])
	} else {
		fmt.Printf("%s passed absolute qualification but awaits a current non-inferior local baseline comparison\n", args[0])
	}
	return nil
}}

func init() {
	hostedStatusCmd.Flags().BoolVar(&hostedJSON, "json", false, "Output JSON")
	hostedCatalogCmd.Flags().BoolVar(&hostedJSON, "json", false, "Output JSON")
	hostedRecommendCmd.Flags().BoolVar(&hostedJSON, "json", false, "Output JSON")
	hostedRecommendCmd.Flags().StringVar(&hRecommendClass, "class", string(hosted.SurplusAssist), "Hosted task class")
	hostedRecommendCmd.Flags().IntVar(&hRecommendLimit, "limit", 5, "Maximum candidates (1-20)")
	hostedScanCmd.Flags().BoolVar(&hostedJSON, "json", false, "Output JSON")
	f := hostedAcquireCmd.Flags()
	f.StringVar(&hIncident, "incident", "", "Incident ID")
	f.StringVar(&hFingerprint, "fingerprint", "", "Stable failure fingerprint")
	f.StringVar(&hClass, "class", "", "Escalation class")
	f.IntVar(&hAttempts, "local-attempts", 0, "Confirmed local attempts/checkpoints")
	f.StringVar(&hEvidence, "local-evidence", "", "Compact local-attempt evidence")
	f.StringVar(&hDossier, "dossier", "", "Incident-scoped evidence dossier")
	f.StringVar(&hCheck, "success-check", "", "Objective success check")
	f.StringVar(&hVerifier, "verifier", "", "Independent verifier")
	f.StringVar(&hModel, "model", "opencode-go/qwen3.7-max", "Requested provider/model")
	f.Float64Var(&hEstimate, "estimated-cost", 0, "Conservative cost reservation in dollars")
	f.StringVar(&hPriority, "priority", "", "Priority (P0 may use emergency ceiling)")
	f.StringVar(&hOwner, "owner", "", "Lease owner identity")
	f.BoolVar(&hActiveWork, "active-work", false, "Confirm an active work unit (required for surplus)")
	f.IntVar(&hElapsedMinutes, "elapsed-minutes", 0, "Minutes without durable progress (required for surplus)")
	f.StringVar(&hSelectionIntent, "selection-intent", "", "Selection intent (cheapest-qualified or diversity)")
	f.StringVar(&hSourceFamily, "source-family", "", "Source model family (required for diversity)")
	hostedConsumeCmd.Flags().StringVar(&hOwner, "owner", "", "Lease owner identity")
	hostedCompleteCmd.Flags().StringVar(&hOwner, "owner", "", "Lease owner identity")
	hostedCompleteCmd.Flags().StringVar(&hOutcome, "outcome", "", "Objective outcome evidence")
	hostedCompleteCmd.Flags().BoolVar(&hUseful, "useful", false, "Outcome passed its objective success check")
	hostedReleaseCmd.Flags().StringVar(&hOwner, "owner", "", "Lease owner identity")
	hostedReleaseCmd.Flags().StringVar(&hReason, "reason", "launch failed or timed out", "Release reason")
	hostedRejectCmd.Flags().StringVar(&hReason, "reason", "evaluation failed", "Rejection evidence")
	hostedApproveCmd.Flags().StringVar(&hClasses, "classes", "", "Comma-separated escalation classes")
	hostedApproveCmd.Flags().StringVar(&hAgent, "agent", "", "Trusted Gas Town agent alias")
	hostedApproveCmd.Flags().StringVar(&hRuntime, "runtime", "", "Trusted launcher runtime: opencode, codex, or claude")
	hostedApproveCmd.Flags().StringVar(&hFamily, "family", "", "Model family used for diversity selection")
	hostedApproveCmd.Flags().Float64Var(&hReservation, "reservation", 0, "Conservative per-dispatch Go dollar reservation")
	hostedApproveCmd.Flags().IntVar(&hRoutePriority, "route-priority", 20, "Normal selection preference; lower is preferred")
	hostedQualifyCmd.Flags().StringVar(&hEvidenceFile, "evidence", "", "gt-model-eval qualification JSON")
	hostedEvalStatusCmd.Flags().BoolVar(&hostedJSON, "json", false, "Output JSON")
	hostedEvalEnqueueCmd.Flags().BoolVar(&hostedJSON, "json", false, "Output JSON")
	hostedEvalRunNextCmd.Flags().BoolVar(&hostedJSON, "json", false, "Output JSON")
	hostedEvalBaselineCmd.Flags().StringVar(&hBaselineModel, "model", "lmstudio/qwen/qwen3.8-27b", "Pinned local Qwen model")
	hostedEvalEnqueueCmd.Flags().StringVar(&hEvaluationReason, "reason", "manual", "Queue reason")
	hostedEvalEnqueueCmd.Flags().BoolVar(&hEvaluationForce, "force", false, "Allow a new manual cycle for a terminal catalog fingerprint")
	hostedLeaseCmd.AddCommand(hostedAcquireCmd, hostedConsumeCmd, hostedCompleteCmd, hostedReleaseCmd)
	hostedEvalCmd.AddCommand(hostedEvalStatusCmd, hostedEvalEnqueueCmd, hostedEvalRunNextCmd, hostedEvalBaselineCmd)
	hostedCmd.AddCommand(hostedStatusCmd, hostedCatalogCmd, hostedRecommendCmd, hostedScanCmd, hostedDigestCmd, hostedLeaseCmd, hostedEvalCmd, hostedApproveCmd, hostedRevokeCmd, hostedRejectCmd, hostedQualifyCmd)
	rootCmd.AddCommand(hostedCmd)
}
