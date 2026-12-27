package hosted

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/atomicfile"
)

const RecommendationSchemaVersion = 1
const CatalogStaleAfter = 12 * time.Hour
const EvaluationQueueUnhealthyAfter = 24 * time.Hour

type Freshness struct {
	UpdatedAt  time.Time `json:"updated_at,omitempty"`
	AgeSeconds int64     `json:"age_seconds,omitempty"`
	Fresh      bool      `json:"fresh"`
}

type AdvisorHealth struct {
	Healthy     bool     `json:"healthy"`
	Catalog     string   `json:"catalog"`
	Monitor     string   `json:"monitor"`
	Evaluator   string   `json:"evaluator"`
	ReasonCodes []string `json:"reason_codes,omitempty"`
}

type RouteRecommendation struct {
	Model     string             `json:"model"`
	Classes   []Class            `json:"classes"`
	Automatic bool               `json:"automatic"`
	Headroom  *RouteBudgetStatus `json:"headroom,omitempty"`
	Circuit   *Circuit           `json:"circuit,omitempty"`
}

type CandidateRecommendation struct {
	Model                 string   `json:"model"`
	Disposition           string   `json:"disposition"`
	ReasonCodes           []string `json:"reason_codes"`
	EvidenceCount         int      `json:"evidence_count"`
	ObjectiveSuccesses    int      `json:"objective_successes"`
	CostPerSuccessfulTask float64  `json:"cost_per_successful_task,omitempty"`
	MedianElapsedSeconds  float64  `json:"median_elapsed_seconds,omitempty"`
	BaselineComparison    string   `json:"baseline_comparison"`
	ObservedCost          float64  `json:"observed_cost"`
	EstimatedHeadroom     *Spend   `json:"estimated_headroom,omitempty"`
	Pricing               string   `json:"pricing"`
	InputCost             *float64 `json:"input_cost"`
	OutputCost            *float64 `json:"output_cost"`
	ReleaseDate           string   `json:"release_date,omitempty"`
	NextAction            string   `json:"next_action"`
}

type RecommendationReport struct {
	Version             int                       `json:"version"`
	GeneratedAt         time.Time                 `json:"generated_at"`
	Class               Class                     `json:"class"`
	CatalogFreshness    Freshness                 `json:"catalog_freshness"`
	EvaluationFreshness Freshness                 `json:"evaluation_freshness"`
	Health              AdvisorHealth             `json:"health"`
	ApprovedRoutes      []RouteRecommendation     `json:"approved_routes"`
	QualifyingIncident  bool                      `json:"qualifying_incident"`
	TownAction          string                    `json:"town_action"`
	Candidates          []CandidateRecommendation `json:"candidates"`
	Fingerprint         string                    `json:"recommendation_fingerprint"`
}

