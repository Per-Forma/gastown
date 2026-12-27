// Package hosted implements the single admission and accounting boundary for
// hosted model use. Persistent roles must never call a hosted runtime directly;
// they request an incident-scoped lease and the launcher consumes it once.
package hosted

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/steveyegge/gastown/internal/atomicfile"
)

type Class string

const (
	InfrastructureTriage   Class = "infrastructure-triage"
	ModelCrashContinuation Class = "model-crash-continuation"
	ValidationRepair       Class = "validation-repair"
	SurplusAssist          Class = "surplus-assist"
	DiversityAssist        Class = "diversity-assist"
)

const (
	leaseTTL        = 15 * time.Minute
	maxRuntime      = 10 * time.Minute
	cooldown        = 2 * time.Hour
	circuitDuration = 7 * 24 * time.Hour
)

var validClasses = map[Class]bool{
	InfrastructureTriage: true, ModelCrashContinuation: true,
	ValidationRepair: true, SurplusAssist: true, DiversityAssist: true,
}

type Request struct {
	IncidentID      string  `json:"incident_id"`
	Fingerprint     string  `json:"fingerprint"`
	Class           Class   `json:"class"`
	LocalAttempts   int     `json:"local_attempts"`
	LocalEvidence   string  `json:"local_attempt_evidence"`
	Dossier         string  `json:"evidence_dossier"`
	SuccessCheck    string  `json:"success_check"`
	Verifier        string  `json:"independent_verifier"`
	Model           string  `json:"requested_model"`
	EstimatedCost   float64 `json:"estimated_cost"`
	Priority        string  `json:"priority,omitempty"`
	Owner           string  `json:"owner"`
	ActiveWork      bool    `json:"active_work,omitempty"`
	ElapsedMinutes  int     `json:"elapsed_minutes,omitempty"`
	SelectionIntent string  `json:"selection_intent,omitempty"`
	SourceFamily    string  `json:"source_family,omitempty"`
}

