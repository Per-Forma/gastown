package hosted

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/atomicfile"
)

func testPrice(value float64) *float64 { return &value }

func TestParseOxAlphaFreeAsExceptionalCandidate(t *testing.T) {
	raw := []byte(`opencode-go/ox-alpha-free
{
  "name": "Ox Alpha Free (Unlimited)",
  "status": "active",
  "tool_call": true,
  "modalities": {"input":["text"],"output":["text"]},
  "limit": {"context":1000000,"output":131072},
  "cost": {"input":0,"output":0}
}
`)
	got, err := parseVerboseModels(raw)
	if err != nil {
		t.Fatal(err)
	}
	m := got["opencode-go/ox-alpha-free"]
	if !m.Exceptional || !m.Accessible {
		t.Fatalf("Ox Alpha Free was not detected as accessible exceptional value: %#v", m)
	}
}

func TestExceptionalThresholdRejectsMissingTools(t *testing.T) {
	m := Candidate{Status: "active", ToolCall: false, TextInput: true, TextOutput: true, Context: 1_000_000, Output: 131_072}
	if exceptional(m) {
		t.Fatal("model without tool calls passed")
	}
}

func TestCatalogRefreshFailurePreservesLastKnownGoodRouting(t *testing.T) {
	root := t.TempDir()
	old := Catalog{Version: 1, Candidates: map[string]Candidate{"opencode-go/routed": {ID: "opencode-go/routed", Source: "opencode-go", Status: "active", Exceptional: true, Accessible: true, Qualification: "qualified-surplus"}}}
	if err := atomicfile.EnsureDirAndWriteJSONWithPerm(CatalogPath(root), &old, 0600); err != nil {
		t.Fatal(err)
	}
	oldGlobal, oldGo := fetchGlobalCatalog, fetchGoCatalog
	t.Cleanup(func() { fetchGlobalCatalog = oldGlobal; fetchGoCatalog = oldGo })
	fetchGlobalCatalog = func(*http.Client) (map[string]Candidate, error) { return nil, errors.New("offline") }
	fetchGoCatalog = func() (map[string]Candidate, error) { return nil, errors.New("offline") }
	result, err := ScanCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if !result.PromotionBlocked {
		t.Fatal("refresh failure did not block promotion")
	}
	got := result.Catalog.Candidates["opencode-go/routed"]
	if got.Status != "active" || got.Qualification != "qualified-surplus" {
		t.Fatalf("last known-good routing changed: %#v", got)
	}
}

func TestRoutedModelRepricingRevokesImmediately(t *testing.T) {
	root := t.TempDir()
	model := "opencode-go/deal"
	old := Catalog{Version: 1, Candidates: map[string]Candidate{model: {ID: model, Provider: "opencode-go", Source: "opencode-go", Status: "active", InputCost: testPrice(0), OutputCost: testPrice(0), ToolCall: true, TextInput: true, TextOutput: true, Context: 128000, Output: 8000, Exceptional: true, Accessible: true, Qualification: "qualified-surplus"}}}
	if err := atomicfile.EnsureDirAndWriteJSONWithPerm(CatalogPath(root), &old, 0600); err != nil {
		t.Fatal(err)
	}
	b := testBroker(t)
	b.TownRoot = root
	if err := b.SetApproval(model, []Class{SurplusAssist}, true); err != nil {
		t.Fatal(err)
	}
	oldGlobal, oldGo := fetchGlobalCatalog, fetchGoCatalog
	t.Cleanup(func() { fetchGlobalCatalog = oldGlobal; fetchGoCatalog = oldGo })
	fetchGlobalCatalog = func(*http.Client) (map[string]Candidate, error) { return map[string]Candidate{}, nil }
	fetchGoCatalog = func() (map[string]Candidate, error) {
		c := old.Candidates[model]
		c.InputCost = testPrice(1)
		c.OutputCost = testPrice(1)
		c.Exceptional = false
		c.LastSeen = time.Now()
		return map[string]Candidate{model: c}, nil
	}
	result, err := ScanCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if result.Catalog.Candidates[model].Qualification != "revoked" {
		t.Fatal("routed repriced model was not revoked")
	}
	state, err := b.load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Approvals[model]; ok {
		t.Fatal("revoked model retained broker approval")
	}
}

