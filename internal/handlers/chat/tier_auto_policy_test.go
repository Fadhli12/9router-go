package chat

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestTierAutoClassifierPolicyDenialIsTerminal(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "model denied", err: &ErrModelNotAllowed{Model: "fake/classifier"}},
		{name: "policy unavailable", err: &ErrPolicyUnavailable{Message: "policy unavailable"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _ := newTierAutoHandler(t)
			withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
				return "", tierUsage{}, fmt.Errorf("classifier authorization: %w", tt.err)
			})
			cfg := tierPlanFromStrategyForPolicyTest()
			decision, err := h.decideTier(context.Background(), cfg, []byte(`{"messages":[{"role":"user","content":"check a function"}]}`))
			if !errors.Is(err, tt.err) {
				t.Fatalf("decideTier() error = %v, want wrapped policy error %v; decision=%+v", err, tt.err, decision)
			}
			if decision.ChildCombo != "" {
				t.Fatalf("policy denial selected fallback child %q", decision.ChildCombo)
			}
		})
	}
}

func tierPlanFromStrategyForPolicyTest() tierPlanConfig {
	return tierPlanConfig{
		ClassifierModel: "fake/classifier",
		Timeout:         defaultTierClassifierTimeout,
		MaxChars:        defaultTierClassifierMaxChars,
		Children:        map[tierName]string{tierMedium: "tier-medium"},
		Fallback:        tierMedium,
	}
}
