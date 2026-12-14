//go:build integration

package integration

import (
	"net/http"
	"strings"
	"testing"
)

// TestTierAutoAuditChildConfigErrorsAreExplicit covers the two structural
// mistakes a selector can point at: itself, or another selector. Both are
// configuration errors answered explicitly, never a flattened dispatch that
// would serve a model from outside the selected tier.
func TestTierAutoAuditChildConfigErrorsAreExplicit(t *testing.T) {
	t.Run("child is the parent", func(t *testing.T) {
		probe := newTierProbe(t, tierReplyResponder("high"))
		probe.setComboStrategy(t, tierParentCombo, map[string]any{
			"tierChildren": map[string]any{"high": tierParentCombo},
		})
		res := probe.env.Post(t, "/v1/chat/completions",
			endpointBody("/v1/chat/completions", tierParentCombo, "route to myself"))
		if res.Status != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 (body: %s)", res.Status, truncate(res.Body))
		}
		if msg := auditTierDecodeError(t, res).Error.Message; !strings.Contains(msg, "itself") {
			t.Errorf("error message = %q, want it to name the self route", msg)
		}
		if got := probe.classifier.Count(); got != 1 {
			t.Errorf("classifier calls = %d, want 1", got)
		}
		requireNoAnswerCalls(t, probe)
	})

	t.Run("child is another selector", func(t *testing.T) {
		probe := newTierProbe(t, tierReplyResponder("high"))
		probe.setComboStrategy(t, tierHighCombo, map[string]any{
			"strategy":            "tier-auto",
			"tierClassifierModel": tierClassifierModel,
			"tierFallback":        "low",
			"tierChildren":        map[string]any{"low": tierLowCombo},
		})
		res := probe.env.Post(t, "/v1/chat/completions",
			endpointBody("/v1/chat/completions", tierParentCombo, "route to a nested selector"))
		if res.Status != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 (body: %s)", res.Status, truncate(res.Body))
		}
		if msg := auditTierDecodeError(t, res).Error.Message; !strings.Contains(msg, "nested") {
			t.Errorf("error message = %q, want it to name the nested selector", msg)
		}
		if got := probe.classifier.Count(); got != 1 {
			t.Errorf("classifier calls = %d, want only the parent's", got)
		}
		requireNoAnswerCalls(t, probe)
	})
}
