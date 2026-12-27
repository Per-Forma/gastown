package hosted

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/steveyegge/gastown/internal/atomicfile"
)

const (
	EvaluationWeeklyBudget = 0.50
	evaluationRetryDelay   = 15 * time.Minute
	evaluationStaleAfter   = 15 * time.Minute
	evaluationWeekly       = 7 * 24 * time.Hour
)

// EvaluationJob is the durable queue/checkpoint record for one catalog model.
// The runner owns artifacts; the broker owns admission, accounting, and state.
type EvaluationJob struct {
	ID                 string     `json:"id"`
	Model              string     `json:"model"`
	CatalogFingerprint string     `json:"catalog_fingerprint"`
	Reason             string     `json:"reason"`
	Priority           int        `json:"priority"`
	Status             string     `json:"status"`
	Stage              string     `json:"stage"`
	ArtifactPath       string     `json:"artifact_path"`
	CreatedAt          time.Time  `json:"created_at"`
	StartedAt          *time.Time `json:"started_at,omitempty"`
	HeartbeatAt        *time.Time `json:"heartbeat_at,omitempty"`
	FinishedAt         *time.Time `json:"finished_at,omitempty"`
	NextEligibleAt     *time.Time `json:"next_eligible_at,omitempty"`
	Attempts           int        `json:"attempts"`
	ReservedCost       float64    `json:"reserved_cost,omitempty"`
	ActualCost         float64    `json:"actual_cost,omitempty"`
	SessionIDs         []string   `json:"session_ids,omitempty"`
	FailureClass       string     `json:"failure_class,omitempty"`
	Outcome            string     `json:"outcome,omitempty"`
}

type EvaluationLedger struct {
	JobID     string    `json:"job_id,omitempty"`
	Model     string    `json:"model"`
	Stage     string    `json:"stage"`
	SessionID string    `json:"session_id,omitempty"`
	Kind      string    `json:"kind"`
	Cost      float64   `json:"cost"`
	CreatedAt time.Time `json:"created_at"`
}

type EvaluationActive struct {
	JobID              string    `json:"job_id"`
	Model              string    `json:"model"`
	PID                int       `json:"pid,omitempty"`
	ReservedCost       float64   `json:"reserved_cost"`
	StartedAt          time.Time `json:"started_at"`
	HeartbeatAt        time.Time `json:"heartbeat_at"`
	PreemptRequested   bool      `json:"preempt_requested,omitempty"`
	PreemptPriority    string    `json:"preempt_priority,omitempty"`
	PreemptRequestedAt time.Time `json:"preempt_requested_at,omitempty"`
}

type EvaluationStatus struct {
	WeeklyBudget float64           `json:"weekly_budget"`
	WeeklyActual float64           `json:"weekly_actual"`
	Reserved     float64           `json:"reserved"`
	Remaining    float64           `json:"remaining"`
	Circuit      *Circuit          `json:"circuit,omitempty"`
	Active       *EvaluationActive `json:"active,omitempty"`
	Queued       int               `json:"queued"`
	Deferred     int               `json:"deferred"`
	Completed    int               `json:"completed"`
	Jobs         []EvaluationJob   `json:"jobs,omitempty"`
}

type EnqueueResult struct {
	Queued  []EvaluationJob `json:"queued"`
	Skipped []string        `json:"skipped,omitempty"`
}

