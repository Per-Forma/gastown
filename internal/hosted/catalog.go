package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/atomicfile"
)

const ModelsDevURL = "https://models.dev/api.json"

const CatalogSchemaVersion = 2

const (
	PriceKnownFree = "known-free"
	PriceKnownPaid = "known-paid"
	PriceUnknown   = "unknown"
)

type Candidate struct {
	ID                 string     `json:"id"`
	Provider           string     `json:"provider"`
	Name               string     `json:"name"`
	Source             string     `json:"source"`
	Documentation      string     `json:"documentation,omitempty"`
	Status             string     `json:"status"`
	InputCost          *float64   `json:"input_cost"`
	OutputCost         *float64   `json:"output_cost"`
	CacheReadCost      *float64   `json:"cache_read_cost,omitempty"`
	CacheWriteCost     *float64   `json:"cache_write_cost,omitempty"`
	Pricing            string     `json:"pricing"`
	Context            int64      `json:"context"`
	Output             int64      `json:"output"`
	ToolCall           bool       `json:"tool_call"`
	TextInput          bool       `json:"text_input"`
	TextOutput         bool       `json:"text_output"`
	ReleaseDate        string     `json:"release_date,omitempty"`
	Exceptional        bool       `json:"exceptional_value"`
	Accessible         bool       `json:"already_accessible"`
	EvaluationEligible bool       `json:"evaluation_eligible"`
	EligibilityReasons []string   `json:"eligibility_reason_codes,omitempty"`
	Qualification      string     `json:"qualification_state"`
	EvaluationJobID    string     `json:"evaluation_job_id,omitempty"`
	CatalogFingerprint string     `json:"catalog_fingerprint,omitempty"`
	LastEvaluation     *time.Time `json:"last_evaluation,omitempty"`
	NextEvaluation     *time.Time `json:"next_evaluation,omitempty"`
	EvaluationOutcome  string     `json:"evaluation_outcome,omitempty"`
	EvidenceCount      int        `json:"evidence_count,omitempty"`
	BaselineComparison string     `json:"baseline_comparison,omitempty"`
	ObservedCost       float64    `json:"observed_cost,omitempty"`
	MetadataUpdatedAt  time.Time  `json:"metadata_updated_at,omitempty"`
	LastSeen           time.Time  `json:"last_seen"`
}
type CatalogSource struct {
	Name        string    `json:"name"`
	LastSuccess time.Time `json:"last_success,omitempty"`
	LastAttempt time.Time `json:"last_attempt,omitempty"`
	Status      string    `json:"status"`
	Error       string    `json:"error,omitempty"`
}
type Catalog struct {
	Version           int                      `json:"version"`
	UpdatedAt         time.Time                `json:"updated_at"`
	Candidates        map[string]Candidate     `json:"candidates"`
	LastGoSuccess     time.Time                `json:"last_go_success,omitempty"`
	LastGlobalSuccess time.Time                `json:"last_global_success,omitempty"`
	Errors            []string                 `json:"errors,omitempty"`
	Sources           map[string]CatalogSource `json:"sources,omitempty"`
	PendingDigest     []CatalogEvent           `json:"pending_digest,omitempty"`
	EventHistory      []CatalogEvent           `json:"event_history,omitempty"`
}
type CatalogEvent struct {
	Kind       string    `json:"kind"`
	Model      string    `json:"model"`
	Message    string    `json:"message"`
	Immediate  bool      `json:"immediate"`
	ObservedAt time.Time `json:"observed_at,omitempty"`
}
type ScanResult struct {
	Catalog           Catalog        `json:"catalog"`
	Events            []CatalogEvent `json:"events"`
	PromotionBlocked  bool           `json:"promotion_blocked"`
	EvaluationEnqueue *EnqueueResult `json:"evaluation_enqueue,omitempty"`
}

