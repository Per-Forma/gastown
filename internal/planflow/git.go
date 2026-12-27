package planflow

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const verifyTimeout = 20 * time.Minute

// RepoDir returns the repository whose refs all of a rig's worktrees share.
func RepoDir(townRoot, rig string) string {
	bare := filepath.Join(townRoot, rig, ".repo.git")
	if info, err := os.Stat(bare); err == nil && info.IsDir() {
		return bare
	}
	return filepath.Join(townRoot, rig, "mayor", "rig")
}

// cleanEnv drops Gas Town and beads routing so git and project tests behave as
// they would in an ordinary shell.
func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GT_") || strings.HasPrefix(kv, "BD_") || strings.HasPrefix(kv, "BEADS_") ||
			strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "GIT_WORK_TREE=") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// Git runs git in dir and returns trimmed output.
func Git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, cleanEnv()
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return text, fmt.Errorf("git %s: %w: %s", args[0], err, text)
	}
	return text, nil
}

// EnsureBranch creates the plan branch at base if it does not exist yet and
// returns the commit it points to.
func EnsureBranch(repo, branch, base string) (string, error) {
	if sha, err := Git(repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); err == nil {
		return sha, nil
	}
	sha, err := Git(repo, "rev-parse", "--verify", base+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("base %s not found: %w", base, err)
	}
	_, err = Git(repo, "update-ref", "refs/heads/"+branch, sha, "")
	return sha, err
}

// PathExists reports whether path exists in ref's tree.
func PathExists(repo, ref, path string) bool {
	_, err := Git(repo, "cat-file", "-e", ref+":"+path)
	return err == nil
}

// PinTask points the task branch at the submitted commit, after checking that
// it really contains work on top of the plan branch.
func PinTask(repo string, p *Plan, key, head string) error {
	n, err := Git(repo, "rev-list", "--count", p.Branch()+".."+head)
	if err != nil {
		return err
	}
	if n == "0" {
		return fmt.Errorf("no commits beyond %s", p.Branch())
	}
	_, err = Git(repo, "update-ref", "refs/heads/"+p.TaskBranch(key), head)
	return err
}

// MergeVerified merges a task into the plan branch in a scratch worktree, runs
// its verify commands there, and moves the branch only if all succeed.
// failure describes a problem with the work; err a problem with the machinery.
func MergeVerified(repo string, p *Plan, t *Task) (failure string, err error) {
	old, err := Git(repo, "rev-parse", "--verify", "refs/heads/"+p.Branch())
	if err != nil {
		return "", err
	}
	parent, err := os.MkdirTemp("", "gt-plan-verify-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(parent) }()
	wt := filepath.Join(parent, "wt")
	if _, err := Git(repo, "worktree", "add", "--detach", wt, old); err != nil {
		return "", err
	}
	defer func() { _, _ = Git(repo, "worktree", "remove", "--force", wt) }()

	msg := fmt.Sprintf("Merge %s: %s (%s)", t.Key, t.Title, t.Bead)
	if out, err := Git(wt, "merge", "--no-ff", "-m", msg, t.Head); err != nil {
		return "merge into " + p.Branch() + " failed:\n" + tail(out, 60), nil
	}
	merged, err := Git(wt, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	for _, command := range t.Verify {
		ctx, cancel := context.WithTimeout(context.Background(), verifyTimeout)
		cmd := exec.CommandContext(ctx, "/bin/bash", "-c", command)
		cmd.Dir, cmd.Env, cmd.WaitDelay = wt, cleanEnv(), 5*time.Second
		out, runErr := cmd.CombinedOutput()
		cancel()
		if runErr != nil {
			return fmt.Sprintf("verify command failed: %s\n%v\n%s", command, runErr, tail(string(out), 60)), nil
		}
	}
	// The old value makes this fail if anything else moved the branch.
	_, err = Git(repo, "update-ref", "refs/heads/"+p.Branch(), merged, old)
	return "", err
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
