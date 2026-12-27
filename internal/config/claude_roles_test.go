package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func claudeAlias(effort string) *RuntimeConfig {
	return &RuntimeConfig{Provider: "claude", Hosted: true, Command: "claude",
		Args: []string{"--dangerously-skip-permissions", "--model", "claude-opus-5-6", "--effort", effort}}
}

func writeClaudeTown(t *testing.T, mutate func(*TownSettings)) (string, *TownSettings) {
	t.Helper()
	root := writeHostedLaunchTown(t)
	s, err := LoadOrCreateTownSettings(TownSettingsPath(root))
	if err != nil {
		t.Fatal(err)
	}
	s.Agents["claude-mayor"] = claudeAlias("high")
	s.Agents["claude-planner"] = claudeAlias("high")
	s.Agents["claude-planner-extra"] = claudeAlias("xhigh")
	s.Agents["claude-reviewer"] = claudeAlias("high")
	s.RoleAgents["mayor"] = "claude-mayor"
	s.HostedPolicy.ClaudeRoles = &ClaudeRoles{Mayor: "claude-mayor", MayorFallback: "opencode-local",
		Planner: "claude-planner", PlannerExtra: "claude-planner-extra", Reviewer: "claude-reviewer"}
	if mutate != nil {
		mutate(s)
	}
	data, _ := json.Marshal(s)
	if err := os.WriteFile(TownSettingsPath(root), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "mayor"), 0755); err != nil {
		t.Fatal(err)
	}
	return root, s
}

func TestClaudeRolesValidation(t *testing.T) {
	cases := []struct {
		name, want string
		mutate     func(*TownSettings)
	}{
		{"valid", "", nil},
		{"claude deacon", "cannot be persistent", func(s *TownSettings) { s.RoleAgents["deacon"] = "claude-mayor" }},
		{"planner as default polecat", "cannot be persistent", func(s *TownSettings) { s.RoleAgents["polecat"] = "claude-planner" }},
		{"claude town default", "cannot be persistent", func(s *TownSettings) { s.DefaultAgent = "claude-mayor" }},
		{"unpinned effort", "must pin", func(s *TownSettings) { s.Agents["claude-planner"].Args = []string{"--model", "x"} }},
		{"hosted fallback", "allowlisted local", func(s *TownSettings) { s.HostedPolicy.ClaudeRoles.MayorFallback = "claude-planner" }},
		{"not claude", "not a Claude runtime", func(s *TownSettings) { s.HostedPolicy.ClaudeRoles.Planner = "codex-recovery" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, s := writeClaudeTown(t, tc.mutate)
			err := ValidateTownSettingsHostedPolicy(root, s)
			if tc.want == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestClaudePlannerLaunchKeepsModelAndEffort(t *testing.T) {
	root, _ := writeClaudeTown(t, nil)
	env := AgentEnv(AgentEnvConfig{Role: "polecat", TownRoot: root})
	cmd, err := BuildStartupCommandWithAgentOverride(env, "", "plan", "claude-planner-extra")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--model claude-opus-5-6", "--effort xhigh"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command lacks %q: %s", want, cmd)
		}
	}
	// Other roles and other hosted aliases still need a lease.
	if _, err := BuildStartupCommandWithAgentOverride(AgentEnv(AgentEnvConfig{Role: "deacon", TownRoot: root}), "", "x", "claude-planner"); err == nil {
		t.Error("deacon launched on Claude")
	}
	if _, err := BuildStartupCommandWithAgentOverride(env, "", "x", "codex-recovery"); err == nil {
		t.Error("codex launched without a lease")
	}
}

func TestMayorFallsBackOnlyWhileLimited(t *testing.T) {
	root, _ := writeClaudeTown(t, nil)
	agent := func() string { return ResolveRoleAgentConfig("mayor", root, "").ResolvedAgent }
	if got := agent(); got != "claude-mayor" {
		t.Fatalf("before limit: %s", got)
	}
	if err := SaveClaudeLimit(root, ClaudeLimit{Until: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := agent(); got != "opencode-local" {
		t.Fatalf("during limit: %s", got)
	}
	env := AgentEnv(AgentEnvConfig{Role: "polecat", TownRoot: root})
	if _, err := BuildStartupCommandWithAgentOverride(env, "", "x", "claude-planner"); !errors.Is(err, ErrClaudeLimited) {
		t.Fatalf("planner during limit: %v", err)
	}
	if err := SaveClaudeLimit(root, ClaudeLimit{Until: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if got := agent(); got != "claude-mayor" {
		t.Fatalf("after reset: %s", got)
	}
}
