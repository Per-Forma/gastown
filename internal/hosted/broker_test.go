package hosted

import (
	"sync"
	"testing"
	"time"
)

func testRequest(fp string) Request {
	return Request{IncidentID: "inc-1", Fingerprint: fp, Class: ValidationRepair, LocalAttempts: 1, LocalEvidence: "local repair failed reproducibly", Dossier: "branch-caused test failure", SuccessCheck: "test passes", Verifier: "refinery validation", Model: "opencode-go/qwen3.7-max", EstimatedCost: .25, Owner: "test-owner"}
}

func testBroker(t *testing.T) *Broker {
	t.Helper()
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	b := New(t.TempDir())
	b.Now = func() time.Time { return now }
	b.CostReader = func(time.Time) (float64, error) { return 0, nil }
	b.ModelCostReader = func(_ string, since time.Time) (float64, error) { return b.CostReader(since) }
	return b
}

func TestAcquireDuplicateFingerprintOnlyOnce(t *testing.T) {
	b := testBroker(t)
	if _, err := b.Acquire(testRequest("same")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Acquire(testRequest("same")); err == nil {
		t.Fatal("duplicate fingerprint acquired a second lease")
	}
}

func TestConcurrentAcquireDoesNotOversubscribe(t *testing.T) {
	b := testBroker(t)
	var wg sync.WaitGroup
	wg.Add(2)
	results := make(chan error, 2)
	for _, fp := range []string{"a", "b"} {
		go func() { defer wg.Done(); _, err := b.Acquire(testRequest(fp)); results <- err }()
	}
	wg.Wait()
	close(results)
	ok := 0
	for err := range results {
		if err == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("successful concurrent leases = %d, want 1", ok)
	}
}

func TestLeaseIsOwnerOnlyAndOneUse(t *testing.T) {
	b := testBroker(t)
	l, err := b.Acquire(testRequest("owner"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Consume(l.ID, "intruder"); err == nil {
		t.Fatal("wrong owner consumed lease")
	}
	if _, err := b.Consume(l.ID, "test-owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Consume(l.ID, "test-owner"); err == nil {
		t.Fatal("lease consumed twice")
	}
}

func TestManualSpendReducesAvailableBudget(t *testing.T) {
	b := testBroker(t)
	b.CostReader = func(time.Time) (float64, error) { return 5.9, nil }
	r := testRequest("budget")
	r.EstimatedCost = .2
	if _, err := b.Acquire(r); err == nil {
		t.Fatal("lease exceeded normal five-hour envelope")
	}
}

func TestThreeNonUsefulOutcomesOpenClassCircuit(t *testing.T) {
	b := testBroker(t)
	for i, fp := range []string{"one", "two", "three"} {
		r := testRequest(fp)
		r.Priority = "P0"
		l, err := b.Acquire(r)
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if _, err := b.Consume(l.ID, "test-owner"); err != nil {
			t.Fatal(err)
		}
		if err := b.Complete(l.ID, "test-owner", "validation still fails", false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Acquire(testRequest("four")); err == nil {
		t.Fatal("class circuit did not open")
	}
}

func TestQuotaReleaseOpensProviderCircuitUntilReset(t *testing.T) {
	b := testBroker(t)
	r := testRequest("quota")
	r.Priority = "P0"
	l, err := b.Acquire(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Consume(l.ID, "test-owner"); err != nil {
		t.Fatal(err)
	}
	if err := b.Release(l.ID, "test-owner", "quota exhausted; resets in 2h"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Acquire(testRequest("after-quota")); err == nil {
		t.Fatal("provider circuit did not block a new lease")
	}
	if err := b.SetApproval("opencode-go/qwen3.8-flash", []Class{ValidationRepair}, false); err != nil {
		t.Fatal(err)
	}
	other := testRequest("other-model-after-quota")
	other.Model = "opencode-go/qwen3.8-flash"
	other.Priority = "P0"
	if _, err := b.Acquire(other); err != nil {
		t.Fatalf("one model's quota circuit blocked an independent model: %v", err)
	}
}

func TestHostedSelfHandoffDenied(t *testing.T) {
	t.Setenv("GT_HOSTED_LEASE_ID", "hl-parent")
	b := testBroker(t)
	if _, err := b.Acquire(testRequest("child")); err == nil {
		t.Fatal("hosted process acquired a child lease")
	}
}

func TestIdleSurplusRequestDenied(t *testing.T) {
	b := testBroker(t)
	if err := b.SetApproval("opencode-go/ox-alpha-free", []Class{SurplusAssist}, true); err != nil {
		t.Fatal(err)
	}
	r := testRequest("idle")
	r.Class = SurplusAssist
	r.Model = "opencode-go/ox-alpha-free"
	r.EstimatedCost = 0
	if _, err := b.Acquire(r); err == nil {
		t.Fatal("idle surplus request acquired a lease")
	}
}

func TestEvaluationBudgetAndProviderBoundary(t *testing.T) {
	b := testBroker(t)
	if err := b.ReserveEvaluation("opencode-go/qwen3.7-max", .30); err != nil {
		t.Fatal(err)
	}
	if err := b.ReserveEvaluation("opencode-go/qwen3.7-max", .21); err == nil {
		t.Fatal("weekly evaluation budget was exceeded")
	}
	if err := b.ReserveEvaluation("external/paid", .01); err == nil {
		t.Fatal("paid external evaluation was allowed")
	}
	if err := b.ReserveEvaluation("external/free", 0); err == nil {
		t.Fatal("unavailable external free model was automatically evaluated")
	}
}

func TestAbandonedReservationExpiresAndReturnsLocal(t *testing.T) {
	b := testBroker(t)
	now := b.Now()
	l, err := b.Acquire(testRequest("timeout"))
	if err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return now.Add(16 * time.Minute) }
	status, err := b.GetStatus()
	if err != nil {
		t.Fatal(err)
	}
	if status.Spend.Reservations != 0 {
		t.Fatal("expired reservation still counted")
	}
	found := false
	for _, item := range status.State.Leases {
		if item.ID == l.ID {
			found = true
			if item.Status != "expired" {
				t.Fatalf("lease status=%s", item.Status)
			}
		}
	}
	if !found {
		t.Fatal("expired lease outcome missing")
	}
}

func TestDiversitySelectsDifferentFamilyAndPinsCodexLaunch(t *testing.T) {
	b := testBroker(t)
	if err := b.SetRouteApproval("openai/gpt-5.6-sol", "codex-recovery", "codex", "openai", 0, 20, []Class{DiversityAssist}, false); err != nil {
		t.Fatal(err)
	}
	r := testRequest("diverse")
	r.Class = DiversityAssist
	r.Model = ""
	r.ActiveWork = true
	r.ElapsedMinutes = 60
	r.LocalAttempts = 2
	r.SelectionIntent = "diversity"
	r.SourceFamily = "qwen"
	l, err := b.Acquire(r)
	if err != nil {
		t.Fatal(err)
	}
	if l.Agent != "codex-recovery" || l.Runtime != "codex" || l.Provider+"/"+l.Model != "openai/gpt-5.6-sol" {
		t.Fatalf("unexpected route: %#v", l)
	}
	if _, err := b.Consume(l.ID, "test-owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ClaimLaunch(l.ID, "test-owner", "codex-recovery", "openai/wrong", "polecat", "rig/polecats/test"); err == nil {
		t.Fatal("forged model was accepted")
	}
	if _, err := b.ClaimLaunch(l.ID, "test-owner", "codex-recovery", "openai/gpt-5.6-sol", "polecat", "rig/polecats/test"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ClaimLaunch(l.ID, "test-owner", "codex-recovery", "openai/gpt-5.6-sol", "polecat", "rig/polecats/test"); err == nil {
		t.Fatal("one launch lease was reused")
	}
}

func TestRequestedGoRouteFallsBackToSubscriptionWhenGoHasNoHeadroom(t *testing.T) {
	b := testBroker(t)
	b.CostReader = func(time.Time) (float64, error) { return 30, nil }
	if err := b.SetRouteApproval("anthropic/opus", "claude", "claude", "anthropic", 0, 20, []Class{InfrastructureTriage}, false); err != nil {
		t.Fatal(err)
	}
	r := testRequest("go-cap-fallback")
	r.Class = InfrastructureTriage
	r.LocalAttempts = 2
	r.Model = "opencode-go/qwen3.7-max"
	r.Priority = "P0"
	l, err := b.Acquire(r)
	if err != nil {
		t.Fatal(err)
	}
	if l.Agent != "claude" || l.Runtime != "claude" || l.Provider+"/"+l.Model != "anthropic/opus" {
		t.Fatalf("Go exhaustion did not select the approved subscription fallback: %#v", l)
	}
}

func TestSubscriptionProviderDailyCap(t *testing.T) {
	b := testBroker(t)
	if err := b.SetRouteApproval("anthropic/opus", "claude", "claude", "anthropic", 0, 20, []Class{ValidationRepair}, false); err != nil {
		t.Fatal(err)
	}
	if err := b.withState(true, func(s *State) error {
		delete(s.Approvals, "opencode-go/qwen3.7-max")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r := testRequest("claude-one")
	r.Model = "anthropic/opus"
	r.Priority = "P0"
	l, err := b.Acquire(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Consume(l.ID, "test-owner"); err != nil {
		t.Fatal(err)
	}
	if err := b.Complete(l.ID, "test-owner", "validation passed", true); err != nil {
		t.Fatal(err)
	}
	r.Fingerprint = "claude-two"
	if _, err := b.Acquire(r); err == nil {
		t.Fatal("second Claude dispatch inside 24 hours was allowed")
	}
}

func TestPerModelHeadroomIsIndependent(t *testing.T) {
	b := testBroker(t)
	b.ModelCostReader = func(model string, _ time.Time) (float64, error) {
		if model == "opencode-go/qwen3.7-max" {
			return 29.8, nil
		}
		return 0, nil
	}
	if err := b.SetApproval("opencode-go/qwen3.8-flash", []Class{ValidationRepair}, false); err != nil {
		t.Fatal(err)
	}
	r := testRequest("independent")
	r.Model = "opencode-go/qwen3.7-max"
	lease, err := b.Acquire(r)
	if err != nil {
		t.Fatal(err)
	}
	if got := lease.Provider + "/" + lease.Model; got != "opencode-go/qwen3.8-flash" {
		t.Fatalf("selected %s", got)
	}
}

func TestUnconfiguredModelUsesConservativeEstimatedLimit(t *testing.T) {
	limit, metadata := GoModelLimit("opencode-go/not-reviewed")
	if limit != normalLimit || !metadata.Estimated {
		t.Fatalf("unexpected fallback: %#v %#v", limit, metadata)
	}
	reviewed, metadata := GoModelLimit("opencode-go/qwen3.7-max")
	if reviewed.FiveHours != 6 || reviewed.Weekly != 15 || reviewed.Monthly != 30 || metadata.Estimated {
		t.Fatalf("unexpected reviewed limit: %#v %#v", reviewed, metadata)
	}
}