type Lease struct {
	ID              string     `json:"id"`
	Request         Request    `json:"request"`
	Provider        string     `json:"provider"`
	Model           string     `json:"model"`
	Agent           string     `json:"agent"`
	Runtime         string     `json:"runtime"`
	Family          string     `json:"family,omitempty"`
	SelectionReason string     `json:"selection_reason,omitempty"`
	PolicyEpoch     int64      `json:"policy_epoch,omitempty"`
	ReservedCost    float64    `json:"reserved_cost"`
	CreatedAt       time.Time  `json:"created_at"`
	ExpiresAt       time.Time  `json:"expires_at"`
	ConsumedAt      *time.Time `json:"consumed_at,omitempty"`
	LaunchedAt      *time.Time `json:"launched_at,omitempty"`
	LaunchRole      string     `json:"launch_role,omitempty"`
	LaunchIdentity  string     `json:"launch_identity,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	Status          string     `json:"status"`
	Outcome         string     `json:"outcome,omitempty"`
	Useful          *bool      `json:"useful,omitempty"`
}

type Circuit struct {
	Until  time.Time `json:"until"`
	Reason string    `json:"reason"`
}

type Approval struct {
	Classes     []Class   `json:"classes"`
	ApprovedAt  time.Time `json:"approved_at"`
	Automatic   bool      `json:"automatic,omitempty"`
	Agent       string    `json:"agent,omitempty"`
	Runtime     string    `json:"runtime,omitempty"`
	Family      string    `json:"family,omitempty"`
	Reservation float64   `json:"reservation,omitempty"`
	Priority    int       `json:"priority,omitempty"`
}

type Outcome struct {
	LeaseID          string    `json:"lease_id"`
	Model            string    `json:"model,omitempty"`
	Class            Class     `json:"class"`
	Fingerprint      string    `json:"fingerprint"`
	FinishedAt       time.Time `json:"finished_at"`
	ObjectiveOutcome string    `json:"objective_outcome"`
	Useful           bool      `json:"useful"`
}

type EvaluationCharge struct {
	Model      string    `json:"model"`
	Cost       float64   `json:"cost"`
	ReservedAt time.Time `json:"reserved_at"`
}

type State struct {
	Version                 int                 `json:"version"`
	AuditMode               bool                `json:"audit_mode"`
	Leases                  []Lease             `json:"leases,omitempty"`
	Outcomes                []Outcome           `json:"recent_outcomes,omitempty"`
	Circuits                map[Class]Circuit   `json:"class_circuits,omitempty"`
	ProviderCircuits        map[string]Circuit  `json:"provider_circuits,omitempty"`
	ModelCircuits           map[string]Circuit  `json:"model_circuits,omitempty"`
	Approvals               map[string]Approval `json:"approvals,omitempty"`
	LastDispatch            time.Time           `json:"last_dispatch,omitempty"`
	LastSurplus             time.Time           `json:"last_surplus,omitempty"`
	LastDiversity           time.Time           `json:"last_diversity,omitempty"`
	EvaluationJobs          []EvaluationJob     `json:"evaluation_jobs,omitempty"`
	EvaluationLedger        []EvaluationLedger  `json:"evaluation_ledger,omitempty"`
	EvaluationActive        *EvaluationActive   `json:"evaluation_active,omitempty"`
	EvaluationCircuitUntil  time.Time           `json:"evaluation_circuit_until,omitempty"`
	EvaluationCircuitReason string              `json:"evaluation_circuit_reason,omitempty"`
	EvaluationCharges       []EvaluationCharge  `json:"evaluation_charges,omitempty"`
}

type Spend struct {
	FiveHours    float64 `json:"five_hours"`
	Weekly       float64 `json:"weekly"`
	Monthly      float64 `json:"monthly"`
	Reservations float64 `json:"reservations"`
}

type Status struct {
	State              State                        `json:"state"`
	Spend              Spend                        `json:"spend"`
	Limits             map[string]Spend             `json:"limits"`
	Available          map[string]Spend             `json:"available"`
	Evaluation         EvaluationStatus             `json:"evaluation"`
	ProviderDispatches map[string]map[string]int    `json:"provider_dispatches,omitempty"`
	RouteBudgets       map[string]RouteBudgetStatus `json:"route_budgets,omitempty"`
	UsageIsEstimate    bool                         `json:"recorded_usage_is_estimate"`
}

type RouteBudgetStatus struct {
	Model      string `json:"model"`
	Spend      Spend  `json:"recorded_spend"`
	Limits     Spend  `json:"limits"`
	Available  Spend  `json:"estimated_headroom"`
	Estimated  bool   `json:"limit_is_estimate"`
	Source     string `json:"limit_source"`
	ReviewedAt string `json:"limit_reviewed_at"`
}

type Broker struct {
	TownRoot        string
	Now             func() time.Time
	CostReader      func(time.Time) (float64, error)
	ModelCostReader func(string, time.Time) (float64, error)
	TownUp          func() bool
}

func New(townRoot string) *Broker {
	b := &Broker{TownRoot: townRoot, Now: time.Now}
	b.CostReader = b.readGoCost
	b.ModelCostReader = b.readGoModelCost
	b.TownUp = b.townUp
	return b
}

func (b *Broker) statePath() string { return filepath.Join(b.TownRoot, "deacon", "hosted-state.json") }
func (b *Broker) lockPath() string  { return b.statePath() + ".lock" }

func defaultState() State {
	return State{Version: 4, Circuits: map[Class]Circuit{}, ProviderCircuits: map[string]Circuit{}, ModelCircuits: map[string]Circuit{}, Approvals: map[string]Approval{
		"opencode-go/qwen3.7-max": {Classes: []Class{InfrastructureTriage, ModelCrashContinuation, ValidationRepair, DiversityAssist}, ApprovedAt: time.Now(), Agent: "opencode-go", Runtime: "opencode", Family: "qwen", Reservation: .50, Priority: 10},
	}}
}

func (b *Broker) withState(write bool, fn func(*State) error) error {
	if err := os.MkdirAll(filepath.Dir(b.statePath()), 0700); err != nil {
		return err
	}
	l := flock.New(b.lockPath())
	if err := l.Lock(); err != nil {
		return err
	}
	defer func() { _ = l.Unlock() }()
	s, err := b.load()
	if err != nil {
		return err
	}
	if err := fn(&s); err != nil {
		return err
	}
	if write {
		return atomicfile.WriteJSONWithPerm(b.statePath(), &s, 0600)
	}
	return nil
}

func (b *Broker) load() (State, error) {
	s := State{}
	data, err := os.ReadFile(b.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return defaultState(), nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("decoding hosted state: %w", err)
	}
	if s.Circuits == nil {
		s.Circuits = map[Class]Circuit{}
	}
	if s.ProviderCircuits == nil {
		s.ProviderCircuits = map[string]Circuit{}
	}
	if s.ModelCircuits == nil {
		s.ModelCircuits = map[string]Circuit{}
	}
	if s.Approvals == nil {
		s.Approvals = defaultState().Approvals
	}
	// Version 1 approvals and leases represented only OpenCode Go. Migrate them
	// additively; direct Claude/Codex routes are never inferred automatically.
	for model, approval := range s.Approvals {
		provider, _, _ := splitModel(model)
		if approval.Agent == "" && provider == "opencode-go" {
			approval.Agent = "opencode-go"
		}
		if approval.Runtime == "" && provider == "opencode-go" {
			approval.Runtime = "opencode"
		}
		if approval.Family == "" && strings.Contains(strings.ToLower(model), "qwen") {
			approval.Family = "qwen"
		}
		if approval.Reservation == 0 && provider == "opencode-go" {
			approval.Reservation = .50
		}
		if approval.Priority == 0 {
			approval.Priority = 20
		}
		s.Approvals[model] = approval
	}
	for i := range s.Leases {
		l := &s.Leases[i]
		if l.Agent == "" && l.Provider == "opencode-go" {
			l.Agent = "opencode-go"
		}
		if l.Runtime == "" && l.Provider == "opencode-go" {
			l.Runtime = "opencode"
		}
	}
	if s.Version < 3 && len(s.EvaluationCharges) > 0 {
		for _, charge := range s.EvaluationCharges {
			s.EvaluationLedger = append(s.EvaluationLedger, EvaluationLedger{
				Model: charge.Model, Cost: charge.Cost, Kind: "actual",
				Stage: "legacy", CreatedAt: charge.ReservedAt,
			})
		}
		s.EvaluationCharges = nil
	}
	s.Version = 4
	return s, nil
}

func splitModel(model string) (string, string, error) {
	p, m, ok := strings.Cut(model, "/")
	if !ok || p == "" || m == "" {
		return "", "", fmt.Errorf("model must be provider/model")
	}
	return p, m, nil
}

func approvedFor(a Approval, class Class) bool {
	for _, c := range a.Classes {
		if c == class {
			return true
		}
	}
	return false
}

func validateRequest(r Request) error {
	if r.IncidentID == "" || r.Fingerprint == "" || r.LocalEvidence == "" || r.Dossier == "" || r.SuccessCheck == "" || r.Verifier == "" || r.Owner == "" {
		return errors.New("incident, fingerprint, local evidence, dossier, success check, independent verifier, and owner are required")
	}
	if !validClasses[r.Class] {
		return fmt.Errorf("unknown escalation class %q", r.Class)
	}
	if r.EstimatedCost < 0 {
		return errors.New("estimated cost cannot be negative")
	}
	switch r.Class {
	case InfrastructureTriage, ModelCrashContinuation:
		if r.LocalAttempts < 2 {
			return errors.New("at least two failed local probes/attempts are required")
		}
	case ValidationRepair:
		if r.LocalAttempts < 1 {
			return errors.New("one local repair attempt is required")
		}
	case SurplusAssist, DiversityAssist:
		if !r.ActiveWork || r.LocalAttempts < 2 || r.ElapsedMinutes < 60 {
			return errors.New("surplus/diversity assistance requires active work, two checkpoints, and at least 60 minutes without durable progress")
		}
		if r.Class == DiversityAssist && strings.TrimSpace(r.SourceFamily) == "" {
			return errors.New("diversity assistance requires the source model family")
		}
	}
	return nil
}

var normalLimit = Spend{FiveHours: 6, Weekly: 15, Monthly: 30}
var emergencyLimit = Spend{FiveHours: 9.60, Weekly: 24, Monthly: 48}
var reserveLimit = Spend{FiveHours: 2.40, Weekly: 6, Monthly: 12}

func within(spend Spend, add float64, limit Spend) bool {
	return spend.FiveHours+spend.Reservations+add <= limit.FiveHours && spend.Weekly+spend.Reservations+add <= limit.Weekly && spend.Monthly+spend.Reservations+add <= limit.Monthly
}

func (b *Broker) costs(now time.Time) (Spend, error) {
	five, err := b.CostReader(now.Add(-5 * time.Hour))
	if err != nil {
		return Spend{}, err
	}
	week, err := b.CostReader(now.Add(-7 * 24 * time.Hour))
	if err != nil {
		return Spend{}, err
	}
	month, err := b.CostReader(now.Add(-30 * 24 * time.Hour))
	if err != nil {
		return Spend{}, err
	}
	return Spend{FiveHours: five, Weekly: week, Monthly: month}, nil
}

func (b *Broker) costsForModel(model string, now time.Time) (Spend, error) {
	reader := b.ModelCostReader
	if reader == nil {
		return b.costs(now)
	}
	five, err := reader(model, now.Add(-5*time.Hour))
	if err != nil {
		return Spend{}, err
	}
	week, err := reader(model, now.Add(-7*24*time.Hour))
	if err != nil {
		return Spend{}, err
	}
	month, err := reader(model, now.Add(-30*24*time.Hour))
	if err != nil {
		return Spend{}, err
	}
	return Spend{FiveHours: five, Weekly: week, Monthly: month}, nil
}

func reservationForModel(s *State, model string) float64 {
	var total float64
	for _, lease := range s.Leases {
		if lease.Request.Model == model && (lease.Status == "reserved" || lease.Status == "consumed" || lease.Status == "launched") {
			total += lease.ReservedCost
		}
	}
	if s.EvaluationActive != nil && s.EvaluationActive.Model == model {
		total += s.EvaluationActive.ReservedCost
	}
	return total
}

func expire(s *State, now time.Time) {
	for i := range s.Leases {
		l := &s.Leases[i]
		if (l.Status == "reserved" || l.Status == "consumed" || l.Status == "launched") && now.After(l.ExpiresAt) {
			wasConsumed := l.Status == "consumed" || l.Status == "launched"
			l.Status = "expired"
			t := now
			l.FinishedAt = &t
			l.Outcome = "lease expired; ownership returned to local routing"
			useful := false
			l.Useful = &useful
			if wasConsumed {
				recordOutcome(s, l, now, l.Outcome, false)
			}
		}
	}
}

func recordOutcome(s *State, l *Lease, now time.Time, outcome string, useful bool) {
	s.Outcomes = append(s.Outcomes, Outcome{LeaseID: l.ID, Model: l.Request.Model, Class: l.Request.Class, Fingerprint: l.Request.Fingerprint, FinishedAt: now, ObjectiveOutcome: outcome, Useful: useful})
	if len(s.Outcomes) > 100 {
		s.Outcomes = s.Outcomes[len(s.Outcomes)-100:]
	}
	consecutive := 0
	for j := len(s.Outcomes) - 1; j >= 0; j-- {
		if s.Outcomes[j].Class != l.Request.Class {
			continue
		}
		if s.Outcomes[j].Useful {
			break
		}
		consecutive++
	}
	if consecutive >= 3 {
		s.Circuits[l.Request.Class] = Circuit{Until: now.Add(circuitDuration), Reason: "three consecutive non-useful hosted outcomes"}
	}
}

func reservationTotal(s *State) float64 {
	var n float64
	for _, l := range s.Leases {
		if l.Status == "reserved" || l.Status == "consumed" || l.Status == "launched" {
			n += l.ReservedCost
		}
	}
	if s.EvaluationActive != nil {
		n += s.EvaluationActive.ReservedCost
	}
	return n
}

func (b *Broker) Acquire(r Request) (*Lease, error) {
	if os.Getenv("GT_HOSTED_LEASE_ID") != "" {
		return nil, errors.New("hosted self-handoff is denied; ownership returns to local routing")
	}
	if err := validateRequest(r); err != nil {
		return nil, err
	}
	now := b.Now()
	policyEpoch, err := b.validateCallerEpoch()
	if err != nil {
		return nil, err
	}
	// Admission is route-specific. Aggregate recorded cost remains status-only
	// because one busy model must not consume another model's allowance.
	spend, spendErr := Spend{}, error(nil)
	var result *Lease
	var evaluationYield error
	err = b.withState(true, func(s *State) error {
		expire(s, now)
		spend.Reservations = reservationTotal(s)
		if s.EvaluationActive != nil {
			s.EvaluationActive.PreemptRequested = true
			s.EvaluationActive.PreemptPriority = r.Priority
			s.EvaluationActive.PreemptRequestedAt = now
			evaluationYield = errors.New("hosted evaluation is yielding to incident work; retry lease acquisition")
			return nil
		}
		if c, ok := s.Circuits[r.Class]; ok && now.Before(c.Until) {
			return fmt.Errorf("%s circuit open until %s: %s", r.Class, c.Until.Format(time.RFC3339), c.Reason)
		}
		for _, l := range s.Leases {
			if l.Request.Fingerprint == r.Fingerprint && l.Status != "denied" {
				return errors.New("fingerprint already received a hosted attempt")
			}
			if l.Status == "reserved" || l.Status == "consumed" || l.Status == "launched" {
				return errors.New("another hosted job is active")
			}
		}
		p0 := strings.EqualFold(r.Priority, "P0")
		if !p0 && !s.LastDispatch.IsZero() && now.Sub(s.LastDispatch) < cooldown {
			return errors.New("non-P0 hosted cooldown is active")
		}
		if r.Class == SurplusAssist || r.Class == DiversityAssist {
			last := s.LastSurplus
			if s.LastDiversity.After(last) {
				last = s.LastDiversity
			}
			if !last.IsZero() && now.Sub(last) < 24*time.Hour {
				return errors.New("surplus/diversity assistance is limited to one combined dispatch per 24 hours")
			}
		}
		route, reason, selectErr := b.selectRoute(s, r, now, spend, spendErr, p0)
		if selectErr != nil {
			return selectErr
		}
		provider, model, _ := splitModel(route.Model)
		r.Model = route.Model
		r.EstimatedCost = route.Approval.Reservation
		lease := Lease{ID: "hl_" + uuid.NewString(), Request: r, Provider: provider, Model: model, Agent: route.Approval.Agent, Runtime: route.Approval.Runtime, Family: route.Approval.Family, SelectionReason: reason, PolicyEpoch: policyEpoch, ReservedCost: route.Approval.Reservation, CreatedAt: now, ExpiresAt: now.Add(leaseTTL), Status: "reserved"}
		s.Leases = append(s.Leases, lease)
		s.LastDispatch = now
		if r.Class == SurplusAssist {
			s.LastSurplus = now
		}
		if r.Class == DiversityAssist {
			s.LastDiversity = now
		}
		result = &s.Leases[len(s.Leases)-1]
		return nil
	})
	if err != nil {
		return nil, err
	}
	if evaluationYield != nil {
		return nil, evaluationYield
	}
	copy := *result
	return &copy, nil
}

type routeChoice struct {
	Model     string
	Approval  Approval
	DayCount  int
	WeekCount int
	LastUsed  time.Time
}

func (b *Broker) validateCallerEpoch() (int64, error) {
	data, err := os.ReadFile(filepath.Join(b.TownRoot, "settings", "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading hosted policy epoch: %w", err)
	}
	var cfg struct {
		HostedPolicy *struct {
			Enabled     bool  `json:"enabled"`
			PolicyEpoch int64 `json:"policy_epoch"`
		} `json:"hosted_policy"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return 0, fmt.Errorf("decoding hosted policy epoch: %w", err)
	}
	if cfg.HostedPolicy == nil || !cfg.HostedPolicy.Enabled {
		return 0, nil
	}
	epoch := cfg.HostedPolicy.PolicyEpoch
	if os.Getenv("GT_ROLE") != "" {
		inherited, parseErr := strconv.ParseInt(os.Getenv("GT_HOSTED_POLICY_EPOCH"), 10, 64)
		if parseErr != nil || inherited != epoch {
			return 0, fmt.Errorf("stale town session policy epoch; restart locally before requesting hosted work")
		}
	}
	return epoch, nil
}

