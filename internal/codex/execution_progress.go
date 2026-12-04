package codex

import (
	"context"
	"strings"
)

// Business instructions have one owner (developerInstructions). A short base
// avoids duplicating them at thread/start and every native model switch.
const executionBaseInstructions = "You are the local Yijie assistant. Follow the active developer instructions and the native permission policy. Current tool definitions take precedence over capability descriptions in earlier turns."

// Interpret the native receipt in the context of the user's current request.
// Keep provider-specific guidance in the current model instructions on resume.
const miniMaxApprovalReceiptInstructions = `When the current user tells you to end the turn if approval is not granted (for example, “若未获准就结束本轮”), a native approval rejection completes that request. Your very next response must be the final answer, with zero further tool calls in this turn. This includes read-only checks such as ls, stat, checking an output file, or querying status. A pre-execution rejection already establishes that the denied attempt did not run. Report that fact directly and leave unobserved output state unknown. The receipt's suggestion of a safer alternative applies only when the user still wants you to continue. In a new user turn, follow the new request under its current permissions.`

// Developer history persists across model switches. Keep this rule independent
// of the current provider or selection; native tools/config declare capabilities.
const retrievalCapabilityInstructions = " Retrieval capabilities are defined by the current tools and supplied evidence. Provider-hosted search, when supplied, runs within the model request; it does not imply callable query, open-page or find-in-page tools. Use only exposed operations according to their descriptions. Updating a plan or printing an intention does not retrieve evidence. If no applicable retrieval operation is available, state the limitation and finish with supported results."

const modelWindowBudget int64 = -1

// This is configuration projection into the existing Runtime mechanism, NOT
// accounting. Codex owns its root-session-tree scope, weights, reminders and
// SessionBudgetExceeded. Cached-input cost is not counted by this native budget.
// Explicit Goals keep their own native goal.token_budget; no Goal is created.
func (m *Manager) executionProgressConfig(ctx context.Context, config map[string]any) map[string]any {
	if !m.config.RuntimePermissionsEnabled || !m.config.ChatModelsEnabled || isScheduledDraft(ctx) || m.config.RolloutBudgetLimitTokens == 0 {
		return config
	}
	if expert, ok := ctx.Value(expertInstructionsKey{}).(expertInstructions); ok && expert.role != "" {
		// Local expert/file workflows keep their separately configured native
		// budget. Do not silently impose the ordinary-chat default on long jobs.
		return config
	}
	projected := make(map[string]any, len(config)+1)
	for key, value := range config {
		projected[key] = value
	}
	// Preserve explicit native configuration supplied by the caller.
	for key := range projected {
		if key == "features.rollout_budget" || strings.HasPrefix(key, "features.rollout_budget.") {
			return projected
		}
	}
	if features, ok := projected["features"].(map[string]any); ok {
		if _, set := features["rollout_budget"]; set {
			return projected
		}
	}
	limit := m.config.RolloutBudgetLimitTokens
	if limit == modelWindowBudget {
		// Size the shared work allowance for a paired long-context model. A
		// large document is charged both when written and when read back.
		limit = 250_000
		if profile, ok := ModelProfile(ModelProfileID(ctx)); m.config.KimiK31Candidate && ok {
			limit = int64(profile.ContextWindow)
		}
	}
	reminders := []int64{}
	for _, threshold := range []int64{limit / 2, limit / 5, limit / 10} {
		if threshold > 0 && threshold < limit && (len(reminders) == 0 || reminders[len(reminders)-1] != threshold) {
			reminders = append(reminders, threshold)
		}
	}
	projected["features.rollout_budget"] = map[string]any{
		"enabled": true, "limit_tokens": limit,
		"reminder_at_remaining_tokens": reminders,
		"sampling_token_weight":        1.0, "prefill_token_weight": 1.0,
	}
	return projected
}
