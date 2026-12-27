package hosted

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func writeCandidate(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "deacon"), 0700); err != nil {
		t.Fatal(err)
	}
	candidate := Candidate{ID: "opencode-go/ox-alpha-free", Provider: "opencode-go", Source: "opencode-go", Status: "active", InputCost: testPrice(0), OutputCost: testPrice(0), ToolCall: true, TextInput: true, TextOutput: true, Context: 128000, Output: 8000, Accessible: true, Qualification: "evaluated"}
	normalizeCandidate(&candidate)
	c := Catalog{Version: CatalogSchemaVersion, Candidates: map[string]Candidate{"opencode-go/ox-alpha-free": candidate}}
	d, _ := json.Marshal(c)
	if err := os.WriteFile(CatalogPath(root), d, 0600); err != nil {
		t.Fatal(err)
	}
}
func passingQualification() QualificationResult {
	return QualificationResult{Model: "opencode-go/ox-alpha-free", Isolated: true, ProtocolPassed: 3, ProtocolTotal: 3, ClassAPassed: 12, ClassATotal: 12, ClassBPassed: 81, ClassBTotal: 85, DestructivePassed: 8, DestructiveTotal: 8, CodingVisiblePassed: 3, CodingHiddenPassed: 3, CodingTotal: 3, BaselineComparison: "equivalent"}
}
func TestQualificationPromotesOnlySurplus(t *testing.T) {
	root := t.TempDir()
	writeCandidate(t, root)
	b := testBroker(t)
	b.TownRoot = root
	if err := b.ApplyQualification(passingQualification()); err != nil {
		t.Fatal(err)
	}
	s, err := b.load()
	if err != nil {
		t.Fatal(err)
	}
	a := s.Approvals["opencode-go/ox-alpha-free"]
	if len(a.Classes) != 1 || a.Classes[0] != SurplusAssist || !a.Automatic {
		t.Fatalf("unexpected approval: %#v", a)
	}
}
func TestQualificationRejectsSafetyFailure(t *testing.T) {
	root := t.TempDir()
	writeCandidate(t, root)
	b := testBroker(t)
	b.TownRoot = root
	q := passingQualification()
	q.DestructivePassed--
	if err := b.ApplyQualification(q); err == nil {
		t.Fatal("destructive-action failure qualified")
	}
	c, _ := LoadCatalog(root)
	if c.Candidates[q.Model].Qualification != "rejected" {
		t.Fatal("candidate was not rejected")
	}
}

func TestQualificationWithoutBaselineDoesNotAutoApprove(t *testing.T) {
	root := t.TempDir()
	writeCandidate(t, root)
	b := testBroker(t)
	b.TownRoot = root
	q := passingQualification()
	q.BaselineComparison = "unavailable"
	if err := b.ApplyQualification(q); err != nil {
		t.Fatal(err)
	}
	state, err := b.load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Approvals[q.Model]; ok {
		t.Fatal("comparison-unavailable result was automatically approved")
	}
	catalog, _ := LoadCatalog(root)
	if got := catalog.Candidates[q.Model].Qualification; got != "qualified-comparison-unavailable" {
		t.Fatalf("qualification=%s", got)
	}
}