func subscriptionRuntime(runtime string) bool {
	return runtime == "codex" || runtime == "claude"
}

func routeUse(s *State, runtime string, now time.Time) (day, week int, last time.Time) {
	for _, l := range s.Leases {
		if l.Runtime != runtime || l.Status == "denied" {
			continue
		}
		age := now.Sub(l.CreatedAt)
		if age >= 0 && age <= 7*24*time.Hour {
			week++
			if age <= 24*time.Hour {
				day++
			}
			if l.CreatedAt.After(last) {
				last = l.CreatedAt
			}
		}
	}
	return day, week, last
}

func directWeekUse(s *State, now time.Time) int {
	n := 0
	for _, l := range s.Leases {
		if subscriptionRuntime(l.Runtime) && l.Status != "denied" && now.Sub(l.CreatedAt) >= 0 && now.Sub(l.CreatedAt) <= 7*24*time.Hour {
			n++
		}
	}
	return n
}

func (b *Broker) selectRoute(s *State, request Request, now time.Time, spend Spend, spendErr error, p0 bool) (routeChoice, string, error) {
	catalog, _ := LoadCatalog(b.TownRoot)
	var choices []routeChoice
	for model, approval := range s.Approvals {
		if !approvedFor(approval, request.Class) || approval.Agent == "" || approval.Runtime == "" {
			continue
		}
		provider, _, modelErr := splitModel(model)
		if modelErr != nil {
			continue
		}
		if c, ok := s.ProviderCircuits[provider]; ok && now.Before(c.Until) {
			continue
		}
		if c, ok := s.ModelCircuits[model]; ok && now.Before(c.Until) {
			continue
		}
		if candidate, exists := catalog.Candidates[model]; exists && candidate.Status != "active" {
			continue
		}
		if request.Class == DiversityAssist && strings.EqualFold(strings.TrimSpace(approval.Family), strings.TrimSpace(request.SourceFamily)) {
			continue
		}
		day, week, last := routeUse(s, approval.Runtime, now)
		if subscriptionRuntime(approval.Runtime) {
			if day >= 1 || week >= 2 || directWeekUse(s, now) >= 3 {
				continue
			}
		} else if provider == "opencode-go" {
			modelSpend, modelSpendErr := b.costsForModel(model, now)
			if modelSpendErr != nil {
				continue
			}
			modelSpend.Reservations = reservationForModel(s, model)
			limit, _ := GoModelLimit(model)
			if p0 {
				limit = scaleSpend(limit, 1.6)
			}
			if (request.Class == SurplusAssist || request.Class == DiversityAssist) &&
				(modelSpend.FiveHours+modelSpend.Reservations >= limit.FiveHours*.25 || modelSpend.Weekly+modelSpend.Reservations >= limit.Weekly*.25 || modelSpend.Monthly+modelSpend.Reservations >= limit.Monthly*.25) {
				continue
			}
			if !within(modelSpend, approval.Reservation, limit) {
				continue
			}
		}
		choices = append(choices, routeChoice{Model: model, Approval: approval, DayCount: day, WeekCount: week, LastUsed: last})
	}
	if len(choices) == 0 {
		if spendErr != nil {
			return routeChoice{}, "", fmt.Errorf("no eligible hosted route; OpenCode Go accounting unavailable: %w", spendErr)
		}
		return routeChoice{}, "", errors.New("no approved hosted route has quota headroom for this class")
	}
	if request.Class != DiversityAssist && request.SelectionIntent != "diversity" && request.Model != "" {
		for _, choice := range choices {
			if choice.Model == request.Model {
				return choice, "requested approved route; broker verified quota and policy", nil
			}
		}
	}
	diversity := request.Class == DiversityAssist || request.SelectionIntent == "diversity"
	sort.Slice(choices, func(i, j int) bool {
		if diversity {
			if choices[i].WeekCount != choices[j].WeekCount {
				return choices[i].WeekCount < choices[j].WeekCount
			}
			if !choices[i].LastUsed.Equal(choices[j].LastUsed) {
				return choices[i].LastUsed.Before(choices[j].LastUsed)
			}
		}
		if choices[i].Approval.Priority != choices[j].Approval.Priority {
			return choices[i].Approval.Priority < choices[j].Approval.Priority
		}
		if choices[i].Approval.Reservation != choices[j].Approval.Reservation {
			return choices[i].Approval.Reservation < choices[j].Approval.Reservation
		}
		return choices[i].Model < choices[j].Model
	})
	reason := "cheapest qualified approved route"
	if diversity {
		reason = "different-family diversity route; least-used eligible provider"
	}
	return choices[0], reason, nil
}

