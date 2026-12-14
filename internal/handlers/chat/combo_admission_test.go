package chat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAdmitComboDispatchChargesRefusal pins the shared admission gate: the
// first dispatch is admitted and charged, the one at the ceiling is withheld
// and charged too, so a refused request cannot be retried into the window.
func TestAdmitComboDispatchChargesRefusal(t *testing.T) {
	repo := budgetComboDB(t, `"cheap":{"budgetCalls":1}`)
	h := &ChatHandler{Repo: repo}

	if !h.admitComboDispatch(context.Background(), "cheap") {
		t.Fatal("first dispatch must be admitted: ceiling is 1")
	}
	if h.admitComboDispatch(context.Background(), "cheap") {
		t.Fatal("second dispatch must be withheld at the ceiling")
	}
	if h.admitComboDispatch(context.Background(), "cheap") {
		t.Fatal("the withheld dispatch must stay charged: a retry cannot beat the cap")
	}
}

// TestRejectTierBudgetOnlyRefusesSelectedChild pins the difference between an
// ordinary combo and a tier-selected child at their call ceiling: the ordinary
// combo keeps the documented degrade-to-first-member path, while the selected
// child is terminal because serving any member but the chosen one escapes the
// tier decision.
func TestRejectTierBudgetOnlyRefusesSelectedChild(t *testing.T) {
	t.Run("ordinary combo degrades", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if rejectTierBudget(rec, &ModelInfo{Strategy: "fallback"}) {
			t.Fatal("an ordinary combo must keep the degrade path")
		}
		if rec.Body.Len() != 0 {
			t.Errorf("ordinary combo wrote a refusal body: %s", rec.Body.String())
		}
	})

	t.Run("tier child is terminal", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if !rejectTierBudget(rec, &ModelInfo{Strategy: "fallback", RoutingCombo: "tier-low"}) {
			t.Fatal("a tier-selected child must be refused at its ceiling")
		}
		if rec.Code != http.StatusTooManyRequests {
			t.Errorf("status = %d, want 429", rec.Code)
		}
		if body := rec.Body.String(); !strings.Contains(body, "insufficient_quota") || !strings.Contains(body, "tier-low") {
			t.Errorf("body = %q, want the quota code naming the child", body)
		}
	})
}

// TestRejectTierFusionOnlyRefusesSelectedChild pins the boundary of the fusion
// refusal: an ordinary fusion combo keeps its behavior, while a fusion child
// chosen by tier-auto is refused explicitly instead of running without the
// child's custom prompt, timeout and budget.
func TestRejectTierFusionOnlyRefusesSelectedChild(t *testing.T) {
	t.Run("ordinary fusion untouched", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if rejectTierFusion(rec, &ModelInfo{Strategy: "fusion"}) {
			t.Fatal("ordinary fusion must not be refused")
		}
		if rec.Body.Len() != 0 {
			t.Errorf("ordinary fusion wrote a refusal body: %s", rec.Body.String())
		}
	})

	t.Run("selected tier-auto child refused", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if !rejectTierFusion(rec, &ModelInfo{Strategy: "fusion", RoutingCombo: "tier-low"}) {
			t.Fatal("a fusion child selected by tier-auto must be refused")
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rec.Code)
		}
	})
}