type RecommendationSnapshot struct {
	Version        int       `json:"version"`
	Fingerprint    string    `json:"fingerprint"`
	TownAction     string    `json:"town_action"`
	TopUsableModel string    `json:"top_usable_model,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func RecommendationSnapshotPath(root string) string {
	return filepath.Join(root, "deacon", "hosted-recommendation.json")
}

type monitorHealthFile struct {
	Modes map[string]struct {
		LastAttempt         time.Time `json:"last_attempt"`
		LastCompletion      time.Time `json:"last_completion"`
		ExitStatus          int       `json:"exit_status"`
		Error               string    `json:"error"`
		ConsecutiveFailures int       `json:"consecutive_failures"`
	} `json:"modes"`
}

func hasClass(classes []Class, class Class) bool {
	for _, item := range classes {
		if item == class {
			return true
		}
	}
	return false
}

func evaluationLastActivity(state State) time.Time {
	var latest time.Time
	for _, job := range state.EvaluationJobs {
		for _, value := range []*time.Time{job.StartedAt, job.HeartbeatAt, job.FinishedAt} {
			if value != nil && value.After(latest) {
				latest = *value
			}
		}
		if job.CreatedAt.After(latest) {
			latest = job.CreatedAt
		}
	}
	return latest
}

func recommendationFingerprint(report RecommendationReport) string {
	payload := struct {
		Version    int
		Class      Class
		Action     string
		Health     []string
		Candidates []CandidateRecommendation
	}{report.Version, report.Class, report.TownAction, report.Health.ReasonCodes, report.Candidates}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func candidateFamily(id string) string {
	lower := strings.ToLower(id)
	for _, family := range []string{"qwen", "glm", "kimi", "minimax", "mimo", "deepseek", "grok", "gpt", "claude", "hunyuan", "muse"} {
		if strings.Contains(lower, family) {
			return family
		}
	}
	return lower
}

func (b *Broker) Recommend(class Class, limit int) (RecommendationReport, error) {
	if class == "" {
		class = SurplusAssist
	}
	if !validClasses[class] {
		return RecommendationReport{}, fmt.Errorf("unknown hosted class %q", class)
	}
	if limit < 1 || limit > 20 {
		return RecommendationReport{}, errors.New("recommendation limit must be between 1 and 20")
	}
	now := b.Now()
	catalog, err := LoadCatalog(b.TownRoot)
	if err != nil {
		return RecommendationReport{}, err
	}
	state, err := b.load()
	if err != nil {
		return RecommendationReport{}, err
	}
	report := RecommendationReport{Version: RecommendationSchemaVersion, GeneratedAt: now, Class: class}
	freshAt := catalog.LastGoSuccess
	if freshAt.IsZero() || (!catalog.LastGlobalSuccess.IsZero() && catalog.LastGlobalSuccess.Before(freshAt)) {
		freshAt = catalog.LastGlobalSuccess
	}
	age := now.Sub(freshAt)
	report.CatalogFreshness = Freshness{UpdatedAt: freshAt, AgeSeconds: int64(max(0, age.Seconds())), Fresh: !freshAt.IsZero() && age <= CatalogStaleAfter}
	evalAt := evaluationLastActivity(state)
	evalAge := time.Duration(0)
	if !evalAt.IsZero() {
		evalAge = now.Sub(evalAt)
	}
	report.EvaluationFreshness = Freshness{UpdatedAt: evalAt, AgeSeconds: int64(max(0, evalAge.Seconds())), Fresh: evalAt.IsZero() || evalAge <= EvaluationQueueUnhealthyAfter}
	report.Health = AdvisorHealth{Healthy: true, Catalog: "fresh", Monitor: "unknown", Evaluator: "healthy"}
	if !report.CatalogFreshness.Fresh {
		report.Health.Healthy = false
		report.Health.Catalog = "stale"
		report.Health.ReasonCodes = append(report.Health.ReasonCodes, "catalog-stale")
	}
	if !report.EvaluationFreshness.Fresh && evaluationStatus(&state, now).Queued > 0 {
		report.Health.Healthy = false
		report.Health.Evaluator = "queued-work-stalled"
		report.Health.ReasonCodes = append(report.Health.ReasonCodes, "evaluation-queue-stalled")
	}
	if data, readErr := os.ReadFile(filepath.Join(b.TownRoot, "deacon", "hosted-monitor-health.json")); readErr == nil {
		var health monitorHealthFile
		if json.Unmarshal(data, &health) == nil {
			report.Health.Monitor = "healthy"
			for mode, record := range health.Modes {
				if record.ExitStatus != 0 || record.Error != "" {
					report.Health.Healthy = false
					report.Health.Monitor = "failing"
					report.Health.ReasonCodes = append(report.Health.ReasonCodes, "monitor-"+mode+"-failing")
					if mode == "evaluate" && evaluationStatus(&state, now).Queued > 0 && record.ConsecutiveFailures >= 2 {
						report.Health.Evaluator = "repeatedly-failing"
						report.Health.ReasonCodes = append(report.Health.ReasonCodes, "evaluator-repeatedly-failing-with-queued-work")
					}
				}
			}
		}
	}
	sort.Strings(report.Health.ReasonCodes)
	budgets := map[string]RouteBudgetStatus{}
	for model, approval := range state.Approvals {
		route := RouteRecommendation{Model: model, Classes: append([]Class(nil), approval.Classes...), Automatic: approval.Automatic}
		provider, _, _ := splitModel(model)
		if circuit, ok := state.ProviderCircuits[provider]; ok && circuit.Until.After(now) {
			copy := circuit
			route.Circuit = &copy
		}
		if circuit, ok := state.ModelCircuits[model]; ok && circuit.Until.After(now) {
			copy := circuit
			route.Circuit = &copy
		}
		if provider == "opencode-go" {
			spend, costErr := b.costsForModel(model, now)
			if costErr == nil {
				spend.Reservations = reservationForModel(&state, model)
				allowance, metadata := GoModelLimit(model)
				available := Spend{FiveHours: max(0, allowance.FiveHours-spend.FiveHours-spend.Reservations), Weekly: max(0, allowance.Weekly-spend.Weekly-spend.Reservations), Monthly: max(0, allowance.Monthly-spend.Monthly-spend.Reservations)}
				budget := RouteBudgetStatus{Model: model, Spend: spend, Limits: allowance, Available: available, Estimated: metadata.Estimated, Source: metadata.Source, ReviewedAt: metadata.ReviewedAt}
				budgets[model] = budget
				route.Headroom = &budget
			}
		}
		report.ApprovedRoutes = append(report.ApprovedRoutes, route)
	}
	sort.Slice(report.ApprovedRoutes, func(i, j int) bool { return report.ApprovedRoutes[i].Model < report.ApprovedRoutes[j].Model })
	for _, lease := range state.Leases {
		if (lease.Status == "reserved" || lease.Status == "consumed" || lease.Status == "launched") && lease.Request.IncidentID != "" && hasClass([]Class{lease.Request.Class}, class) {
			report.QualifyingIncident = true
		}
	}

	approvedFamilies := map[string]bool{}
	for model, approval := range state.Approvals {
		if hasClass(approval.Classes, class) {
			approvedFamilies[candidateFamily(model)] = true
		}
	}
	for id, candidate := range catalog.Candidates {
		item := CandidateRecommendation{Model: id, ReasonCodes: []string{}, EvidenceCount: candidate.EvidenceCount, BaselineComparison: candidate.BaselineComparison, ObservedCost: candidate.ObservedCost, Pricing: candidate.Pricing, InputCost: candidate.InputCost, OutputCost: candidate.OutputCost, ReleaseDate: candidate.ReleaseDate}
		approval, approved := state.Approvals[id]
		var elapsed []float64
		for _, lease := range state.Leases {
			if lease.Request.Model != id || lease.Useful == nil {
				continue
			}
			item.EvidenceCount++
			if *lease.Useful {
				item.ObjectiveSuccesses++
				item.CostPerSuccessfulTask += lease.ReservedCost
			}
			if lease.FinishedAt != nil {
				start := lease.CreatedAt
				if lease.LaunchedAt != nil {
					start = *lease.LaunchedAt
				}
				elapsed = append(elapsed, lease.FinishedAt.Sub(start).Seconds())
			}
		}
		if item.ObjectiveSuccesses > 0 {
			item.CostPerSuccessfulTask /= float64(item.ObjectiveSuccesses)
		}
		if len(elapsed) > 0 {
			sort.Float64s(elapsed)
			item.MedianElapsedSeconds = elapsed[len(elapsed)/2]
		}
		providerCircuit := state.ProviderCircuits[candidate.Provider]
		modelCircuit := state.ModelCircuits[id]
		budgetBlocked := false
		if budget, ok := budgets[id]; ok {
			h := budget.Available
			item.EstimatedHeadroom = &h
			if approved && (h.FiveHours < approval.Reservation || h.Weekly < approval.Reservation || h.Monthly < approval.Reservation) {
				budgetBlocked = true
			}
			if approved && (class == SurplusAssist || class == DiversityAssist) && (budget.Spend.FiveHours+budget.Spend.Reservations >= budget.Limits.FiveHours*.25 || budget.Spend.Weekly+budget.Spend.Reservations >= budget.Limits.Weekly*.25 || budget.Spend.Monthly+budget.Spend.Reservations >= budget.Limits.Monthly*.25) {
				budgetBlocked = true
			}
		} else if candidate.Provider == "opencode-go" {
			if spend, costErr := b.costsForModel(id, now); costErr == nil {
				allowance, _ := GoModelLimit(id)
				h := Spend{FiveHours: max(0, allowance.FiveHours-spend.FiveHours), Weekly: max(0, allowance.Weekly-spend.Weekly), Monthly: max(0, allowance.Monthly-spend.Monthly)}
				item.EstimatedHeadroom = &h
			}
		}
		switch {
		case !candidate.Accessible:
			item.Disposition = "metadata-only"
			item.ReasonCodes = append(item.ReasonCodes, "availability-unverified")
			item.NextAction = "configure and authenticate a route, then refresh its metadata"
		case !report.CatalogFreshness.Fresh:
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, "catalog-stale")
			item.NextAction = "run gt hosted scan"
		case providerCircuit.Until.After(now):
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, "provider-circuit-open")
			item.NextAction = "wait for the recorded provider reset and rescan"
		case modelCircuit.Until.After(now):
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, "model-circuit-open")
			item.NextAction = "wait for the recorded model reset and rescan"
		case budgetBlocked:
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, "model-budget-blocked")
			item.NextAction = "use another approved model or wait for this model's allowance window"
		case candidate.Qualification == "revoked":
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, "qualification-revoked")
			item.NextAction = "restore verified availability and complete a new evaluation before approval"
		case approved && hasClass(approval.Classes, class) && candidate.Status == "active" && candidate.EvaluationEligible:
			item.Disposition = "ready"
			item.ReasonCodes = append(item.ReasonCodes, "approved-route")
			item.NextAction = "use only through an incident-scoped broker lease"
		case candidate.Qualification == "qualified-surplus" && class != SurplusAssist:
			item.Disposition = "human-review"
			item.ReasonCodes = append(item.ReasonCodes, "class-requires-human-approval")
			item.NextAction = "review evidence and explicitly approve this task class"
		case candidate.Qualification == "qualified-comparison-unavailable":
			item.Disposition = "evaluate"
			item.ReasonCodes = append(item.ReasonCodes, "baseline-comparison-unavailable")
			item.NextAction = "generate a current local-Qwen baseline, then reapply the hosted comparison"
		case candidate.EvaluationEligible:
			item.Disposition = "evaluate"
			item.ReasonCodes = append(item.ReasonCodes, "evaluation-required")
			item.NextAction = "queue or run the staged hosted evaluation"
		default:
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, candidate.EligibilityReasons...)
			item.NextAction = "resolve the listed eligibility blockers"
		}
		if candidate.Qualification == "rejected" {
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, "evaluation-rejected")
			item.NextAction = "review the failed evidence before a new evaluation"
		}
		if candidate.BaselineComparison == "inferior" {
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, "baseline-inferior")
		}
		if approvedFamilies[candidateFamily(id)] {
			item.ReasonCodes = append(item.ReasonCodes, "family-already-represented")
		}
		sort.Strings(item.ReasonCodes)
		report.Candidates = append(report.Candidates, item)
	}
	for model, approval := range state.Approvals {
		if _, exists := catalog.Candidates[model]; exists || !hasClass(approval.Classes, class) {
			continue
		}
		provider, _, _ := splitModel(model)
		item := CandidateRecommendation{Model: model, Disposition: "ready", ReasonCodes: []string{"explicitly-configured-route"}, Pricing: "subscription", NextAction: "use only through an incident-scoped broker lease"}
		day, week, _ := routeUse(&state, approval.Runtime, now)
		if subscriptionRuntime(approval.Runtime) && (day >= 1 || week >= 2 || directWeekUse(&state, now) >= 3) {
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, "subscription-dispatch-cap")
			item.NextAction = "wait for the subscription dispatch window"
		}
		if circuit, ok := state.ProviderCircuits[provider]; ok && circuit.Until.After(now) {
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, "provider-circuit-open")
			item.NextAction = "wait for the recorded provider reset"
		}
		if circuit, ok := state.ModelCircuits[model]; ok && circuit.Until.After(now) {
			item.Disposition = "blocked"
			item.ReasonCodes = append(item.ReasonCodes, "model-circuit-open")
			item.NextAction = "wait for the recorded model reset"
		}
		report.Candidates = append(report.Candidates, item)
	}
	rank := map[string]int{"ready": 0, "evaluate": 1, "human-review": 2, "blocked": 3, "metadata-only": 4}
	sort.SliceStable(report.Candidates, func(i, j int) bool {
		a, z := report.Candidates[i], report.Candidates[j]
		if rank[a.Disposition] != rank[z.Disposition] {
			return rank[a.Disposition] < rank[z.Disposition]
		}
		if a.ObjectiveSuccesses != z.ObjectiveSuccesses {
			return a.ObjectiveSuccesses > z.ObjectiveSuccesses
		}
		if a.CostPerSuccessfulTask != z.CostPerSuccessfulTask {
			return a.CostPerSuccessfulTask < z.CostPerSuccessfulTask
		}
		if a.MedianElapsedSeconds != z.MedianElapsedSeconds {
			return a.MedianElapsedSeconds < z.MedianElapsedSeconds
		}
		if (a.Pricing == PriceKnownFree) != (z.Pricing == PriceKnownFree) {
			return a.Pricing == PriceKnownFree
		}
		af, zf := !contains(a.ReasonCodes, "family-already-represented"), !contains(z.ReasonCodes, "family-already-represented")
		if af != zf {
			return af
		}
		if a.EvidenceCount != z.EvidenceCount {
			return a.EvidenceCount > z.EvidenceCount
		}
		ah, zh := 0.0, 0.0
		if a.EstimatedHeadroom != nil {
			ah = a.EstimatedHeadroom.Monthly
		}
		if z.EstimatedHeadroom != nil {
			zh = z.EstimatedHeadroom.Monthly
		}
		if ah != zh {
			return ah > zh
		}
		ap, zp := priceValue(a.InputCost)+priceValue(a.OutputCost), priceValue(z.InputCost)+priceValue(z.OutputCost)
		if ap != zp {
			return ap < zp
		}
		if a.ReleaseDate != z.ReleaseDate {
			return a.ReleaseDate > z.ReleaseDate
		}
		return a.Model < z.Model
	})
	if len(report.Candidates) > limit {
		report.Candidates = report.Candidates[:limit]
	}
	report.TownAction = "keep-local"
	if !report.Health.Healthy {
		report.TownAction = "repair-monitor"
	} else if report.QualifyingIncident {
		for _, c := range report.Candidates {
			if c.Disposition == "ready" {
				report.TownAction = "use-approved-route"
				break
			}
		}
	} else {
		for _, c := range report.Candidates {
			if c.Disposition == "evaluate" {
				report.TownAction = "evaluate-candidate"
				break
			}
		}
	}
	report.Fingerprint = recommendationFingerprint(report)
	return report, nil
}

func contains(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

func SaveRecommendationSnapshot(root string, report RecommendationReport) (bool, error) {
	top := ""
	for _, item := range report.Candidates {
		if item.Disposition == "ready" {
			top = item.Model
			break
		}
	}
	next := RecommendationSnapshot{Version: RecommendationSchemaVersion, Fingerprint: report.Fingerprint, TownAction: report.TownAction, TopUsableModel: top, UpdatedAt: report.GeneratedAt}
	var prior RecommendationSnapshot
	data, err := os.ReadFile(RecommendationSnapshotPath(root))
	if err == nil {
		_ = json.Unmarshal(data, &prior)
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	changed := prior.Fingerprint != next.Fingerprint
	if err := atomicfile.WriteJSONWithPerm(RecommendationSnapshotPath(root), &next, 0600); err != nil {
		return false, err
	}
	return changed, nil
}
