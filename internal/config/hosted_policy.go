package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LoadHostedPolicy loads the opt-in hosted execution policy without creating
// configuration as a side effect.
func LoadHostedPolicy(townRoot string) (*HostedPolicy, error) {
	if strings.TrimSpace(townRoot) == "" {
		return nil, nil
	}
	settings, err := LoadOrCreateTownSettings(TownSettingsPath(townRoot))
	if err != nil {
		return nil, err
	}
	if settings.HostedPolicy == nil || !settings.HostedPolicy.Enabled {
		return nil, nil
	}
	p := *settings.HostedPolicy
	p.LocalAgents = append([]string(nil), settings.HostedPolicy.LocalAgents...)
	if p.PersistentAgent == "" {
		p.PersistentAgent = "opencode-local"
	}
	if len(p.LocalAgents) == 0 {
		p.LocalAgents = []string{p.PersistentAgent}
	}
	return &p, nil
}

func localAgentAllowed(policy *HostedPolicy, agent string) bool {
	agent = strings.TrimSpace(agent)
	for _, allowed := range policy.LocalAgents {
		if agent == strings.TrimSpace(allowed) {
			return true
		}
	}
	return false
}

// RuntimeIsHosted classifies the resolved execution target, not merely the
// caller-supplied alias. The defensive checks catch legacy/custom aliases that
// predate explicit hosted metadata.
func RuntimeIsHosted(rc *RuntimeConfig) bool {
	if rc == nil {
		return false
	}
	if rc.Hosted {
		return true
	}
	provider := strings.ToLower(strings.TrimSpace(rc.Provider))
	switch provider {
	case "claude", "anthropic", "codex", "openai", "opencode-go":
		return true
	}
	alias := strings.ToLower(strings.TrimSpace(rc.ResolvedAgent))
	if alias == "claude" || alias == "codex" || strings.HasPrefix(alias, "opencode-go") || strings.HasPrefix(alias, "codex-") || strings.HasPrefix(alias, "claude-") {
		return true
	}
	command := strings.ToLower(strings.TrimPrefix(filepath.Base(strings.TrimSpace(rc.Command)), "gt-"))
	if command == "claude" || command == "codex" {
		return true
	}
	if raw := rc.Env["OPENCODE_CONFIG_CONTENT"]; raw != "" {
		var cfg struct {
			Model string `json:"model"`
		}
		if json.Unmarshal([]byte(raw), &cfg) == nil && strings.HasPrefix(strings.ToLower(cfg.Model), "opencode-go/") {
			return true
		}
	}
	return false
}

// ValidatePersistentRuntime enforces the opt-in rule that persistent roles are
// local and positively allowlisted. It deliberately fails closed for an
// unknown alias rather than falling back to a hosted default.
func ValidatePersistentRuntime(townRoot, role, agent string, rc *RuntimeConfig) error {
	policy, err := LoadHostedPolicy(townRoot)
	if err != nil {
		return fmt.Errorf("loading hosted policy: %w", err)
	}
	if policy == nil {
		return nil
	}
	if persistentHostedAllowed(policy, role, agent) {
		return nil
	}
	if RuntimeIsHosted(rc) {
		return fmt.Errorf("hosted runtime %q cannot be assigned to persistent role %q; request an incident-scoped broker lease", agent, role)
	}
	if !localAgentAllowed(policy, agent) {
		return fmt.Errorf("agent %q is not in hosted_policy.local_agents for persistent role %q", agent, role)
	}
	return nil
}

func resolvePolicyAgent(townRoot, rigPath, agent string) (*RuntimeConfig, error) {
	if agent == "" {
		return nil, fmt.Errorf("empty agent alias")
	}
	rc, _, err := ResolveAgentConfigWithOverride(townRoot, rigPath, agent)
	if err != nil {
		return nil, err
	}
	return rc, nil
}

