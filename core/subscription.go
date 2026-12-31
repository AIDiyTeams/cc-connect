package core

import (
	"errors"
	"strings"
)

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

// ExecutionEffort is the reasoning effort the agent asks for: on a subscription
// turn the one the person chose for that model (empty = the official program's
// default, never the Tomako model's), otherwise the effort Portal froze.
func (r SessionRuntime) ExecutionEffort() string {
	if r.UsesSubscription() {
		return strings.TrimSpace(r.SubscriptionReasoningEffort)
	}
	return strings.TrimSpace(r.ReasoningEffort)
}

// TurnFailureSubscriptionLimit is the failure code a subscription turn reports
// when the vendor's own program says the plan's usage limit is reached. Portal
// then continues the conversation on Tomako credits (bring-your-own-subscription.md
// section 5.5); every other failure stays AGENT_RUNTIME_ERROR.
const TurnFailureSubscriptionLimit = "SUBSCRIPTION_LIMIT_REACHED"

// ErrSubscriptionLimitReached marks an agent error as that failure.
var ErrSubscriptionLimitReached = errors.New("the plan's usage limit is reached")

// turnFailureCode is the code the engine reports for a failed turn.
func turnFailureCode(err error) string {
	if errors.Is(err, ErrContactPlanUnavailable) {
		return "CONTACT_PLAN_UNAVAILABLE"
	}
	if errors.Is(err, ErrSubscriptionLimitReached) {
		return TurnFailureSubscriptionLimit
	}
	return "AGENT_RUNTIME_ERROR"
}