type rawModel struct {
	Name        string                           `json:"name"`
	Status      string                           `json:"status"`
	ToolCall    bool                             `json:"tool_call"`
	ReleaseDate string                           `json:"release_date"`
	Modalities  struct{ Input, Output []string } `json:"modalities"`
	Limit       struct{ Context, Output int64 }  `json:"limit"`
	Cost        struct {
		Input      *float64 `json:"input"`
		Output     *float64 `json:"output"`
		CacheRead  *float64 `json:"cache_read"`
		CacheWrite *float64 `json:"cache_write"`
	} `json:"cost"`
	Capabilities struct {
		ToolCall bool `json:"toolcall"`
		Input    struct {
			Text bool `json:"text"`
		} `json:"input"`
		Output struct {
			Text bool `json:"text"`
		} `json:"output"`
	} `json:"capabilities"`
}
type rawProvider struct {
	Name   string              `json:"name"`
	Doc    string              `json:"doc"`
	Models map[string]rawModel `json:"models"`
}

func CatalogPath(root string) string { return filepath.Join(root, "deacon", "hosted-catalog.json") }
func LoadCatalog(root string) (Catalog, error) {
	c := Catalog{Version: CatalogSchemaVersion, Candidates: map[string]Candidate{}, Sources: map[string]CatalogSource{}}
	d, err := os.ReadFile(CatalogPath(root))
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(d, &c); err != nil {
		return c, err
	}
	if c.Candidates == nil {
		c.Candidates = map[string]Candidate{}
	}
	if c.Sources == nil {
		c.Sources = map[string]CatalogSource{}
	}
	priorVersion := c.Version
	for id, candidate := range c.Candidates {
		// Schema v1 could not distinguish a missing Models.dev price from an
		// explicit free price. Treat those old zero pairs as unknown until the
		// next successful source refresh. Authenticated Go zeroes were explicit.
		if priorVersion < CatalogSchemaVersion && candidate.Source == "models.dev" &&
			candidate.InputCost != nil && candidate.OutputCost != nil &&
			*candidate.InputCost == 0 && *candidate.OutputCost == 0 {
			candidate.InputCost, candidate.OutputCost = nil, nil
		}
		normalizeCandidate(&candidate)
		c.Candidates[id] = candidate
	}
	c.Version = CatalogSchemaVersion
	if priorVersion < CatalogSchemaVersion {
		if err := atomicfile.WriteJSONWithPerm(CatalogPath(root), &c, 0600); err != nil {
			return c, fmt.Errorf("migrating hosted catalog to schema v2: %w", err)
		}
	}
	return c, nil
}

