package core

import "strings"

// A desktop turn can run its model on the person's own subscription (their
// ChatGPT plan through OpenAI's unmodified Codex, or their Claude plan through
// Anthropic's unmodified claude) instead of Tomako's gateway.
// Portal decides this per conversation; only an agent on that person's
// computer honours it. Platform tools, capability tokens and the web reader
// keep going through Tomako, which bills them as before.
const (
	ModelFundingUserSubscription = "user_subscription"
	SubscriptionHarnessCodex     = "codex"
	SubscriptionHarnessClaude    = "claude"
)

// UsesSubscription reports whether this turn's model runs on the person's own
// subscription.
func (r SessionRuntime) UsesSubscription() bool {
	return r.ModelFunding == ModelFundingUserSubscription
}

// ExecutionModel is the model name the agent asks for: the subscription's own
// model on a subscription turn, otherwise the gateway route Portal froze.
func (r SessionRuntime) ExecutionModel() string {
	if r.UsesSubscription() {
		return strings.TrimSpace(r.SubscriptionModel)
	}
	return strings.TrimSpace(r.GatewayModel)
}