func candidateFingerprint(candidate Candidate) string {
	payload := struct {
		ID, Provider, Status, ReleaseDate, Pricing string
		InputCost, OutputCost                      float64
		Context, Output                            int64
		ToolCall, TextInput, TextOutput            bool
	}{
		candidate.ID, candidate.Provider, candidate.Status, candidate.ReleaseDate, candidate.Pricing,
		priceValue(candidate.InputCost), priceValue(candidate.OutputCost), candidate.Context, candidate.Output,
		candidate.ToolCall, candidate.TextInput, candidate.TextOutput,
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func isFreeCandidate(candidate Candidate) bool {
	return candidate.Pricing == PriceKnownFree
}

func terminalEvaluation(status string) bool {
	switch status {
	case "qualified", "rejected", "revoked", "canceled":
		return true
	default:
		return false
	}
}

func evaluationStatus(state *State, now time.Time) EvaluationStatus {
	status := EvaluationStatus{WeeklyBudget: EvaluationWeeklyBudget, Jobs: append([]EvaluationJob(nil), state.EvaluationJobs...)}
	for _, item := range state.EvaluationLedger {
		if item.Kind == "actual" && !item.CreatedAt.After(now) && now.Sub(item.CreatedAt) <= evaluationWeekly {
			status.WeeklyActual += item.Cost
		}
	}
	if state.EvaluationActive != nil {
		copy := *state.EvaluationActive
		status.Active = &copy
		status.Reserved = copy.ReservedCost
	}
	for _, job := range state.EvaluationJobs {
		switch job.Status {
		case "queued":
			status.Queued++
		case "deferred", "budget-deferred":
			status.Deferred++
		case "qualified", "rejected", "revoked", "canceled":
			status.Completed++
		}
	}
	status.Remaining = max(0, status.WeeklyBudget-status.WeeklyActual-status.Reserved)
	if state.EvaluationCircuitUntil.After(now) {
		status.Circuit = &Circuit{Until: state.EvaluationCircuitUntil, Reason: state.EvaluationCircuitReason}
	}
	return status
}

func (b *Broker) EvaluationStatus() (EvaluationStatus, error) {
	var result EvaluationStatus
	err := b.withState(true, func(state *State) error {
		b.recoverStaleEvaluation(state, b.Now())
		result = evaluationStatus(state, b.Now())
		return nil
	})
	return result, err
}

// ReserveEvaluation remains as an internal compatibility helper for callers
// compiled against the audit-mode broker. The public CLI no longer accepts an
// operator-supplied cost; automatic jobs use ClaimNextEvaluation instead.
func (b *Broker) ReserveEvaluation(model string, cost float64) error {
	provider, _, err := splitModel(model)
	if err != nil {
		return err
	}
	if cost < 0 {
		return errors.New("evaluation cost cannot be negative")
	}
	if provider != "opencode-go" {
		catalog, loadErr := LoadCatalog(b.TownRoot)
		candidate, ok := catalog.Candidates[model]
		if cost > 0 || loadErr != nil || !ok || !candidate.Accessible || !isFreeCandidate(candidate) {
			return errors.New("external automatic evaluation requires a genuinely free, already-accessible candidate")
		}
	}
	now := b.Now()
	return b.withState(true, func(state *State) error {
		status := evaluationStatus(state, now)
		if status.WeeklyActual+cost > EvaluationWeeklyBudget {
			return errors.New("weekly hosted evaluation budget exhausted")
		}
		state.EvaluationLedger = append(state.EvaluationLedger, EvaluationLedger{
			Model: model, Stage: "legacy-reservation", Kind: "actual", Cost: cost, CreatedAt: now,
		})
		return nil
	})
}

func latestEvaluation(jobs []EvaluationJob, model string) *EvaluationJob {
	var latest *EvaluationJob
	for i := range jobs {
		job := &jobs[i]
		if job.Model != model {
			continue
		}
		if latest == nil || job.CreatedAt.After(latest.CreatedAt) {
			copy := *job
			latest = &copy
		}
	}
	return latest
}

func evaluationPriority(candidate Candidate, reason string) int {
	switch reason {
	case "manual":
		return -10
	case "new-free":
		return 0
	case "weekly-qualified-free":
		return 10
	case "weekly-rejected-free":
		return 20
	default:
		if isFreeCandidate(candidate) {
			return 15
		}
		return 30
	}
}

func (b *Broker) enqueueLocked(state *State, candidate Candidate, reason string, force bool, now time.Time) (*EvaluationJob, error) {
	if candidate.ID == "" || !candidate.EvaluationEligible {
		return nil, fmt.Errorf("candidate is not evaluation eligible: %s", strings.Join(candidate.EligibilityReasons, ", "))
	}
	provider, _, err := splitModel(candidate.ID)
	if err != nil {
		return nil, err
	}
	if provider != "opencode-go" && !isFreeCandidate(candidate) {
		return nil, errors.New("paid automated evaluation outside OpenCode Go is forbidden")
	}
	fingerprint := candidateFingerprint(candidate)
	if !force {
		for i := range state.EvaluationJobs {
			job := &state.EvaluationJobs[i]
			if job.Model == candidate.ID && job.CatalogFingerprint == fingerprint && !terminalEvaluation(job.Status) {
				return nil, errors.New("an evaluation for this model and catalog fingerprint is already pending")
			}
		}
	}
	job := EvaluationJob{
		ID: "he_" + uuid.NewString(), Model: candidate.ID,
		CatalogFingerprint: fingerprint, Reason: reason,
		Priority: evaluationPriority(candidate, reason), Status: "queued", Stage: "protocol",
		CreatedAt: now,
	}
	job.ArtifactPath = filepath.Join(b.TownRoot, "deacon", "hosted-eval", "jobs", job.ID)
	state.EvaluationJobs = append(state.EvaluationJobs, job)
	return &state.EvaluationJobs[len(state.EvaluationJobs)-1], nil
}

func (b *Broker) EnqueueEvaluation(model, reason string, force bool) (*EvaluationJob, error) {
	catalog, err := LoadCatalog(b.TownRoot)
	if err != nil {
		return nil, err
	}
	candidate, ok := catalog.Candidates[model]
	if !ok {
		return nil, fmt.Errorf("model %s is not in the catalog", model)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "manual"
	}
	var result *EvaluationJob
	err = b.withState(true, func(state *State) error {
		job, enqueueErr := b.enqueueLocked(state, candidate, reason, force, b.Now())
		if enqueueErr != nil {
			return enqueueErr
		}
		copy := *job
		result = &copy
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := b.updateCandidateEvaluation(*result, "queued", ""); err != nil {
		return nil, err
	}
	return result, nil
}

// EnqueueDueEvaluations is called only after both catalog sources refresh.
func (b *Broker) EnqueueDueEvaluations() (EnqueueResult, error) {
	catalog, err := LoadCatalog(b.TownRoot)
	if err != nil {
		return EnqueueResult{}, err
	}
	if len(catalog.Errors) > 0 || catalog.LastGoSuccess.IsZero() || catalog.LastGlobalSuccess.IsZero() {
		return EnqueueResult{}, errors.New("catalog refresh is incomplete; evaluation promotion and enqueue are blocked")
	}
	now := b.Now()
	result := EnqueueResult{}
	err = b.withState(true, func(state *State) error {
		ids := make([]string, 0, len(catalog.Candidates))
		for id := range catalog.Candidates {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			candidate := catalog.Candidates[id]
			if !candidate.EvaluationEligible {
				continue
			}
			provider, _, splitErr := splitModel(id)
			if splitErr != nil || (provider != "opencode-go" && !isFreeCandidate(candidate)) {
				continue
			}
			fingerprint := candidateFingerprint(candidate)
			latest := latestEvaluation(state.EvaluationJobs, id)
			reason := ""
			switch {
			case latest == nil && isFreeCandidate(candidate):
				reason = "new-free"
			case latest == nil:
				reason = "new-paid"
			case !terminalEvaluation(latest.Status):
				result.Skipped = append(result.Skipped, id+": pending")
				continue
			case latest.CatalogFingerprint != fingerprint:
				reason = "catalog-change"
			case isFreeCandidate(candidate) && latest.FinishedAt != nil && now.Sub(*latest.FinishedAt) >= evaluationWeekly:
				if candidate.Qualification == "qualified-surplus" {
					reason = "weekly-qualified-free"
				} else {
					reason = "weekly-rejected-free"
				}
			default:
				continue
			}
			job, enqueueErr := b.enqueueLocked(state, candidate, reason, false, now)
			if enqueueErr != nil {
				result.Skipped = append(result.Skipped, id+": "+enqueueErr.Error())
				continue
			}
			result.Queued = append(result.Queued, *job)
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	for _, job := range result.Queued {
		if err := b.updateCandidateEvaluation(job, "queued", ""); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (b *Broker) recoverStaleEvaluation(state *State, now time.Time) {
	active := state.EvaluationActive
	if active == nil || now.Sub(active.HeartbeatAt) <= evaluationStaleAfter {
		return
	}
	for i := range state.EvaluationJobs {
		job := &state.EvaluationJobs[i]
		if job.ID != active.JobID || job.Status != "running" {
			continue
		}
		job.Status = "deferred"
		job.FailureClass = "worker-stale"
		job.Outcome = "stale evaluation worker recovered; provider credential will be scrubbed before resume"
		next := now.Add(evaluationRetryDelay)
		job.NextEligibleAt = &next
		job.HeartbeatAt = nil
	}
	state.EvaluationActive = nil
}

func (b *Broker) ClaimNextEvaluation() (*EvaluationJob, error) {
	if _, err := os.Stat(filepath.Join(b.TownRoot, ".portable-power-down")); err == nil {
		return nil, errors.New("town is power-down; hosted evaluation is paused")
	}
	if b.TownUp != nil && !b.TownUp() {
		return nil, errors.New("town is not fully up; hosted evaluation is paused")
	}
	now := b.Now()
	var claimed *EvaluationJob
	err := b.withState(true, func(state *State) error {
		b.recoverStaleEvaluation(state, now)
		if state.EvaluationActive != nil {
			return errors.New("another hosted evaluation is active")
		}
		for _, lease := range state.Leases {
			if lease.Status == "reserved" || lease.Status == "consumed" || lease.Status == "launched" {
				return errors.New("hosted incident work is active")
			}
		}
		if state.EvaluationCircuitUntil.After(now) {
			return fmt.Errorf("evaluation circuit open until %s: %s", state.EvaluationCircuitUntil.Format(time.RFC3339), state.EvaluationCircuitReason)
		}
		weekly := evaluationStatus(state, now).WeeklyActual
		indexes := make([]int, 0)
		for i := range state.EvaluationJobs {
			job := &state.EvaluationJobs[i]
			if job.Status != "queued" && job.Status != "deferred" && job.Status != "budget-deferred" {
				continue
			}
			if job.NextEligibleAt != nil && now.Before(*job.NextEligibleAt) {
				continue
			}
			indexes = append(indexes, i)
		}
		if len(indexes) == 0 {
			return errors.New("no hosted evaluation is due")
		}
		sort.SliceStable(indexes, func(i, j int) bool {
			a, z := state.EvaluationJobs[indexes[i]], state.EvaluationJobs[indexes[j]]
			if a.Priority != z.Priority {
				return a.Priority < z.Priority
			}
			return a.CreatedAt.Before(z.CreatedAt)
		})
		job := &state.EvaluationJobs[indexes[0]]
		catalog, loadErr := LoadCatalog(b.TownRoot)
		if loadErr != nil {
			return loadErr
		}
		candidate, ok := catalog.Candidates[job.Model]
		if !ok || candidateFingerprint(candidate) != job.CatalogFingerprint || !candidate.EvaluationEligible {
			job.Status = "canceled"
			finished := now
			job.FinishedAt = &finished
			job.Outcome = "catalog fingerprint is stale or candidate is no longer eligible"
			return errors.New(job.Outcome)
		}
		if circuit, ok := state.ProviderCircuits[candidate.Provider]; ok && circuit.Until.After(now) {
			return fmt.Errorf("provider circuit open until %s", circuit.Until.Format(time.RFC3339))
		}
		if circuit, ok := state.ModelCircuits[candidate.ID]; ok && circuit.Until.After(now) {
			return fmt.Errorf("model circuit open until %s", circuit.Until.Format(time.RFC3339))
		}
		if candidate.Provider == "opencode-go" {
			modelSpend, spendErr := b.costsForModel(job.Model, now)
			if spendErr != nil {
				return fmt.Errorf("OpenCode Go accounting unavailable for %s: %w", job.Model, spendErr)
			}
			limit, _ := GoModelLimit(job.Model)
			if modelSpend.FiveHours >= limit.FiveHours*.25 || modelSpend.Weekly >= limit.Weekly*.25 || modelSpend.Monthly >= limit.Monthly*.25 {
				return errors.New("hosted evaluation requires this model's recorded usage below 25% in every allowance window")
			}
		}
		reserved := 0.0
		if !isFreeCandidate(candidate) {
			if candidate.Provider != "opencode-go" {
				return errors.New("paid automated evaluation outside OpenCode Go is forbidden")
			}
			if weekly >= EvaluationWeeklyBudget {
				job.Status = "budget-deferred"
				job.Outcome = "weekly evaluation budget exhausted"
				next := nextEvaluationBudgetReset(state, now)
				job.NextEligibleAt = &next
				return errors.New(job.Outcome)
			}
			reserved = EvaluationWeeklyBudget - weekly
		}
		started := now
		job.Status = "running"
		job.StartedAt = &started
		job.HeartbeatAt = &started
		job.NextEligibleAt = nil
		job.Attempts++
		job.ReservedCost = reserved
		state.EvaluationActive = &EvaluationActive{
			JobID: job.ID, Model: job.Model, ReservedCost: reserved,
			StartedAt: now, HeartbeatAt: now,
		}
		copy := *job
		claimed = &copy
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(claimed.ArtifactPath, 0700); err != nil {
		_ = b.DeferEvaluation(claimed.ID, "artifact-setup", err.Error(), 0, nil)
		return nil, err
	}
	if err := b.updateCandidateEvaluation(*claimed, "canary", ""); err != nil {
		_ = b.DeferEvaluation(claimed.ID, "catalog-update", err.Error(), 0, nil)
		return nil, err
	}
	return claimed, nil
}

func nextEvaluationBudgetReset(state *State, now time.Time) time.Time {
	next := now.Add(evaluationWeekly)
	for _, item := range state.EvaluationLedger {
		if item.Kind != "actual" || item.CreatedAt.After(now) || now.Sub(item.CreatedAt) > evaluationWeekly {
			continue
		}
		candidate := item.CreatedAt.Add(evaluationWeekly)
		if candidate.Before(next) {
			next = candidate
		}
	}
	return next
}

func (b *Broker) SetEvaluationPID(jobID string, pid int) error {
	return b.withState(true, func(state *State) error {
		if state.EvaluationActive == nil || state.EvaluationActive.JobID != jobID {
			return errors.New("evaluation is not active")
		}
		state.EvaluationActive.PID = pid
		return nil
	})
}

func (b *Broker) HeartbeatEvaluation(jobID, stage string) error {
	now := b.Now()
	return b.withState(true, func(state *State) error {
		if state.EvaluationActive == nil || state.EvaluationActive.JobID != jobID {
			return errors.New("evaluation is not active")
		}
		state.EvaluationActive.HeartbeatAt = now
		for i := range state.EvaluationJobs {
			job := &state.EvaluationJobs[i]
			if job.ID == jobID {
				job.HeartbeatAt = &now
				if strings.TrimSpace(stage) != "" {
					job.Stage = stage
				}
				return nil
			}
		}
		return errors.New("evaluation job not found")
	})
}

func (b *Broker) EvaluationPreemptRequested(jobID string) (bool, string, error) {
	requested := false
	priority := ""
	err := b.withState(false, func(state *State) error {
		if state.EvaluationActive == nil || state.EvaluationActive.JobID != jobID {
			return errors.New("evaluation is not active")
		}
		requested = state.EvaluationActive.PreemptRequested
		priority = state.EvaluationActive.PreemptPriority
		return nil
	})
	return requested, priority, err
}

func appendEvaluationActual(state *State, job *EvaluationJob, cost float64, sessionIDs []string, now time.Time) {
	if cost < 0 {
		cost = 0
	}
	job.ActualCost += cost
	job.SessionIDs = append(job.SessionIDs, sessionIDs...)
	state.EvaluationLedger = append(state.EvaluationLedger, EvaluationLedger{
		JobID: job.ID, Model: job.Model, Stage: job.Stage, Kind: "actual", Cost: cost, CreatedAt: now,
	})
	if len(state.EvaluationLedger) > 500 {
		state.EvaluationLedger = state.EvaluationLedger[len(state.EvaluationLedger)-500:]
	}
}

func (b *Broker) DeferEvaluation(jobID, failureClass, outcome string, actualCost float64, sessionIDs []string) error {
	now := b.Now()
	var updated *EvaluationJob
	err := b.withState(true, func(state *State) error {
		for i := range state.EvaluationJobs {
			job := &state.EvaluationJobs[i]
			if job.ID != jobID {
				continue
			}
			appendEvaluationActual(state, job, actualCost, sessionIDs, now)
			job.Status = "deferred"
			job.FailureClass = failureClass
			job.Outcome = outcome
			job.HeartbeatAt = nil
			next := now.Add(evaluationRetryDelay)
			if failureClass == "budget" || job.ActualCost > job.ReservedCost+.000001 {
				job.Status = "budget-deferred"
				next = nextEvaluationBudgetReset(state, now)
				state.EvaluationCircuitUntil = next
				state.EvaluationCircuitReason = "evaluation budget exhausted or a bounded invocation exceeded its reservation"
			}
			job.NextEligibleAt = &next
			state.EvaluationActive = nil
			copy := *job
			updated = &copy
			return nil
		}
		return errors.New("evaluation job not found")
	})
	if err != nil {
		return err
	}
	return b.updateCandidateEvaluation(*updated, "discovered", outcome)
}

func (b *Broker) FinishEvaluation(jobID string, result QualificationResult, actualCost float64, sessionIDs []string) error {
	now := b.Now()
	catalog, err := LoadCatalog(b.TownRoot)
	if err != nil {
		return err
	}
	candidate, ok := catalog.Candidates[result.Model]
	if !ok {
		return errors.New("evaluation model is no longer in the catalog")
	}
	var job EvaluationJob
	if err := b.withState(false, func(state *State) error {
		for _, item := range state.EvaluationJobs {
			if item.ID == jobID {
				job = item
				return nil
			}
		}
		return errors.New("evaluation job not found")
	}); err != nil {
		return err
	}
	if job.Status != "running" || result.JobID != job.ID || result.Model != job.Model || result.CatalogFingerprint != job.CatalogFingerprint {
		return errors.New("qualification evidence does not match the active evaluation job")
	}
	if candidateFingerprint(candidate) != job.CatalogFingerprint {
		return b.DeferEvaluation(jobID, "catalog-stale", "candidate metadata changed during evaluation", actualCost, sessionIDs)
	}
	if err := validateAutomaticEvidence(job, result); err != nil {
		return b.DeferEvaluation(jobID, "evidence", err.Error(), actualCost, sessionIDs)
	}
	weekly := actualCost
	if err := b.withState(false, func(state *State) error {
		weekly += evaluationStatus(state, now).WeeklyActual
		return nil
	}); err != nil {
		return err
	}
	if !isFreeCandidate(candidate) && weekly > EvaluationWeeklyBudget+.000001 {
		return b.DeferEvaluation(jobID, "budget", "completed invocation crossed the weekly evaluation ceiling; evidence cannot promote", actualCost, sessionIDs)
	}
	passErr := qualificationPasses(result)
	absoluteErr := absoluteQualificationPasses(result)
	comparisonUnavailable := absoluteErr == nil && (result.BaselineComparison == "" || result.BaselineComparison == "unavailable")
	wasQualified := candidate.Qualification == "qualified-surplus"
	if passErr == nil || comparisonUnavailable {
		if err := b.ApplyQualification(result); err != nil {
			return b.DeferEvaluation(jobID, "qualification", err.Error(), actualCost, sessionIDs)
		}
	} else if wasQualified {
		if err := b.Revoke(result.Model); err != nil {
			return err
		}
		if err := b.MarkCandidateRevoked(result.Model, "weekly revalidation failed: "+passErr.Error()); err != nil {
			return err
		}
	} else if err := b.RejectCandidate(result.Model, passErr.Error()); err != nil {
		return err
	}
	status := "qualified"
	if comparisonUnavailable {
		status = "comparison-unavailable"
	} else if passErr != nil && wasQualified {
		status = "revoked"
	} else if passErr != nil {
		status = "rejected"
	}
	var updated EvaluationJob
	err = b.withState(true, func(state *State) error {
		for i := range state.EvaluationJobs {
			item := &state.EvaluationJobs[i]
			if item.ID != jobID {
				continue
			}
			appendEvaluationActual(state, item, actualCost, sessionIDs, now)
			item.Status = status
			item.Stage = "complete"
			item.HeartbeatAt = nil
			item.NextEligibleAt = nil
			item.FailureClass = ""
			if comparisonUnavailable {
				item.Outcome = "absolute qualification passed; current local baseline comparison unavailable"
			} else if passErr == nil {
				item.Outcome = "qualification passed; automatic approval is surplus-assist only"
			} else {
				item.FailureClass = "qualification"
				item.Outcome = passErr.Error()
			}
			finished := now
			item.FinishedAt = &finished
			state.EvaluationActive = nil
			updated = *item
			return nil
		}
		return errors.New("evaluation job not found")
	})
	if err != nil {
		return err
	}
	next := now.Add(evaluationWeekly)
	updated.NextEligibleAt = &next
	return b.updateCandidateEvaluation(updated, catalogQualification(status), updated.Outcome)
}

func catalogQualification(status string) string {
	switch status {
	case "qualified":
		return "qualified-surplus"
	case "revoked":
		return "revoked"
	case "rejected":
		return "rejected"
	case "comparison-unavailable":
		return "qualified-comparison-unavailable"
	default:
		return status
	}
}

func validateAutomaticEvidence(job EvaluationJob, result QualificationResult) error {
	if result.SchemaVersion != 2 || result.EvidencePath == "" || len(result.ArtifactHashes) == 0 || len(result.SessionModels) == 0 || len(result.ValidatorHashes) == 0 || result.TestRevision == "" || len(result.TestRevisions) == 0 || len(result.Suites) == 0 || len(result.TestedUseCases) == 0 {
		return errors.New("automatic qualification requires evidence path, artifact hashes, and session model proof")
	}
	evidence, err := filepath.Abs(result.EvidencePath)
	if err != nil {
		return err
	}
	artifact, err := filepath.Abs(job.ArtifactPath)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(artifact, evidence)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("qualification evidence is outside the broker-owned artifact directory")
	}
	if _, err := os.Stat(evidence); err != nil {
		return fmt.Errorf("qualification evidence is unavailable: %w", err)
	}
	for _, model := range result.SessionModels {
		if model != job.Model {
			return fmt.Errorf("session used %s instead of pinned model %s", model, job.Model)
		}
	}
	for relative, want := range result.ArtifactHashes {
		path := filepath.Join(artifact, filepath.Clean(relative))
		rel, relErr := filepath.Rel(artifact, path)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.Contains(strings.ToLower(relative), "auth.json") {
			return fmt.Errorf("invalid artifact hash path %q", relative)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("reading hashed artifact %q: %w", relative, readErr)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != want {
			return fmt.Errorf("artifact hash mismatch for %q", relative)
		}
	}
	return nil
}

func (b *Broker) updateCandidateEvaluation(job EvaluationJob, qualification, outcome string) error {
	catalog, err := LoadCatalog(b.TownRoot)
	if err != nil {
		return err
	}
	candidate, ok := catalog.Candidates[job.Model]
	if !ok {
		return nil
	}
	candidate.Qualification = qualification
	candidate.EvaluationJobID = job.ID
	candidate.CatalogFingerprint = job.CatalogFingerprint
	candidate.LastEvaluation = job.FinishedAt
	candidate.NextEvaluation = job.NextEligibleAt
	candidate.EvaluationOutcome = outcome
	catalog.Candidates[job.Model] = candidate
	return atomicfile.WriteJSONWithPerm(CatalogPath(b.TownRoot), &catalog, 0600)
}

func (b *Broker) CancelEvaluationsForModel(model, reason string) error {
	now := b.Now()
	return b.withState(true, func(state *State) error {
		for i := range state.EvaluationJobs {
			job := &state.EvaluationJobs[i]
			if job.Model != model || terminalEvaluation(job.Status) {
				continue
			}
			job.Status = "canceled"
			job.Outcome = reason
			job.FailureClass = "catalog-revoked"
			job.FinishedAt = &now
			if state.EvaluationActive != nil && state.EvaluationActive.JobID == job.ID {
				state.EvaluationActive.PreemptRequested = true
				state.EvaluationActive.PreemptPriority = "P0"
				state.EvaluationActive.PreemptRequestedAt = now
			}
		}
		return nil
	})
}

func (b *Broker) townUp() bool {
	cmd := exec.Command("gt", "status", "--fast", "--json")
	cmd.Dir = b.TownRoot
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	var status struct {
		Daemon struct {
			Running bool `json:"running"`
		} `json:"daemon"`
		Dolt struct {
			Running bool `json:"running"`
		} `json:"dolt"`
	}
	return json.Unmarshal(out, &status) == nil && status.Daemon.Running && status.Dolt.Running
}
