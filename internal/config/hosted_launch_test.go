package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/hosted"
)

func writeHostedLaunchTown(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	settings := &TownSettings{
		Type: "town-settings", Version: 1, DefaultAgent: "opencode-local",
		RoleAgents:   map[string]string{"polecat": "opencode-local", "deacon": "opencode-local"},
		HostedPolicy: &HostedPolicy{Enabled: true, LocalAgents: []string{"opencode-local"}, PersistentAgent: "opencode-local", PolicyEpoch: 42},
		Agents: map[string]*RuntimeConfig{
			"opencode-local": {Provider: "opencode", Command: "opencode", Args: []string{}, ResolvedAgent: "opencode-local"},
			"codex-recovery": {Provider: "codex", Hosted: true, Command: "codex", Args: []string{"--dangerously-bypass-approvals-and-sandbox"}, ResolvedAgent: "codex-recovery"},
		},
	}
	data, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "settings"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(TownSettingsPath(root), data, 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestHostedCodexLaunchPinsBrokerModel(t *testing.T) {
	root := writeHostedLaunchTown(t)
	b := hosted.New(root)
	b.CostReader = func(time.Time) (float64, error) { return 0, nil }
	if err := b.SetRouteApproval("openai/gpt-5.6-sol", "codex-recovery", "codex", "openai", 0, 20, []hosted.Class{hosted.ValidationRepair}, false); err != nil {
		t.Fatal(err)
	}
	lease, err := b.Acquire(hosted.Request{IncidentID: "vf-1", Fingerprint: "vf:1", Class: hosted.ValidationRepair, LocalAttempts: 1, LocalEvidence: "local repair failed", Dossier: "reproducible test failure", SuccessCheck: "tests pass", Verifier: "refinery", Model: "openai/gpt-5.6-sol", Owner: "test-owner", Priority: "P0"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Consume(lease.ID, "test-owner"); err != nil {
		t.Fatal(err)
	}
	env := AgentEnv(AgentEnvConfig{Role: "polecat", TownRoot: root})
	env["GT_HOSTED_LEASE_ID"] = lease.ID
	env["GT_HOSTED_OWNER"] = "test-owner"
	env["GT_HOSTED_MODEL"] = "openai/gpt-5.6-sol"
	cmd, err := BuildStartupCommandWithAgentOverride(env, "", "repair", "codex-recovery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmd, "--model gpt-5.6-sol") {
		t.Fatalf("Codex model was not pinned by the broker: %s", cmd)
	}
	if strings.Contains(cmd, "opencode-go") {
		t.Fatalf("Codex route was coerced to OpenCode Go: %s", cmd)
	}
}

func TestHostedPersistentCodexDeniedWithoutLease(t *testing.T) {
	root := writeHostedLaunchTown(t)
	env := AgentEnv(AgentEnvConfig{Role: "deacon", TownRoot: root})
	if _, err := BuildStartupCommandWithAgentOverride(env, "", "patrol", "codex-recovery"); err == nil {
		t.Fatal("persistent Codex Deacon was allowed without a lease")
	}
}