// ValidateTownSettingsHostedPolicy validates prospective town settings before
// they are saved. The registry is resolved so aliases such as codex-recovery
// cannot bypass the invariant.
func ValidateTownSettingsHostedPolicy(townRoot string, settings *TownSettings) error {
	if settings == nil || settings.HostedPolicy == nil || !settings.HostedPolicy.Enabled {
		return nil
	}
	policy := settings.HostedPolicy
	if err := validateClaudeRoles(townRoot, policy); err != nil {
		return err
	}
	validate := func(location, role, agent string) error {
		if agent == "" {
			return nil
		}
		rc, err := resolvePolicyAgent(townRoot, "", agent)
		if err != nil {
			return fmt.Errorf("%s: resolving agent %q: %w", location, agent, err)
		}
		if persistentHostedAllowed(policy, role, agent) {
			return nil
		}
		if RuntimeIsHosted(rc) {
			return fmt.Errorf("%s: hosted agent %q cannot be persistent", location, agent)
		}
		if !localAgentAllowed(policy, agent) {
			return fmt.Errorf("%s: agent %q is not in hosted_policy.local_agents", location, agent)
		}
		return nil
	}
	if err := validate("default_agent", "default", settings.DefaultAgent); err != nil {
		return err
	}
	for role, agent := range settings.RoleAgents {
		if err := validate("role_agents."+role, role, agent); err != nil {
			return err
		}
	}
	for worker, agent := range settings.CrewAgents {
		if err := validate("crew_agents."+worker, "crew", agent); err != nil {
			return err
		}
	}
	return nil
}

// ValidateRigSettingsHostedPolicy validates prospective rig defaults, roles,
// workers, and the legacy unnamed runtime before they are saved.
func ValidateRigSettingsHostedPolicy(townRoot, rigPath string, settings *RigSettings) error {
	policy, err := LoadHostedPolicy(townRoot)
	if err != nil || policy == nil || settings == nil {
		return err
	}
	if settings.Runtime != nil {
		return errors.New("legacy unnamed runtime is not allowed when hosted_policy is enabled")
	}
	validate := func(location, agent string) error {
		if agent == "" {
			return nil
		}
		rc, resolveErr := resolvePolicyAgent(townRoot, rigPath, agent)
		if resolveErr != nil {
			return fmt.Errorf("%s: resolving %q: %w", location, agent, resolveErr)
		}
		if RuntimeIsHosted(rc) || !localAgentAllowed(policy, agent) {
			return fmt.Errorf("%s: agent %q is hosted or not in hosted_policy.local_agents", location, agent)
		}
		return nil
	}
	if err := validate("agent", settings.Agent); err != nil {
		return err
	}
	for role, agent := range settings.RoleAgents {
		if err := validate("role_agents."+role, agent); err != nil {
			return err
		}
	}
	for worker, agent := range settings.WorkerAgents {
		if err := validate("worker_agents."+worker, agent); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePersistentAssignments is the startup/Doctor preflight. It catches
// raw JSON edits, legacy rig runtimes, custom hosted wrappers, and every town or
// rig persistent assignment before any session is launched.
func ValidatePersistentAssignments(townRoot string) error {
	policy, err := LoadHostedPolicy(townRoot)
	if err != nil || policy == nil {
		return err
	}
	settings, err := LoadOrCreateTownSettings(TownSettingsPath(townRoot))
	if err != nil {
		return err
	}
	if err := ValidateTownSettingsHostedPolicy(townRoot, settings); err != nil {
		return err
	}
	entries, err := os.ReadDir(townRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		rigPath := filepath.Join(townRoot, entry.Name())
		rigSettings, loadErr := LoadRigSettings(RigSettingsPath(rigPath))
		if loadErr != nil || rigSettings == nil {
			continue
		}
		validate := func(location, role, agent string) error {
			if agent == "" {
				return nil
			}
			rc, resolveErr := resolvePolicyAgent(townRoot, rigPath, agent)
			if resolveErr != nil {
				return fmt.Errorf("%s/%s: resolving %q: %w", entry.Name(), location, agent, resolveErr)
			}
			if RuntimeIsHosted(rc) || !localAgentAllowed(policy, agent) {
				return fmt.Errorf("%s/%s: persistent agent %q is hosted or not locally allowlisted", entry.Name(), location, agent)
			}
			return nil
		}
		if rigSettings.Runtime != nil {
			if RuntimeIsHosted(fillRuntimeDefaults(rigSettings.Runtime)) {
				return fmt.Errorf("%s/runtime: legacy persistent runtime is hosted", entry.Name())
			}
			return fmt.Errorf("%s/runtime: legacy unnamed runtime is not positively allowlisted", entry.Name())
		}
		if err := validate("agent", "default", rigSettings.Agent); err != nil {
			return err
		}
		for role, agent := range rigSettings.RoleAgents {
			if err := validate("role_agents."+role, role, agent); err != nil {
				return err
			}
		}
		for worker, agent := range rigSettings.WorkerAgents {
			if err := validate("worker_agents."+worker, "crew", agent); err != nil {
				return err
			}
		}
	}
	return nil
}