func (b *Broker) Consume(id, owner string) (*Lease, error) {
	now := b.Now()
	var out *Lease
	err := b.withState(true, func(s *State) error {
		expire(s, now)
		for i := range s.Leases {
			l := &s.Leases[i]
			if l.ID != id {
				continue
			}
			if l.Request.Owner != owner {
				return errors.New("lease owner mismatch")
			}
			if l.Status != "reserved" {
				return fmt.Errorf("lease is %s, not reserved", l.Status)
			}
			t := now
			l.ConsumedAt = &t
			l.ExpiresAt = now.Add(maxRuntime)
			l.Status = "consumed"
			c := *l
			out = &c
			return nil
		}
		return errors.New("lease not found")
	})
	return out, err
}

// ClaimLaunch is the final, atomic process-creation authorization. A consumed
// lease can claim exactly one launch, and the runtime alias and exact model must
// match the broker's route rather than caller-controlled flags.
func (b *Broker) ClaimLaunch(id, owner, agent, fullModel, role, identity string) (*Lease, error) {
	now := b.Now()
	currentEpoch, err := b.validateCallerEpoch()
	if err != nil {
		return nil, err
	}
	var out *Lease
	err = b.withState(true, func(s *State) error {
		expire(s, now)
		for i := range s.Leases {
			l := &s.Leases[i]
			if l.ID != id {
				continue
			}
			if l.Request.Owner != owner {
				return errors.New("lease owner mismatch")
			}
			if l.Status != "consumed" {
				return fmt.Errorf("lease is %s, not consumed and launchable", l.Status)
			}
			if l.PolicyEpoch != currentEpoch {
				return errors.New("lease policy epoch is stale")
			}
			if strings.TrimSpace(agent) != l.Agent {
				return fmt.Errorf("lease pins agent %q, got %q", l.Agent, agent)
			}
			wantModel := l.Provider + "/" + l.Model
			if strings.TrimSpace(fullModel) != wantModel {
				return fmt.Errorf("lease pins model %q, got %q", wantModel, fullModel)
			}
			switch role {
			case "boot":
				if l.Request.Class != InfrastructureTriage {
					return fmt.Errorf("lease class %s cannot launch Boot", l.Request.Class)
				}
			case "polecat":
				switch l.Request.Class {
				case ModelCrashContinuation, ValidationRepair, SurplusAssist, DiversityAssist:
				default:
					return fmt.Errorf("lease class %s cannot launch a Polecat", l.Request.Class)
				}
			default:
				return fmt.Errorf("hosted lease cannot launch persistent role %q", role)
			}
			t := now
			l.LaunchedAt = &t
			l.LaunchRole = role
			l.LaunchIdentity = identity
			l.Status = "launched"
			copy := *l
			out = &copy
			return nil
		}
		return errors.New("lease not found")
	})
	return out, err
}

