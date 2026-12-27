package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/atomicfile"
)

// ClaudeRoles is a narrow, explicit exception to HostedPolicy. It names the
// only hosted aliases that may run without an incident lease: one persistent
// Mayor, and on-demand planner/reviewer polecats. Every other role stays local.
type ClaudeRoles struct {
	Mayor         string `json:"mayor,omitempty"`
	MayorFallback string `json:"mayor_fallback,omitempty"`
	Planner       string `json:"planner,omitempty"`
	PlannerExtra  string `json:"planner_extra,omitempty"`
	Reviewer      string `json:"reviewer,omitempty"`

	// PlanRequiredRigs lists rigs where coding work needs an approved plan.
	PlanRequiredRigs []string `json:"plan_required_rigs,omitempty"`
}

// OnDemand reports whether alias may run as an unleased planner/reviewer.
func (c *ClaudeRoles) OnDemand(alias string) bool {
	alias = strings.TrimSpace(alias)
	if c == nil || alias == "" {
		return false
	}
	return alias == c.Planner || alias == c.PlannerExtra || alias == c.Reviewer
}

// RequiresPlan reports whether coding work in rig needs an approved plan.
func (c *ClaudeRoles) RequiresPlan(rig string) bool {
	if c == nil {
		return false
	}
	for _, r := range c.PlanRequiredRigs {
		if r == rig {
			return true
		}
	}
	return false
}

// persistentHostedAllowed covers assignments saved in settings. Planner and
// reviewer aliases are deliberately excluded: assigning one to role "polecat"
// would silently move all coding work to a hosted model.
func persistentHostedAllowed(policy *HostedPolicy, role, agent string) bool {
	return policy != nil && policy.ClaudeRoles != nil && role == "mayor" &&
		agent != "" && agent == policy.ClaudeRoles.Mayor
}

// UnleasedHostedAllowed covers launches: the Mayor, plus on-demand polecats.
func UnleasedHostedAllowed(policy *HostedPolicy, role, agent string) bool {
	if persistentHostedAllowed(policy, role, agent) {
		return true
	}
	return policy != nil && role == "polecat" && policy.ClaudeRoles.OnDemand(agent)
}

func argValue(args []string, flag string) string {
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(arg, flag+"=") {
			return strings.TrimPrefix(arg, flag+"=")
		}
	}
	return ""
}

// validateClaudeRoles requires each alias to be a Claude runtime with a pinned
// model and effort, so the user's own Claude defaults can never leak in.
func validateClaudeRoles(townRoot string, policy *HostedPolicy) error {
	c := policy.ClaudeRoles
	if c == nil {
		return nil
	}
	for _, r := range []struct{ name, alias string }{
		{"mayor", c.Mayor}, {"planner", c.Planner}, {"planner_extra", c.PlannerExtra}, {"reviewer", c.Reviewer},
	} {
		if r.alias == "" {
			continue
		}
		rc, err := resolvePolicyAgent(townRoot, "", r.alias)
		if err != nil {
			return fmt.Errorf("claude_roles.%s: %w", r.name, err)
		}
		if !runtimeAdapterMatches(rc, "claude") {
			return fmt.Errorf("claude_roles.%s: agent %q is not a Claude runtime", r.name, r.alias)
		}
		if argValue(rc.Args, "--model") == "" || argValue(rc.Args, "--effort") == "" {
			return fmt.Errorf("claude_roles.%s: agent %q must pin --model and --effort", r.name, r.alias)
		}
	}
	if c.Mayor != "" {
		rc, err := resolvePolicyAgent(townRoot, "", c.MayorFallback)
		if err != nil {
			return fmt.Errorf("claude_roles.mayor_fallback: %w", err)
		}
		if RuntimeIsHosted(rc) || !localAgentAllowed(policy, c.MayorFallback) {
			return fmt.Errorf("claude_roles.mayor_fallback: %q must be an allowlisted local agent", c.MayorFallback)
		}
	}
	return nil
}

// ErrClaudeLimited means Claude work must wait for the usage limit to reset.
var ErrClaudeLimited = errors.New("Claude usage limit is active")

// ClaudeLimit is the persisted usage-limit state shared by daemon and CLI.
type ClaudeLimit struct {
	Until    time.Time `json:"until"`
	Detected time.Time `json:"detected"`
	Session  string    `json:"session,omitempty"`
	Message  string    `json:"message,omitempty"`
}

// ClaudeLimitPath returns the usage-limit state file.
func ClaudeLimitPath(townRoot string) string {
	return filepath.Join(townRoot, "mayor", "claude-limit.json")
}

// LoadClaudeLimit returns the recorded limit, or nil when none is recorded.
func LoadClaudeLimit(townRoot string) (*ClaudeLimit, error) {
	data, err := os.ReadFile(ClaudeLimitPath(townRoot))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var l ClaudeLimit
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", ClaudeLimitPath(townRoot), err)
	}
	return &l, nil
}

// SaveClaudeLimit records an active limit.
func SaveClaudeLimit(townRoot string, l ClaudeLimit) error {
	return atomicfile.WriteJSON(ClaudeLimitPath(townRoot), l)
}

// ClearClaudeLimit removes the recorded limit.
func ClearClaudeLimit(townRoot string) error {
	if err := os.Remove(ClaudeLimitPath(townRoot)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// CheckClaudeLimit returns ErrClaudeLimited while a recorded limit is active.
// Unreadable state is treated as limited: waiting is safer than overspending.
func CheckClaudeLimit(townRoot string, now time.Time) error {
	l, err := LoadClaudeLimit(townRoot)
	if err != nil {
		return fmt.Errorf("%w (state unreadable: %v)", ErrClaudeLimited, err)
	}
	if l != nil && now.Before(l.Until) {
		return fmt.Errorf("%w until %s", ErrClaudeLimited, l.Until.Local().Format("Mon 15:04"))
	}
	return nil
}

// mayorFallbackAgent returns the local alias to use for the Mayor while Claude
// is limited, or "" when the configured agent should be used.
func mayorFallbackAgent(role, townRoot string, town *TownSettings) string {
	if role != "mayor" || town == nil || town.HostedPolicy == nil || !town.HostedPolicy.Enabled {
		return ""
	}
	c := town.HostedPolicy.ClaudeRoles
	if c == nil || c.Mayor == "" || town.RoleAgents["mayor"] != c.Mayor {
		return ""
	}
	if CheckClaudeLimit(townRoot, time.Now()) != nil {
		return c.MayorFallback
	}
	return ""
}
