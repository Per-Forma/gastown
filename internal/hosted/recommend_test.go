package hosted

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/atomicfile"
)

func advisorCandidate(id string) Candidate {
	c := Candidate{ID: id, Provider: "opencode-go", Source: "opencode-go", Status: "active", InputCost: testPrice(0), OutputCost: testPrice(0), Context: 128000, Output: 8000, ToolCall: true, TextInput: true, TextOutput: true, Accessible: true, Qualification: "discovered"}
	normalizeCandidate(&c)
	return c
}

func advisorBroker(t *testing.T, candidates map[string]Candidate) *Broker {
	t.Helper()
	root := t.TempDir()
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	catalog := Catalog{Version: 2, UpdatedAt: now, LastGoSuccess: now, LastGlobalSuccess: now, Candidates: candidates}
	if err := atomicfile.EnsureDirAndWriteJSONWithPerm(CatalogPath(root), &catalog, 0600); err != nil {
		t.Fatal(err)
	}
	b := New(root)
	b.Now = func() time.Time { return now }
	b.CostReader = func(time.Time) (float64, error) { return 0, nil }
	b.ModelCostReader = func(string, time.Time) (float64, error) { return 0, nil }
	return b
}

func TestRecommendKeepsLocalWithoutQualifyingIncident(t *testing.T) {
	c := advisorCandidate("opencode-go/qwen3.7-max")
	c.Qualification = "qualified-surplus"
	b := advisorBroker(t, map[string]Candidate{c.ID: c})
	if err := b.SetApproval(c.ID, []Class{SurplusAssist}, true); err != nil {
		t.Fatal(err)
	}
	report, err := b.Recommend(SurplusAssist, 5)
	if err != nil {
		t.Fatal(err)
	}
	if report.TownAction != "keep-local" || len(report.Candidates) == 0 || report.Candidates[0].Disposition != "ready" {
		t.Fatalf("unexpected report: %#v", report)
	}
}