// ValidateConsumed lets a launcher prove that a lease was atomically consumed
// before it starts a hosted process. It never changes lease state.
func (b *Broker) ValidateConsumed(id string) (*Lease, error) {
	now := b.Now()
	var out *Lease
	err := b.withState(false, func(s *State) error {
		for i := range s.Leases {
			l := &s.Leases[i]
			if l.ID != id {
				continue
			}
			if (l.Status != "consumed" && l.Status != "launched") || now.After(l.ExpiresAt) {
				return errors.New("hosted lease is not active and consumed")
			}
			copy := *l
			out = &copy
			return nil
		}
		return errors.New("hosted lease not found")
	})
	return out, err
}

// GetLease returns broker-owned route metadata without changing lease state.
func (b *Broker) GetLease(id string) (*Lease, error) {
	var out *Lease
	err := b.withState(false, func(s *State) error {
		for i := range s.Leases {
			if s.Leases[i].ID == id {
				copy := s.Leases[i]
				out = &copy
				return nil
			}
		}
		return errors.New("lease not found")
	})
	return out, err
}

func (b *Broker) Complete(id, owner, objectiveOutcome string, useful bool) error {
	if strings.TrimSpace(objectiveOutcome) == "" {
		return errors.New("objective outcome is required")
	}
	now := b.Now()
	revokedModel := ""
	err := b.withState(true, func(s *State) error {
		for i := range s.Leases {
			l := &s.Leases[i]
			if l.ID != id {
				continue
			}
			if l.Request.Owner != owner {
				return errors.New("lease owner mismatch")
			}
			if l.Status != "consumed" && l.Status != "launched" {
				return fmt.Errorf("lease is %s, not active", l.Status)
			}
			t := now
			l.FinishedAt = &t
			l.Status = "completed"
			l.Outcome = objectiveOutcome
			l.Useful = &useful
			recordOutcome(s, l, now, objectiveOutcome, useful)
			modelFailures := 0
			for j := len(s.Leases) - 1; j >= 0; j-- {
				prior := s.Leases[j]
				if prior.Request.Model != l.Request.Model || prior.Useful == nil {
					continue
				}
				if *prior.Useful {
					break
				}
				modelFailures++
			}
			if modelFailures >= 2 {
				if approval, ok := s.Approvals[l.Request.Model]; ok && approval.Automatic {
					delete(s.Approvals, l.Request.Model)
					revokedModel = l.Request.Model
				}
			}
			return nil
		}
		return errors.New("lease not found")
	})
	if err != nil {
		return err
	}
	if revokedModel != "" {
		return b.MarkCandidateRevoked(revokedModel, "two consecutive non-useful outcomes")
	}
	return nil
}