func priceValue(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func priceState(m Candidate) string {
	if m.InputCost == nil || m.OutputCost == nil {
		return PriceUnknown
	}
	if *m.InputCost == 0 && *m.OutputCost == 0 {
		return PriceKnownFree
	}
	return PriceKnownPaid
}

func exceptional(m Candidate) bool {
	return m.Status == "active" && m.ToolCall && m.TextInput && m.TextOutput && m.Context >= 128000 && m.Output >= 8000 &&
		m.Pricing != PriceUnknown && ((priceValue(m.InputCost) == 0 && priceValue(m.OutputCost) == 0) || (priceValue(m.InputCost) <= .25 && priceValue(m.OutputCost) <= .75))
}

func normalizeCandidate(m *Candidate) {
	if strings.TrimSpace(m.Status) == "" {
		m.Status = "unknown"
	}
	m.Pricing = priceState(*m)
	m.Exceptional = exceptional(*m)
	reasons := make([]string, 0, 8)
	if m.Status == "unknown" {
		reasons = append(reasons, "status-unknown")
	} else if m.Status != "active" {
		reasons = append(reasons, "status-not-active")
	}
	if m.Pricing == PriceUnknown {
		reasons = append(reasons, "price-unknown")
	}
	if !m.Accessible {
		reasons = append(reasons, "availability-unverified")
	}
	if !m.ToolCall {
		reasons = append(reasons, "tool-calling-missing")
	}
	if !m.TextInput {
		reasons = append(reasons, "text-input-missing")
	}
	if !m.TextOutput {
		reasons = append(reasons, "text-output-missing")
	}
	if m.Context < 128000 {
		reasons = append(reasons, "context-below-minimum")
	}
	if m.Output < 8000 {
		reasons = append(reasons, "output-below-minimum")
	}
	if m.Pricing != PriceUnknown && priceValue(m.InputCost) > .25 || m.Pricing != PriceUnknown && priceValue(m.OutputCost) > .75 {
		reasons = append(reasons, "price-above-exceptional-threshold")
	}
	m.EligibilityReasons = reasons
	m.EvaluationEligible = len(reasons) == 0
}

func preserveCandidateEvaluation(next Candidate, prior Candidate) Candidate {
	next.Qualification = prior.Qualification
	next.EvaluationJobID = prior.EvaluationJobID
	next.CatalogFingerprint = prior.CatalogFingerprint
	next.LastEvaluation = prior.LastEvaluation
	next.NextEvaluation = prior.NextEvaluation
	next.EvaluationOutcome = prior.EvaluationOutcome
	next.EvidenceCount = prior.EvidenceCount
	next.BaselineComparison = prior.BaselineComparison
	next.ObservedCost = prior.ObservedCost
	return next
}
func has(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func fetchGlobal(client *http.Client) (map[string]Candidate, error) {
	r, err := client.Get(ModelsDevURL)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode/100 != 2 {
		return nil, fmt.Errorf("models.dev returned %s", r.Status)
	}
	var providers map[string]rawProvider
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<20)).Decode(&providers); err != nil {
		return nil, err
	}
	now := time.Now()
	out := map[string]Candidate{}
	for pid, p := range providers {
		for mid, m := range p.Models {
			id := pid + "/" + mid
			c := Candidate{ID: id, Provider: pid, Name: m.Name, Source: "models.dev", Documentation: p.Doc, Status: m.Status, InputCost: m.Cost.Input, OutputCost: m.Cost.Output, CacheReadCost: m.Cost.CacheRead, CacheWriteCost: m.Cost.CacheWrite, Context: m.Limit.Context, Output: m.Limit.Output, ToolCall: m.ToolCall, TextInput: has(m.Modalities.Input, "text"), TextOutput: has(m.Modalities.Output, "text"), ReleaseDate: m.ReleaseDate, Qualification: "discovered", MetadataUpdatedAt: now, LastSeen: now}
			normalizeCandidate(&c)
			out[id] = c
		}
	}
	return out, nil
}

// parseVerboseModels parses OpenCode's model-name line followed by a JSON
// metadata object. It intentionally ignores non-model diagnostic lines.
func parseVerboseModels(data []byte) (map[string]Candidate, error) {
	lines := bytes.Split(data, []byte("\n"))
	out := map[string]Candidate{}
	now := time.Now()
	for i := 0; i < len(lines); i++ {
		name := strings.TrimSpace(string(lines[i]))
		if !strings.HasPrefix(name, "opencode-go/") {
			continue
		}
		i++
		for i < len(lines) && strings.TrimSpace(string(lines[i])) == "" {
			i++
		}
		if i >= len(lines) || !strings.HasPrefix(strings.TrimSpace(string(lines[i])), "{") {
			continue
		}
		var block []byte
		depth := 0
		for ; i < len(lines); i++ {
			line := lines[i]
			block = append(block, line...)
			block = append(block, '\n')
			depth += bytes.Count(line, []byte("{")) - bytes.Count(line, []byte("}"))
			if depth == 0 {
				break
			}
		}
		var m rawModel
		if err := json.Unmarshal(block, &m); err != nil {
			return nil, fmt.Errorf("parsing %s metadata: %w", name, err)
		}
		c := Candidate{ID: name, Provider: "opencode-go", Name: m.Name, Source: "opencode-go", Status: m.Status, InputCost: m.Cost.Input, OutputCost: m.Cost.Output, CacheReadCost: m.Cost.CacheRead, CacheWriteCost: m.Cost.CacheWrite, Context: m.Limit.Context, Output: m.Limit.Output, ToolCall: m.ToolCall, TextInput: has(m.Modalities.Input, "text"), TextOutput: has(m.Modalities.Output, "text"), ReleaseDate: m.ReleaseDate, Accessible: true, Qualification: "discovered", MetadataUpdatedAt: now, LastSeen: now}
		if m.Capabilities.ToolCall {
			c.ToolCall = true
		}
		if m.Capabilities.Input.Text {
			c.TextInput = true
		}
		if m.Capabilities.Output.Text {
			c.TextOutput = true
		}
		normalizeCandidate(&c)
		out[name] = c
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no OpenCode Go models parsed")
	}
	return out, nil
}

