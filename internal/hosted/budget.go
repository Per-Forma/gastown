package hosted

const GoUsageLimitsSource = "https://opencode.ai/docs/go/#usage-limits"
const GoUsageLimitsReviewedAt = "2026-09-15"

type BudgetMetadata struct {
	Estimated  bool   `json:"estimated"`
	Source     string `json:"source"`
	ReviewedAt string `json:"reviewed_at"`
}

var reviewedGoMonthlyLimits = map[string]float64{
	"glm-5.3-flash": 60, "glm-5.3": 15, "glm-5.2": 60, "glm-5.1": 60,
	"kimi-k3": 15, "kimi-k2.7-code": 60, "kimi-k2.6": 60,
	"longcat-2.0": 60, "mimo-v2.5": 60, "mimo-v2.5-pro": 15,
	"minimax-m3": 60, "minimax-m2.7": 60, "minimax-m2.5": 60,
	"muse-spark-1.3-contributor": 60, "muse-spark-1.2-contributor": 60,
	"qwen3.8-max": 15, "qwen3.8-flash": 30, "qwen3.7-max": 30,
	"qwen3.7-plus": 60, "qwen3.6-plus": 60,
	"deepseek-v4.1-flash": 15, "deepseek-v4-pro": 15, "deepseek-v4-flash": 30,
	"deepseek-v4-flash-vision-exp": 15, "hy4-preview": 30, "hy3": 60,
	"grok-4.6": 15, "gpt-5.6-luna": 15,
}

func scaleSpend(value Spend, factor float64) Spend {
	return Spend{FiveHours: value.FiveHours * factor, Weekly: value.Weekly * factor, Monthly: value.Monthly * factor}
}

// GoModelLimit returns documented per-model allowances. Five-hour and weekly
// values are derived from the provider's published 20% and 50% ratios. Unknown
// models retain the conservative historical $6/$15/$30 estimate.
func GoModelLimit(model string) (Spend, BudgetMetadata) {
	_, modelID, err := splitModel(model)
	if err == nil {
		if monthly, ok := reviewedGoMonthlyLimits[modelID]; ok {
			return Spend{FiveHours: monthly * .20, Weekly: monthly * .50, Monthly: monthly}, BudgetMetadata{Source: GoUsageLimitsSource, ReviewedAt: GoUsageLimitsReviewedAt}
		}
	}
	return normalLimit, BudgetMetadata{Estimated: true, Source: "conservative-unconfigured-model-fallback", ReviewedAt: GoUsageLimitsReviewedAt}
}
