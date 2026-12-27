package planflow

import (
	"fmt"
	"regexp"
	"strings"
)

// FileRef is a file a task touches.
type FileRef struct {
	Path   string `json:"path"`
	Action string `json:"action"` // "modify" or "create"
}

// TaskSpec is one task as written by the planner in tasks.json.
type TaskSpec struct {
	Key          string    `json:"key"`
	Title        string    `json:"title"`
	Needs        []string  `json:"needs"`
	Files        []FileRef `json:"files"`
	TestFiles    []string  `json:"test_files"`
	NoTestReason string    `json:"no_test_reason"`
	Verify       []string  `json:"verify"`
	Spec         string    `json:"spec"`
}

var taskKeyPattern = regexp.MustCompile(`^T[0-9]+$`)

var requiredSpecHeadings = []string{
	"Goal", "Non-goals", "Validated against", "Tests first", "Pseudocode",
	"Steps", "Acceptance criteria", "Verification",
}

var requiredPlanHeadings = []string{"Context", "Out of scope", "Task list"}

func hasHeading(doc, heading string) bool {
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, "#") && strings.EqualFold(strings.TrimSpace(strings.TrimLeft(line, "#")), heading) {
			return true
		}
	}
	return false
}

// ValidateSubmission enforces the planman rules that can be checked by code.
// exists reports whether a path is present in the tree the plan is based on.
func ValidateSubmission(planDoc string, tasks []TaskSpec, revise string, known []Task, exists func(string) bool) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if revise == "" {
		for _, h := range requiredPlanHeadings {
			if !hasHeading(planDoc, h) {
				add("plan.md: missing heading %q", h)
			}
		}
	}
	if len(tasks) == 0 {
		add("tasks.json: no tasks")
	}
	keys := map[string]bool{}
	for _, t := range known {
		keys[t.Key] = true
	}
	seen, created := map[string]bool{}, map[string]bool{}
	for _, t := range tasks {
		if !taskKeyPattern.MatchString(t.Key) {
			add("task %q: key must look like T1", t.Key)
		}
		if seen[t.Key] {
			add("task %s: duplicate key", t.Key)
		}
		// Tasks must be listed in execution order, which also rules out cycles.
		for _, need := range t.Needs {
			if !seen[need] && !(revise != "" && keys[need] && need != t.Key) {
				add("task %s: precondition %s is not an earlier task", t.Key, need)
			}
		}
		seen[t.Key] = true
		if strings.TrimSpace(t.Title) == "" || strings.HasPrefix(strings.TrimSpace(t.Title), "-") {
			add("task %s: needs a plain title", t.Key)
		}
		if len(t.Files) == 0 {
			add("task %s: names no files", t.Key)
		}
		for _, f := range t.Files {
			switch f.Action {
			case "create":
				created[f.Path] = true
			case "modify":
				if !exists(f.Path) && !created[f.Path] && revise == "" {
					add("task %s: %s does not exist and no earlier task creates it", t.Key, f.Path)
				}
			default:
				add("task %s: %s: action must be modify or create", t.Key, f.Path)
			}
		}
		if len(t.TestFiles) == 0 && strings.TrimSpace(t.NoTestReason) == "" {
			add("task %s: needs test_files, or no_test_reason", t.Key)
		}
		if len(t.Verify) == 0 {
			add("task %s: needs at least one exact verify command", t.Key)
		}
		for _, v := range t.Verify {
			if strings.TrimSpace(v) == "" {
				add("task %s: empty verify command", t.Key)
			}
		}
		for _, h := range requiredSpecHeadings {
			if !hasHeading(t.Spec, h) {
				add("task %s: spec is missing heading %q", t.Key, h)
			}
		}
		if !strings.Contains(t.Spec, "```") {
			add("task %s: spec has no pseudocode block", t.Key)
		}
	}
	return problems
}