func fetchGo() (map[string]Candidate, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "opencode", "models", "opencode-go", "--refresh", "--verbose")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("opencode catalog refresh timed out: %w", ctx.Err())
		}
		return nil, fmt.Errorf("opencode catalog refresh: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return parseVerboseModels(out)
}

var fetchGlobalCatalog = fetchGlobal
var fetchGoCatalog = fetchGo

func diffCatalog(old Catalog, next map[string]Candidate, source string) []CatalogEvent {
	var e []CatalogEvent
	for id, n := range next {
		o, ok := old.Candidates[id]
		if !ok {
			if n.Exceptional && n.Pricing == PriceKnownFree {
				e = append(e, CatalogEvent{Kind: "new-free", Model: id, Message: id + " is newly free and meets the capability threshold", Immediate: true})
			} else {
				e = append(e, CatalogEvent{Kind: "addition", Model: id, Message: id + " was added"})
			}
			continue
		}
		if o.Pricing != n.Pricing || priceValue(o.InputCost) != priceValue(n.InputCost) || priceValue(o.OutputCost) != priceValue(n.OutputCost) {
			immediate := o.Qualification == "qualified-surplus"
			e = append(e, CatalogEvent{Kind: "repriced", Model: id, Message: fmt.Sprintf("%s pricing changed from %s %.4f/%.4f to %s %.4f/%.4f", id, o.Pricing, priceValue(o.InputCost), priceValue(o.OutputCost), n.Pricing, priceValue(n.InputCost), priceValue(n.OutputCost)), Immediate: immediate})
		}
		if n.Source == "opencode-go" && !o.Exceptional && n.Exceptional && n.Pricing == PriceKnownFree {
			e = append(e, CatalogEvent{Kind: "new-free", Model: id, Message: id + " is newly free and meets the capability threshold", Immediate: true})
		}
		if o.ToolCall && !n.ToolCall || o.Context >= 128000 && n.Context < 128000 || o.Output >= 8000 && n.Output < 8000 {
			e = append(e, CatalogEvent{Kind: "capability-loss", Model: id, Message: id + " lost a required capability", Immediate: true})
		}
	}
	for id, o := range old.Candidates {
		if o.Source == source && o.Status != "removed" {
			if _, ok := next[id]; !ok {
				e = append(e, CatalogEvent{Kind: "removed", Model: id, Message: id + " disappeared from the catalog", Immediate: o.Qualification == "qualified-surplus"})
			}
		}
	}
	return e
}