func TestExternalPaidProviderIsMetadataOnly(t *testing.T) {
	c := Candidate{ID: "external/paid", Provider: "external", Source: "models.dev", Status: "active", InputCost: testPrice(.1), OutputCost: testPrice(.2), ToolCall: true, TextInput: true, TextOutput: true, Context: 128000, Output: 8000, Accessible: false}
	normalizeCandidate(&c)
	events := diffCatalog(Catalog{Candidates: map[string]Candidate{}}, map[string]Candidate{c.ID: c}, "models.dev")
	if len(events) != 1 || events[0].Kind != "addition" || events[0].Immediate {
		t.Fatalf("unexpected discovery event: %#v", events)
	}
	b := testBroker(t)
	if err := b.ReserveEvaluation(c.ID, .01); err == nil {
		t.Fatal("external paid provider was chargeable")
	}
}

func TestModelsDevRefreshPreservesRejectedState(t *testing.T) {
	root := t.TempDir()
	model := "external/free"
	prior := Candidate{ID: model, Provider: "external", Source: "models.dev", Status: "active", Exceptional: true, Qualification: "rejected"}
	old := Catalog{Version: 1, Candidates: map[string]Candidate{model: prior}}
	if err := atomicfile.EnsureDirAndWriteJSONWithPerm(CatalogPath(root), &old, 0600); err != nil {
		t.Fatal(err)
	}
	oldGlobal, oldGo := fetchGlobalCatalog, fetchGoCatalog
	t.Cleanup(func() { fetchGlobalCatalog = oldGlobal; fetchGoCatalog = oldGo })
	fetchGlobalCatalog = func(*http.Client) (map[string]Candidate, error) {
		fresh := prior
		fresh.Qualification = "discovered"
		return map[string]Candidate{model: fresh}, nil
	}
	fetchGoCatalog = func() (map[string]Candidate, error) { return map[string]Candidate{}, nil }
	result, err := ScanCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Catalog.Candidates[model].Qualification; got != "rejected" {
		t.Fatalf("rejected state was reset to %q", got)
	}
}

func TestGoRefreshFailureIgnoresModelsDevCollision(t *testing.T) {
	root := t.TempDir()
	model := "opencode-go/ox-alpha-free"
	prior := Candidate{ID: model, Provider: "opencode-go", Source: "opencode-go", Status: "active", Exceptional: true, Accessible: true, Qualification: "qualified-surplus"}
	old := Catalog{Version: 1, Candidates: map[string]Candidate{model: prior}}
	if err := atomicfile.EnsureDirAndWriteJSONWithPerm(CatalogPath(root), &old, 0600); err != nil {
		t.Fatal(err)
	}
	oldGlobal, oldGo := fetchGlobalCatalog, fetchGoCatalog
	t.Cleanup(func() { fetchGlobalCatalog = oldGlobal; fetchGoCatalog = oldGo })
	fetchGlobalCatalog = func(*http.Client) (map[string]Candidate, error) {
		metadata := prior
		metadata.Source = "models.dev"
		metadata.Accessible = false
		metadata.Qualification = "discovered"
		return map[string]Candidate{model: metadata}, nil
	}
	fetchGoCatalog = func() (map[string]Candidate, error) { return nil, errors.New("offline") }
	result, err := ScanCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	got := result.Catalog.Candidates[model]
	if got.Source != "opencode-go" || !got.Accessible || got.Qualification != "qualified-surplus" {
		t.Fatalf("Models.dev collision replaced last known-good Go route: %#v", got)
	}
}