func (b *Broker) Release(id, owner, reason string) error {
	now := b.Now()
	revokedModel := ""
	err := b.withState(true, func(s *State) error {
		for i := range s.Leases {
			l := &s.Leases[i]
			if l.ID != id {
				continue
			}
			if l.Request.Owner != owner {
				return errors.New("lease owner mismatch")
			}
			if l.Status != "reserved" && l.Status != "consumed" && l.Status != "launched" {
				return fmt.Errorf("lease is already %s", l.Status)
			}
			t := now
			l.FinishedAt = &t
			l.Status = "released"
			l.Outcome = reason
			useful := false
			l.Useful = &useful
			if l.ConsumedAt != nil {
				recordOutcome(s, l, now, reason, false)
				modelFailures := 0
				for j := len(s.Leases) - 1; j >= 0; j-- {
					prior := s.Leases[j]
					if prior.Request.Model != l.Request.Model || prior.Useful == nil {
						continue
					}
					if *prior.Useful {
						break
					}
					modelFailures++
				}
				if modelFailures >= 2 {
					if approval, ok := s.Approvals[l.Request.Model]; ok && approval.Automatic {
						delete(s.Approvals, l.Request.Model)
						revokedModel = l.Request.Model
					}
				}
			}
			if until, ok := quotaReset(reason, now); ok {
				s.ModelCircuits[l.Request.Model] = Circuit{Until: until, Reason: "model quota rejection: " + reason}
			}
			return nil
		}
		return errors.New("lease not found")
	})
	if err != nil {
		return err
	}
	if revokedModel != "" {
		return b.MarkCandidateRevoked(revokedModel, "two consecutive runtime/non-useful outcomes")
	}
	return nil
}

