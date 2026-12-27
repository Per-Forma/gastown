package doctor

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/steveyegge/gastown/internal/config"
)

// HostedRoleCheck prevents a catalog/provider decision from becoming a
// persistent town assignment. Fixing only edits configuration; it never
// launches a hosted replacement session.
type HostedRoleCheck struct {
	FixableCheck
	drift []string
}

func NewHostedRoleCheck() *HostedRoleCheck {
	return &HostedRoleCheck{FixableCheck: FixableCheck{BaseCheck: BaseCheck{CheckName: "hosted-persistent-roles", CheckDescription: "Keep persistent roles on local runtimes", CheckCategory: CategoryInfrastructure}}}
}

func violatesPersistentPolicy(townRoot, rigPath, role, agent string) bool {
	if agent == "" {
		return false
	}
	rc := config.ResolveAgentConfigByName(agent, townRoot, rigPath)
	if policy, _ := config.LoadHostedPolicy(townRoot); policy != nil {
		return config.ValidatePersistentRuntime(townRoot, role, agent, rc) != nil
	}
	lower := strings.ToLower(strings.TrimSpace(agent))
	return config.RuntimeIsHosted(rc) || strings.HasPrefix(lower, "opencode-go") || lower == "codex" || lower == "claude" || strings.HasPrefix(lower, "codex-") || strings.HasPrefix(lower, "claude-")
}

func (c *HostedRoleCheck) Run(ctx *CheckContext) *CheckResult {
	c.drift = nil
	town, err := config.LoadOrCreateTownSettings(config.TownSettingsPath(ctx.TownRoot))
	if err != nil {
		return &CheckResult{Name: c.Name(), Status: StatusError, Message: fmt.Sprintf("cannot load town settings: %v", err)}
	}
	if violatesPersistentPolicy(ctx.TownRoot, "", "default", town.DefaultAgent) {
		c.drift = append(c.drift, "town default_agent")
	}
	for role, agent := range town.RoleAgents {
		if violatesPersistentPolicy(ctx.TownRoot, "", role, agent) {
			c.drift = append(c.drift, "town role_agents."+role)
		}
	}
	for worker, agent := range town.CrewAgents {
		if violatesPersistentPolicy(ctx.TownRoot, "", "crew", agent) {
			c.drift = append(c.drift, "town crew_agents."+worker)
		}
	}
	regs, err := config.LoadRigsConfig(filepath.Join(ctx.TownRoot, "mayor", "rigs.json"))
	if err == nil {
		for name := range regs.Rigs {
			path := config.RigSettingsPath(filepath.Join(ctx.TownRoot, name))
			rig, loadErr := config.LoadRigSettings(path)
			if loadErr != nil {
				continue
			}
			rigPath := filepath.Join(ctx.TownRoot, name)
			if violatesPersistentPolicy(ctx.TownRoot, rigPath, "default", rig.Agent) {
				c.drift = append(c.drift, name+" default agent")
			}
			for role, agent := range rig.RoleAgents {
				if violatesPersistentPolicy(ctx.TownRoot, rigPath, role, agent) {
					c.drift = append(c.drift, name+" role_agents."+role)
				}
			}
			for worker, agent := range rig.WorkerAgents {
				if violatesPersistentPolicy(ctx.TownRoot, rigPath, "crew", agent) {
					c.drift = append(c.drift, name+" worker_agents."+worker)
				}
			}
		}
	}
	sort.Strings(c.drift)
	if len(c.drift) == 0 {
		return &CheckResult{Name: c.Name(), Status: StatusOK, Message: "persistent roles are local"}
	}
	return &CheckResult{Name: c.Name(), Status: StatusError, Message: "hosted agents assigned to persistent roles", Details: append([]string(nil), c.drift...), FixHint: "Run 'gt doctor --fix'; hosted work must use a one-shot broker lease"}
}

func (c *HostedRoleCheck) Fix(ctx *CheckContext) error {
	townPath := config.TownSettingsPath(ctx.TownRoot)
	town, err := config.LoadOrCreateTownSettings(townPath)
	if err != nil {
		return err
	}
	if violatesPersistentPolicy(ctx.TownRoot, "", "default", town.DefaultAgent) {
		town.DefaultAgent = "opencode-local"
	}
	for role, agent := range town.RoleAgents {
		if violatesPersistentPolicy(ctx.TownRoot, "", role, agent) {
			town.RoleAgents[role] = "opencode-local"
		}
	}
	for worker, agent := range town.CrewAgents {
		if violatesPersistentPolicy(ctx.TownRoot, "", "crew", agent) {
			town.CrewAgents[worker] = "opencode-local"
		}
	}
	if err := config.SaveTownSettings(townPath, town); err != nil {
		return err
	}
	regs, err := config.LoadRigsConfig(filepath.Join(ctx.TownRoot, "mayor", "rigs.json"))
	if err != nil {
		return nil
	}
	for name := range regs.Rigs {
		path := config.RigSettingsPath(filepath.Join(ctx.TownRoot, name))
		rig, loadErr := config.LoadRigSettings(path)
		if loadErr != nil {
			continue
		}
		changed := false
		rigPath := filepath.Join(ctx.TownRoot, name)
		if violatesPersistentPolicy(ctx.TownRoot, rigPath, "default", rig.Agent) {
			rig.Agent = "opencode-local"
			changed = true
		}
		for role, agent := range rig.RoleAgents {
			if violatesPersistentPolicy(ctx.TownRoot, rigPath, role, agent) {
				rig.RoleAgents[role] = "opencode-local"
				changed = true
			}
		}
		for worker, agent := range rig.WorkerAgents {
			if violatesPersistentPolicy(ctx.TownRoot, rigPath, "crew", agent) {
				rig.WorkerAgents[worker] = "opencode-local"
				changed = true
			}
		}
		if changed {
			if err := config.SaveRigSettings(path, rig); err != nil {
				return err
			}
		}
	}
	return nil
}