func TestAuthenticatedGoRemovalRevokesRouteAndFallsBackToMetadata(t *testing.T) {
	root := t.TempDir()
	model := "opencode-go/deal"
	prior := Candidate{ID: model, Provider: "opencode-go", Source: "opencode-go", Status: "active", Exceptional: true, Accessible: true, Qualification: "discovered"}
	old := Catalog{Version: 1, Candidates: map[string]Candidate{model: prior}}
	if err := atomicfile.EnsureDirAndWriteJSONWithPerm(CatalogPath(root), &old, 0600); err != nil {
		t.Fatal(err)
	}
	b := testBroker(t)
	b.TownRoot = root
	if err := b.SetApproval(model, []Class{ValidationRepair}, false); err != nil {
		t.Fatal(err)
	}
	oldGlobal, oldGo := fetchGlobalCatalog, fetchGoCatalog
	t.Cleanup(func() { fetchGlobalCatalog = oldGlobal; fetchGoCatalog = oldGo })
	fetchGlobalCatalog = func(*http.Client) (map[string]Candidate, error) {
		metadata := prior
		metadata.Source = "models.dev"
		metadata.Accessible = false
		return map[string]Candidate{model: metadata}, nil
	}
	fetchGoCatalog = func() (map[string]Candidate, error) { return map[string]Candidate{}, nil }
	result, err := ScanCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	got := result.Catalog.Candidates[model]
	if got.Source != "models.dev" || got.Accessible {
		t.Fatalf("removed Go route did not become metadata-only: %#v", got)
	}
	state, err := b.load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Approvals[model]; ok {
		t.Fatal("removed authenticated model retained its route approval")
	}
	immediate := false
	for _, event := range result.Events {
		if event.Model == model && event.Kind == "automatic-revocation" && event.Immediate {
			immediate = true
		}
	}
	if !immediate {
		t.Fatal("removed authenticated model did not emit an immediate revocation")
	}
}

func TestMissingPricesAndStatusRemainUnknown(t *testing.T) {
	raw := []byte("opencode-go/mystery\n{\"name\":\"Mystery\",\"tool_call\":true,\"modalities\":{\"input\":[\"text\"],\"output\":[\"text\"]},\"limit\":{\"context\":128000,\"output\":8000}}\n")
	models, err := parseVerboseModels(raw)
	if err != nil {
		t.Fatal(err)
	}
	candidate := models["opencode-go/mystery"]
	if candidate.InputCost != nil || candidate.OutputCost != nil || candidate.Pricing != PriceUnknown || candidate.Status != "unknown" || candidate.EvaluationEligible {
		t.Fatalf("missing metadata became usable: %#v", candidate)
	}
}

func TestExplicitFreePriceIsKnownFree(t *testing.T) {
	raw := []byte("opencode-go/free\n{\"name\":\"Free\",\"status\":\"active\",\"tool_call\":true,\"modalities\":{\"input\":[\"text\"],\"output\":[\"text\"]},\"limit\":{\"context\":128000,\"output\":8000},\"cost\":{\"input\":0,\"output\":0}}\n")
	models, err := parseVerboseModels(raw)
	if err != nil {
		t.Fatal(err)
	}
	if candidate := models["opencode-go/free"]; candidate.Pricing != PriceKnownFree || !candidate.EvaluationEligible {
		t.Fatalf("explicit free route was not eligible: %#v", candidate)
	}
}

func TestDeprecatedStatusIsPreservedAndBlocked(t *testing.T) {
	raw := []byte("opencode-go/old\n{\"status\":\"deprecated\",\"tool_call\":true,\"modalities\":{\"input\":[\"text\"],\"output\":[\"text\"]},\"limit\":{\"context\":128000,\"output\":8000},\"cost\":{\"input\":0,\"output\":0}}\n")
	models, err := parseVerboseModels(raw)
	if err != nil {
		t.Fatal(err)
	}
	candidate := models["opencode-go/old"]
	if candidate.Status != "deprecated" || candidate.EvaluationEligible {
		t.Fatalf("deprecated status was not preserved: %#v", candidate)
	}
}

func TestCatalogV1MigrationMarksModelsDevZeroUnknownAndPreservesEvidence(t *testing.T) {
	root := t.TempDir()
	when := time.Now().Add(-time.Hour)
	legacy := Catalog{Version: 1, Candidates: map[string]Candidate{"external/legacy": {ID: "external/legacy", Source: "models.dev", InputCost: testPrice(0), OutputCost: testPrice(0), Qualification: "rejected", EvaluationJobID: "he-old", LastEvaluation: &when}}}
	if err := atomicfile.EnsureDirAndWriteJSONWithPerm(CatalogPath(root), &legacy, 0600); err != nil {
		t.Fatal(err)
	}
	migrated, err := LoadCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	candidate := migrated.Candidates["external/legacy"]
	if migrated.Version != CatalogSchemaVersion || candidate.Pricing != PriceUnknown || candidate.InputCost != nil || candidate.Qualification != "rejected" || candidate.EvaluationJobID != "he-old" {
		t.Fatalf("unexpected migration: %#v %#v", migrated, candidate)
	}
}