var resetAtPattern = regexp.MustCompile(`(?i)(?:reset(?:s)?(?: at|:)?\s*)(\d{4}-\d\d-\d\dT\d\d:\d\d(?::\d\d)?(?:Z|[+-]\d\d:\d\d))`)
var resetInPattern = regexp.MustCompile(`(?i)reset(?:s)? in\s+([0-9]+(?:\.[0-9]+)?[smhd])`)

func quotaReset(message string, now time.Time) (time.Time, bool) {
	if !strings.Contains(strings.ToLower(message), "quota") && !strings.Contains(strings.ToLower(message), "rate limit") {
		return time.Time{}, false
	}
	if m := resetAtPattern.FindStringSubmatch(message); len(m) == 2 {
		if t, err := time.Parse(time.RFC3339, m[1]); err == nil {
			return t, true
		}
	}
	if m := resetInPattern.FindStringSubmatch(message); len(m) == 2 {
		raw := strings.ReplaceAll(m[1], "d", "h")
		if strings.HasSuffix(m[1], "d") {
			n, _ := strconv.ParseFloat(strings.TrimSuffix(m[1], "d"), 64)
			return now.Add(time.Duration(n * 24 * float64(time.Hour))), true
		}
		if d, err := time.ParseDuration(raw); err == nil {
			return now.Add(d), true
		}
	}
	return now.Add(5 * time.Hour), true
}

func (b *Broker) SetApproval(model string, classes []Class, automatic bool) error {
	provider, _, err := splitModel(model)
	if err != nil {
		return err
	}
	if provider != "opencode-go" {
		return errors.New("non-Go approval requires an explicit trusted agent/runtime route")
	}
	family := ""
	if strings.Contains(strings.ToLower(model), "qwen") {
		family = "qwen"
	}
	return b.SetRouteApproval(model, "opencode-go", "opencode", family, .50, 10, classes, automatic)
}