func ScanCatalog(root string) (ScanResult, error) {
	old, err := LoadCatalog(root)
	if err != nil {
		return ScanResult{}, err
	}
	result := ScanResult{Catalog: old}
	approvedBefore := map[string]bool{}
	if state, stateErr := New(root).load(); stateErr == nil {
		for model := range state.Approvals {
			approvedBefore[model] = true
		}
	}
	// Keep the prior snapshot immutable while the two independent sources are
	// reconciled. In particular, Models.dev may contain an opencode-go/* ID that
	// is no longer present in the authenticated Go catalog; it must never
	// overwrite the last known-good accessible route while Go refresh is down.
	result.Catalog.Candidates = make(map[string]Candidate, len(old.Candidates))
	for id, candidate := range old.Candidates {
		result.Catalog.Candidates[id] = candidate
	}
	result.Catalog.Errors = nil
	now := time.Now()
	result.Catalog.Sources["models.dev"] = CatalogSource{Name: "models.dev", LastSuccess: old.LastGlobalSuccess, LastAttempt: now, Status: "error"}
	result.Catalog.Sources["opencode-go"] = CatalogSource{Name: "opencode-go", LastSuccess: old.LastGoSuccess, LastAttempt: now, Status: "error"}
	client := &http.Client{Timeout: 30 * time.Second}
	global, gerr := fetchGlobalCatalog(client)
	goModels, goerr := fetchGoCatalog()
	revoke := map[string]bool{}
	if gerr != nil {
		result.Catalog.Errors = append(result.Catalog.Errors, "models.dev: "+gerr.Error())
		s := result.Catalog.Sources["models.dev"]
		s.Error = gerr.Error()
		result.Catalog.Sources["models.dev"] = s
		result.PromotionBlocked = true
	} else {
		result.Events = append(result.Events, diffCatalog(old, global, "models.dev")...)
		for id, prior := range old.Candidates {
			if prior.Source != "models.dev" {
				continue
			}
			if _, ok := global[id]; ok {
				continue
			}
			if prior.Qualification == "qualified-surplus" || prior.Qualification == "rejected" || prior.Qualification == "revoked" {
				prior.Status = "removed"
				if prior.Qualification == "qualified-surplus" {
					prior.Qualification = "revoked"
					revoke[id] = true
					result.Events = append(result.Events, CatalogEvent{Kind: "automatic-revocation", Model: id, Message: id + " disappeared and was automatically revoked", Immediate: true})
				}
				result.Catalog.Candidates[id] = prior
			} else {
				delete(result.Catalog.Candidates, id)
			}
		}
		for id, c := range global {
			if prior, ok := old.Candidates[id]; ok {
				// The authenticated catalog remains authoritative for accessible
				// Go routes until its own refresh succeeds.
				if prior.Source == "opencode-go" {
					continue
				}
				c = preserveCandidateEvaluation(c, prior)
			}
			result.Catalog.Candidates[id] = c
		}
		result.Catalog.LastGlobalSuccess = now
		result.Catalog.Sources["models.dev"] = CatalogSource{Name: "models.dev", LastSuccess: now, LastAttempt: now, Status: "fresh"}
	}
	if goerr != nil {
		result.Catalog.Errors = append(result.Catalog.Errors, "opencode-go: "+goerr.Error())
		s := result.Catalog.Sources["opencode-go"]
		s.Error = goerr.Error()
		result.Catalog.Sources["opencode-go"] = s
		result.PromotionBlocked = true
	} else {
		result.Events = append(result.Events, diffCatalog(old, goModels, "opencode-go")...)
		for id, c := range goModels {
			if prior, ok := old.Candidates[id]; ok {
				c = preserveCandidateEvaluation(c, prior)
				if prior.Qualification == "qualified-surplus" && !c.Exceptional {
					c.Qualification = "revoked"
					revoke[id] = true
					result.Events = append(result.Events, CatalogEvent{Kind: "automatic-revocation", Model: id, Message: id + " no longer meets its routed deal/capability threshold", Immediate: true})
				}
			}
			result.Catalog.Candidates[id] = c
		}
		for id, prior := range old.Candidates {
			if prior.Source == "opencode-go" {
				if _, ok := goModels[id]; !ok {
					revoke[id] = true
					if prior.Qualification == "qualified-surplus" {
						prior.Qualification = "revoked"
						prior.Status = "removed"
						result.Catalog.Candidates[id] = prior
						result.Events = append(result.Events, CatalogEvent{Kind: "automatic-revocation", Model: id, Message: id + " disappeared and was automatically revoked", Immediate: true})
					} else if fallback, ok := global[id]; gerr == nil && ok {
						fallback.Qualification = prior.Qualification
						result.Catalog.Candidates[id] = fallback
						result.Events = append(result.Events, CatalogEvent{Kind: "automatic-revocation", Model: id, Message: id + " left the authenticated Go catalog; any route was revoked", Immediate: true})
					} else if prior.Qualification == "rejected" || prior.Qualification == "revoked" {
						prior.Status = "removed"
						result.Catalog.Candidates[id] = prior
						result.Events = append(result.Events, CatalogEvent{Kind: "automatic-revocation", Model: id, Message: id + " left the authenticated Go catalog; any route was revoked", Immediate: true})
					} else {
						delete(result.Catalog.Candidates, id)
						result.Events = append(result.Events, CatalogEvent{Kind: "automatic-revocation", Model: id, Message: id + " left the authenticated Go catalog; any route was revoked", Immediate: true})
					}
				}
			}
		}
		result.Catalog.LastGoSuccess = now
		result.Catalog.Sources["opencode-go"] = CatalogSource{Name: "opencode-go", LastSuccess: now, LastAttempt: now, Status: "fresh"}
	}
	result.Catalog.Version = CatalogSchemaVersion
	result.Catalog.UpdatedAt = now
	for _, event := range result.Events {
		if !event.Immediate {
			result.Catalog.PendingDigest = append(result.Catalog.PendingDigest, event)
		}
	}
	if len(result.Catalog.PendingDigest) > 500 {
		result.Catalog.PendingDigest = result.Catalog.PendingDigest[len(result.Catalog.PendingDigest)-500:]
	}
	for index := range result.Events {
		event := &result.Events[index]
		event.ObservedAt = now
		candidate := result.Catalog.Candidates[event.Model]
		event.Immediate = approvedBefore[event.Model] && (event.Kind == "automatic-revocation" || event.Kind == "capability-loss" || event.Kind == "repriced" && !candidate.EvaluationEligible)
	}
	result.Catalog.EventHistory = append(result.Catalog.EventHistory, result.Events...)
	if len(result.Catalog.EventHistory) > 2000 {
		result.Catalog.EventHistory = result.Catalog.EventHistory[len(result.Catalog.EventHistory)-2000:]
	}
	if err := os.MkdirAll(filepath.Dir(CatalogPath(root)), 0700); err != nil {
		return result, err
	}
	if err := atomicfile.WriteJSONWithPerm(CatalogPath(root), &result.Catalog, 0600); err != nil {
		return result, err
	}
	for model := range revoke {
		if err := New(root).Revoke(model); err != nil {
			result.Catalog.Errors = append(result.Catalog.Errors, "revoking "+model+": "+err.Error())
		}
	}
	sort.Slice(result.Events, func(i, j int) bool { return result.Events[i].Model < result.Events[j].Model })
	return result, nil
}