func TestRecommendUsesReadyRouteOnlyForBrokerIncident(t *testing.T) {
	c := advisorCandidate("opencode-go/qwen3.7-max")
	c.Qualification = "qualified-surplus"
	b := advisorBroker(t, map[string]Candidate{c.ID: c})
	if err := b.SetApproval(c.ID, []Class{SurplusAssist}, true); err != nil {
		t.Fatal(err)
	}
	now := b.Now()
	useful := true
	if err := b.withState(true, func(s *State) error {
		s.Leases = append(s.Leases, Lease{Request: Request{IncidentID: "inc-supervised", Class: SurplusAssist, Model: c.ID}, Status: "reserved", CreatedAt: now, ExpiresAt: now.Add(time.Minute), Useful: &useful})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	report, err := b.Recommend(SurplusAssist, 5)
	if err != nil {
		t.Fatal(err)
	}
	if report.TownAction != "use-approved-route" || !report.QualifyingIncident {
		t.Fatalf("unexpected report: %#v", report)
	}
}

func TestRecommendEvaluationCandidateAndDeterministicTie(t *testing.T) {
	a := advisorCandidate("opencode-go/a")
	z := advisorCandidate("opencode-go/z")
	b := advisorBroker(t, map[string]Candidate{z.ID: z, a.ID: a})
	if err := b.withState(true, func(s *State) error { s.Approvals = map[string]Approval{}; return nil }); err != nil {
		t.Fatal(err)
	}
	report, err := b.Recommend(SurplusAssist, 5)
	if err != nil {
		t.Fatal(err)
	}
	if report.TownAction != "evaluate-candidate" || report.Candidates[0].Model != a.ID {
		t.Fatalf("unexpected deterministic shortlist: %#v", report.Candidates)
	}
	if !contains(report.Candidates[0].ReasonCodes, "evaluation-required") {
		t.Fatalf("missing stable evaluation reason: %#v", report.Candidates[0])
	}
}

func TestRecommendBlocksRevokedQualificationAndLabelsModelCircuit(t *testing.T) {
	revoked := advisorCandidate("opencode-go/revoked")
	revoked.Qualification = "revoked"
	circuited := advisorCandidate("opencode-go/circuited")
	b := advisorBroker(t, map[string]Candidate{revoked.ID: revoked, circuited.ID: circuited})
	if err := b.withState(true, func(s *State) error {
		s.Approvals = map[string]Approval{}
		s.ModelCircuits[circuited.ID] = Circuit{Until: b.Now().Add(time.Hour), Reason: "quota rejected"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	report, err := b.Recommend(SurplusAssist, 5)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]CandidateRecommendation{}
	for _, item := range report.Candidates {
		got[item.Model] = item
	}
	if got[revoked.ID].Disposition != "blocked" || !contains(got[revoked.ID].ReasonCodes, "qualification-revoked") {
		t.Fatalf("revoked candidate was not blocked: %#v", got[revoked.ID])
	}
	if got[circuited.ID].Disposition != "blocked" || !contains(got[circuited.ID].ReasonCodes, "model-circuit-open") {
		t.Fatalf("model circuit was not identified: %#v", got[circuited.ID])
	}
}

func TestRecommendExplainsMissingBaseline(t *testing.T) {
	candidate := advisorCandidate("opencode-go/comparison-pending")
	candidate.Qualification = "qualified-comparison-unavailable"
	b := advisorBroker(t, map[string]Candidate{candidate.ID: candidate})
	report, err := b.Recommend(SurplusAssist, 5)
	if err != nil {
		t.Fatal(err)
	}
	item := report.Candidates[0]
	if item.Disposition != "evaluate" || !contains(item.ReasonCodes, "baseline-comparison-unavailable") {
		t.Fatalf("missing baseline next action not explained: %#v", item)
	}
}

func TestRecommendRepairsStaleCatalog(t *testing.T) {
	c := advisorCandidate("opencode-go/a")
	b := advisorBroker(t, map[string]Candidate{c.ID: c})
	catalog, _ := LoadCatalog(b.TownRoot)
	catalog.LastGoSuccess = b.Now().Add(-13 * time.Hour)
	catalog.LastGlobalSuccess = catalog.LastGoSuccess
	if err := atomicfile.WriteJSONWithPerm(CatalogPath(b.TownRoot), &catalog, 0600); err != nil {
		t.Fatal(err)
	}
	report, err := b.Recommend(SurplusAssist, 5)
	if err != nil {
		t.Fatal(err)
	}
	if report.TownAction != "repair-monitor" {
		t.Fatalf("action=%s", report.TownAction)
	}
}

func TestRecommendShowsMetadataUnknownPriceAndInferiorAsNonUsable(t *testing.T) {
	metadata := advisorCandidate("external/meta")
	metadata.Provider = "external"
	metadata.Source = "models.dev"
	metadata.Accessible = false
	normalizeCandidate(&metadata)
	unknown := advisorCandidate("opencode-go/unknown")
	unknown.InputCost = nil
	normalizeCandidate(&unknown)
	inferior := advisorCandidate("opencode-go/inferior")
	inferior.BaselineComparison = "inferior"
	b := advisorBroker(t, map[string]Candidate{metadata.ID: metadata, unknown.ID: unknown, inferior.ID: inferior})
	if err := b.withState(true, func(s *State) error { s.Approvals = map[string]Approval{}; return nil }); err != nil {
		t.Fatal(err)
	}
	report, err := b.Recommend(SurplusAssist, 10)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, item := range report.Candidates {
		got[item.Model] = item.Disposition
	}
	if got[metadata.ID] != "metadata-only" || got[unknown.ID] != "blocked" || got[inferior.ID] != "blocked" {
		t.Fatalf("unexpected dispositions: %#v", got)
	}
}

func TestHostedAdvisorEndToEndFixturePipeline(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	candidate := advisorCandidate("opencode-go/qwen3.7-max")
	candidate.LastSeen = now
	candidate.MetadataUpdatedAt = now
	oldGlobal, oldGo := fetchGlobalCatalog, fetchGoCatalog
	t.Cleanup(func() { fetchGlobalCatalog = oldGlobal; fetchGoCatalog = oldGo })
	fetchGlobalCatalog = func(*http.Client) (map[string]Candidate, error) {
		metadata := candidate
		metadata.Source = "models.dev"
		metadata.Accessible = false
		normalizeCandidate(&metadata)
		return map[string]Candidate{metadata.ID: metadata}, nil
	}
	fetchGoCatalog = func() (map[string]Candidate, error) { return map[string]Candidate{candidate.ID: candidate}, nil }
	if _, err := ScanCatalog(root); err != nil {
		t.Fatal(err)
	}
	b := New(root)
	b.Now = func() time.Time { return now }
	b.TownUp = func() bool { return true }
	b.CostReader = func(time.Time) (float64, error) { return 0, nil }
	b.ModelCostReader = func(string, time.Time) (float64, error) { return 0, nil }
	queued, err := b.EnqueueDueEvaluations()
	if err != nil {
		t.Fatal(err)
	}
	if len(queued.Queued) != 1 {
		t.Fatalf("queued=%d", len(queued.Queued))
	}
	job, err := b.ClaimNextEvaluation()
	if err != nil {
		t.Fatal(err)
	}
	evidence := filepath.Join(job.ArtifactPath, "evidence.json")
	if err := os.WriteFile(evidence, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(evidence)
	sum := sha256.Sum256(data)
	result := passingQualification()
	result.SchemaVersion = 2
	result.JobID = job.ID
	result.Model = job.Model
	result.CatalogFingerprint = job.CatalogFingerprint
	result.EvaluatedAt = now
	result.EvidencePath = job.ArtifactPath
	result.ArtifactHashes = map[string]string{"evidence.json": hex.EncodeToString(sum[:])}
	result.SessionModels = []string{job.Model}
	result.ValidatorHashes = map[string]string{"validator": "abc"}
	result.TestRevision = "revision"
	result.TestRevisions = map[string]string{"gt-model-eval": "revision"}
	result.TestedUseCases = []string{"protocol", "patrol", "coding"}
	result.Suites = []SuiteResult{{Name: "protocol", Scope: "protocol", Passed: 3, Total: 3}}
	if err := b.FinishEvaluation(job.ID, result, 0, []string{"session-1"}); err != nil {
		t.Fatal(err)
	}
	report, err := b.Recommend(SurplusAssist, 5)
	if err != nil {
		t.Fatal(err)
	}
	if report.TownAction != "keep-local" || report.Candidates[0].Disposition != "ready" {
		t.Fatalf("unexpected post-qualification report: %#v", report)
	}
	first, err := ShouldNotifyDigest(root, report.Fingerprint, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ShouldNotifyDigest(root, report.Fingerprint, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !first || second {
		t.Fatalf("digest dedupe first=%t second=%t", first, second)
	}
}