// SetRouteApproval promotes an exact model through a trusted, fixed launcher.
// Market discovery alone never calls this for Claude or Codex.
func (b *Broker) SetRouteApproval(model, agent, runtime, family string, reservation float64, priority int, classes []Class, automatic bool) error {
	if _, _, err := splitModel(model); err != nil {
		return err
	}
	if strings.TrimSpace(agent) == "" || (runtime != "opencode" && runtime != "codex" && runtime != "claude") {
		return errors.New("trusted agent and runtime (opencode, codex, or claude) are required")
	}
	if reservation < 0 {
		return errors.New("route reservation cannot be negative")
	}
	if priority <= 0 {
		priority = 20
	}
	for _, c := range classes {
		if !validClasses[c] {
			return fmt.Errorf("unknown class %q", c)
		}
	}
	return b.withState(true, func(s *State) error {
		s.Approvals[model] = Approval{Classes: classes, ApprovedAt: b.Now(), Automatic: automatic, Agent: agent, Runtime: runtime, Family: family, Reservation: reservation, Priority: priority}
		return nil
	})
}
func (b *Broker) Revoke(model string) error {
	if err := b.withState(true, func(s *State) error { delete(s.Approvals, model); return nil }); err != nil {
		return err
	}
	if err := b.CancelEvaluationsForModel(model, "model approval or catalog route was revoked"); err != nil {
		return err
	}
	return b.MarkCandidateRevoked(model, "human or policy revocation")
}

func (b *Broker) GetStatus() (Status, error) {
	now := b.Now()
	spend, err := b.costs(now)
	if err != nil {
		return Status{}, err
	}
	var state State
	err = b.withState(true, func(s *State) error { expire(s, now); spend.Reservations = reservationTotal(s); state = *s; return nil })
	if err != nil {
		return Status{}, err
	}
	available := func(l Spend) Spend {
		return Spend{FiveHours: max(0, l.FiveHours-spend.FiveHours-spend.Reservations), Weekly: max(0, l.Weekly-spend.Weekly-spend.Reservations), Monthly: max(0, l.Monthly-spend.Monthly-spend.Reservations)}
	}
	providerDispatches := map[string]map[string]int{}
	routeBudgets := map[string]RouteBudgetStatus{}
	for model := range state.Approvals {
		provider, _, splitErr := splitModel(model)
		if splitErr != nil || provider != "opencode-go" {
			continue
		}
		modelSpend, modelErr := b.costsForModel(model, now)
		if modelErr != nil {
			continue
		}
		modelSpend.Reservations = reservationForModel(&state, model)
		limit, metadata := GoModelLimit(model)
		headroom := Spend{FiveHours: max(0, limit.FiveHours-modelSpend.FiveHours-modelSpend.Reservations), Weekly: max(0, limit.Weekly-modelSpend.Weekly-modelSpend.Reservations), Monthly: max(0, limit.Monthly-modelSpend.Monthly-modelSpend.Reservations)}
		routeBudgets[model] = RouteBudgetStatus{Model: model, Spend: modelSpend, Limits: limit, Available: headroom, Estimated: metadata.Estimated, Source: metadata.Source, ReviewedAt: metadata.ReviewedAt}
	}
	for _, runtime := range []string{"opencode", "codex", "claude"} {
		day, week, _ := routeUse(&state, runtime, now)
		providerDispatches[runtime] = map[string]int{"24_hours": day, "7_days": week}
	}
	return Status{State: state, Spend: spend, Limits: map[string]Spend{"normal_fallback": normalLimit, "p0_emergency_fallback": emergencyLimit, "manual_reserve": reserveLimit}, Available: map[string]Spend{"normal_fallback": available(normalLimit), "p0_emergency_fallback": available(emergencyLimit)}, Evaluation: evaluationStatus(&state, now), ProviderDispatches: providerDispatches, RouteBudgets: routeBudgets, UsageIsEstimate: true}, nil
}

func (b *Broker) readGoCost(since time.Time) (float64, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, err
	}
	db := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	query := fmt.Sprintf("select coalesce(sum(cost),0) from session where time_created >= %d and json_extract(model,'$.providerID')='opencode-go';", since.UnixMilli())
	out, err := exec.Command("sqlite3", db, query).CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("sqlite3: %w: %s", err, strings.TrimSpace(string(out)))
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return 0, fmt.Errorf("parsing cost: %w", err)
	}
	return v, nil
}

func (b *Broker) readGoModelCost(model string, since time.Time) (float64, error) {
	_, modelID, err := splitModel(model)
	if err != nil {
		return 0, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, err
	}
	db := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	query := fmt.Sprintf("select coalesce(sum(cost),0) from session where time_created >= %d and json_extract(model,'$.providerID')='opencode-go' and json_extract(model,'$.id')=%s;", since.UnixMilli(), sqlQuote(modelID))
	out, err := exec.Command("sqlite3", db, query).CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("sqlite3: %w: %s", err, strings.TrimSpace(string(out)))
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return 0, fmt.Errorf("parsing model cost: %w", err)
	}
	return v, nil
}

func sqlQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

func OpenProviderCircuit(townRoot, provider, reason string, until time.Time) error {
	b := New(townRoot)
	return b.withState(true, func(s *State) error { s.ProviderCircuits[provider] = Circuit{Until: until, Reason: reason}; return nil })
}
