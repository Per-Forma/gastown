package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/hosted"
)

func runtimeAdapterMatches(rc *RuntimeConfig, runtimeName string) bool {
	provider := strings.ToLower(strings.TrimSpace(rc.Provider))
	command := strings.ToLower(strings.TrimPrefix(filepath.Base(strings.TrimSpace(rc.Command)), "gt-"))
	switch runtimeName {
	case "opencode":
		return command == "opencode" || provider == "opencode" || provider == "opencode-go"
	case "codex":
		return command == "codex" || provider == "codex"
	case "claude":
		return command == "claude" || provider == "claude" || provider == "anthropic"
	default:
		return false
	}
}

func stripModelArgs(args []string) ([]string, error) {
	result := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--model" || arg == "-m" {
			if i+1 >= len(args) {
				return nil, errors.New("hosted runtime has a model flag without a value")
			}
			i++
			continue
		}
		if strings.HasPrefix(arg, "--model=") {
			continue
		}
		result = append(result, arg)
	}
	return result, nil
}

// prepareHostedRuntime is the final shared command-construction guard. It
// claims the one-use launch authorization and synthesizes the provider-specific
// exact model pin. Callers never supply arbitrary hosted commands or model args.
func prepareHostedRuntime(townRoot, role, identity, agent string, rc *RuntimeConfig, callerEnv map[string]string) (*RuntimeConfig, map[string]string, error) {
	policy, err := LoadHostedPolicy(townRoot)
	if err != nil {
		return nil, nil, err
	}
	if policy == nil {
		return rc, nil, nil
	}
	trustedEnv := map[string]string{"GT_HOSTED_POLICY_EPOCH": strconv.FormatInt(policy.PolicyEpoch, 10)}
	if !RuntimeIsHosted(rc) {
		if callerEnv["GT_HOSTED_LEASE_ID"] != "" {
			return nil, nil, errors.New("a hosted lease cannot be attached to a local runtime")
		}
		if !localAgentAllowed(policy, agent) {
			return nil, nil, fmt.Errorf("local runtime %q is not in hosted_policy.local_agents", agent)
		}
		return rc, trustedEnv, nil
	}
	if callerEnv["GT_HOSTED_LEASE_ID"] == "" && UnleasedHostedAllowed(policy, role, agent) {
		if err := CheckClaudeLimit(townRoot, time.Now()); err != nil {
			return nil, nil, err
		}
		return fillRuntimeDefaults(rc), trustedEnv, nil
	}
	if role != "boot" && role != "polecat" {
		return nil, nil, fmt.Errorf("hosted runtime %q cannot launch persistent role %q", agent, role)
	}
	leaseID := strings.TrimSpace(callerEnv["GT_HOSTED_LEASE_ID"])
	owner := strings.TrimSpace(callerEnv["GT_HOSTED_OWNER"])
	fullModel := strings.TrimSpace(callerEnv["GT_HOSTED_MODEL"])
	if leaseID == "" || owner == "" || fullModel == "" {
		return nil, nil, errors.New("hosted launch requires lease ID, owner, and exact model")
	}
	lease, err := hosted.New(townRoot).ClaimLaunch(leaseID, owner, agent, fullModel, role, identity)
	if err != nil {
		return nil, nil, fmt.Errorf("claiming hosted launch: %w", err)
	}
	if !runtimeAdapterMatches(rc, lease.Runtime) {
		return nil, nil, fmt.Errorf("lease runtime %q does not match resolved agent %q", lease.Runtime, agent)
	}
	pinned := fillRuntimeDefaults(rc)
	switch lease.Runtime {
	case "opencode":
		var modelConfig map[string]any
		if raw := pinned.Env["OPENCODE_CONFIG_CONTENT"]; raw != "" {
			_ = json.Unmarshal([]byte(raw), &modelConfig)
		}
		if modelConfig == nil {
			modelConfig = map[string]any{}
		}
		modelConfig["model"] = lease.Provider + "/" + lease.Model
		encoded, marshalErr := json.Marshal(modelConfig)
		if marshalErr != nil {
			return nil, nil, marshalErr
		}
		if pinned.Env == nil {
			pinned.Env = map[string]string{}
		}
		pinned.Env["OPENCODE_CONFIG_CONTENT"] = string(encoded)
	case "codex", "claude":
		args, stripErr := stripModelArgs(pinned.Args)
		if stripErr != nil {
			return nil, nil, stripErr
		}
		pinned.Args = append(args, "--model", lease.Model)
	default:
		return nil, nil, fmt.Errorf("unsupported hosted runtime %q", lease.Runtime)
	}
	trustedEnv["GT_HOSTED_LEASE_ID"] = lease.ID
	trustedEnv["GT_HOSTED_OWNER"] = lease.Request.Owner
	trustedEnv["GT_HOSTED_MODEL"] = lease.Provider + "/" + lease.Model
	trustedEnv["GT_HOSTED_AGENT"] = lease.Agent
	trustedEnv["GT_HOSTED_RUNTIME"] = lease.Runtime
	return pinned, trustedEnv, nil
}