func (b *Broker) Catalog() (Catalog, error) { return LoadCatalog(b.TownRoot) }

func (b *Broker) RejectCandidate(model, reason string) error {
	c, err := LoadCatalog(b.TownRoot)
	if err != nil {
		return err
	}
	candidate, ok := c.Candidates[model]
	if !ok {
		return fmt.Errorf("model %s is not in the catalog", model)
	}
	candidate.Qualification = "rejected"
	c.Candidates[model] = candidate
	c.PendingDigest = append(c.PendingDigest, CatalogEvent{Kind: "rejected", Model: model, Message: model + " rejected: " + reason})
	return atomicfile.WriteJSONWithPerm(CatalogPath(b.TownRoot), &c, 0600)
}

// MarkCandidateRevoked mirrors broker revocation into catalog output so a
// blocked model cannot continue to appear qualified for routing.
func (b *Broker) MarkCandidateRevoked(model, reason string) error {
	c, err := LoadCatalog(b.TownRoot)
	if err != nil {
		return err
	}
	candidate, ok := c.Candidates[model]
	if !ok {
		return nil
	}
	candidate.Qualification = "revoked"
	c.Candidates[model] = candidate
	c.PendingDigest = append(c.PendingDigest, CatalogEvent{Kind: "automatic-revocation", Model: model, Message: model + " revoked: " + reason, Immediate: true})
	return atomicfile.WriteJSONWithPerm(CatalogPath(b.TownRoot), &c, 0600)
}

func TakeDigest(root string) ([]CatalogEvent, error) {
	c, err := LoadCatalog(root)
	if err != nil {
		return nil, err
	}
	events := append([]CatalogEvent(nil), c.PendingDigest...)
	c.PendingDigest = nil
	if err := atomicfile.WriteJSONWithPerm(CatalogPath(root), &c, 0600); err != nil {
		return nil, err
	}
	return events, nil
}
