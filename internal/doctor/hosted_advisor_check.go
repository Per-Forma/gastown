package doctor

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/hosted"
)

type HostedAdvisorCheck struct{ BaseCheck }

func NewHostedAdvisorCheck() *HostedAdvisorCheck {
	return &HostedAdvisorCheck{BaseCheck: BaseCheck{CheckName: "hosted-advisor", CheckDescription: "Check hosted advisor, evaluator, catalog, queue, and schedules", CheckCategory: CategoryInfrastructure}}
}

func (c *HostedAdvisorCheck) Run(ctx *CheckContext) *CheckResult {
	if _, err := os.Stat(hosted.CatalogPath(ctx.TownRoot)); os.IsNotExist(err) {
		return &CheckResult{Name: c.Name(), Status: StatusOK, Message: "Hosted advisor is not provisioned", Category: CategoryInfrastructure}
	}
	var details []string
	status := StatusOK
	binary, err := os.Executable()
	if err != nil {
		status = StatusWarning
		details = append(details, "cannot resolve running gt binary: "+err.Error())
	} else {
		command := exec.Command(binary, "hosted", "eval", "status", "--help")
		command.Dir = ctx.TownRoot
		if output, commandErr := command.CombinedOutput(); commandErr != nil {
			status = StatusError
			details = append(details, "running gt binary does not expose hosted eval status: "+strings.TrimSpace(string(output)))
		}
	}
	evalRoot := strings.TrimSpace(os.Getenv("GT_HOSTED_EVAL_ROOT"))
	if evalRoot == "" {
		if source := strings.TrimSpace(os.Getenv("GT_GASTOWN_SOURCE")); source != "" {
			evalRoot = filepath.Join(source, "gt-model-eval")
		}
	}
	if evalRoot == "" {
		candidates := []string{filepath.Join(filepath.Dir(binary), "gt-model-eval")}
		if home, homeErr := os.UserHomeDir(); homeErr == nil {
			candidates = append(candidates, filepath.Join(home, "src", "gastown", "gt-model-eval"))
		}
		for _, candidate := range candidates {
			if _, statErr := os.Stat(filepath.Join(candidate, "scripts", "hosted-eval.py")); statErr == nil {
				evalRoot = candidate
				break
			}
		}
		if evalRoot == "" {
			evalRoot = candidates[0]
		}
	}
	runner := filepath.Join(evalRoot, "scripts", "hosted-eval.py")
	if info, statErr := os.Stat(runner); statErr != nil || info.Mode()&0111 == 0 {
		if status < StatusWarning {
			status = StatusWarning
		}
		details = append(details, "reviewed hosted evaluator is missing or not executable: "+runner)
	}
	catalog, loadErr := hosted.LoadCatalog(ctx.TownRoot)
	if loadErr != nil {
		status = StatusError
		details = append(details, "catalog unreadable: "+loadErr.Error())
	} else {
		fresh := catalog.LastGoSuccess
		if fresh.IsZero() || (!catalog.LastGlobalSuccess.IsZero() && catalog.LastGlobalSuccess.Before(fresh)) {
			fresh = catalog.LastGlobalSuccess
		}
		if fresh.IsZero() || time.Since(fresh) > hosted.CatalogStaleAfter {
			status = StatusError
			details = append(details, "catalog is older than 12 hours")
		}
	}
	evaluation, evalErr := hosted.New(ctx.TownRoot).EvaluationStatus()
	if evalErr != nil {
		status = StatusError
		details = append(details, "evaluation queue unreadable: "+evalErr.Error())
	} else if evaluation.Queued > 0 {
		oldest := time.Now()
		for _, job := range evaluation.Jobs {
			if (job.Status == "queued" || job.Status == "deferred" || job.Status == "budget-deferred") && job.CreatedAt.Before(oldest) {
				oldest = job.CreatedAt
			}
		}
		if time.Since(oldest) > hosted.EvaluationQueueUnhealthyAfter {
			status = StatusError
			details = append(details, "queued evaluation work has not run for 24 hours")
		}
	}
	healthPath := filepath.Join(ctx.TownRoot, "deacon", "hosted-monitor-health.json")
	if data, readErr := os.ReadFile(healthPath); readErr == nil {
		var value struct {
			Modes map[string]struct {
				ExitStatus int    `json:"exit_status"`
				Error      string `json:"error"`
			} `json:"modes"`
		}
		if json.Unmarshal(data, &value) == nil {
			for _, mode := range []string{"scan", "evaluate", "digest"} {
				record, ok := value.Modes[mode]
				if !ok || record.ExitStatus != 0 || record.Error != "" {
					if status < StatusWarning {
						status = StatusWarning
					}
					details = append(details, fmt.Sprintf("%s scheduler has no healthy completion", mode))
				}
			}
		}
	} else {
		if status < StatusWarning {
			status = StatusWarning
		}
		details = append(details, "monitor health record is missing")
	}
	message := "Hosted advisor pipeline is healthy"
	if status == StatusWarning {
		message = "Hosted advisor pipeline needs attention"
	} else if status == StatusError {
		message = "Hosted advisor pipeline is unhealthy"
	}
	return &CheckResult{Name: c.Name(), Status: status, Message: message, Details: details, FixHint: "Run 'gt hosted recommend' and inspect deacon/hosted-monitor-health.json", Category: CategoryInfrastructure}
}
