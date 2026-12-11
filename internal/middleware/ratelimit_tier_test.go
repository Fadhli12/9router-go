package middleware

import (
	"context"
	"errors"
	"testing"
	"time"

	"9router/proxy/internal/budget"
	"9router/proxy/internal/models"
)

// TestTierClassifierSettlementIsMasked pins that a classifier sub-call cannot
// reach the caller's reservation or settle hook. Its spend is charged
// independently by ReserveClassifierTPM instead.
func TestTierClassifierSettlementIsMasked(t *testing.T) {
	base := withReservedTokens(context.Background(), 10)
	settled := false
	base = WithTokenSettler(base, func(int) { settled = true })

	masked := WithTokenSettlementMasked(base)
	if _, ok := ReservedTokensFromContext(masked); ok {
		t.Fatal("masked context still exposes the caller's TPM reservation")
	}
	SettleTokenUsageFromContext(masked, 50)
	if settled {
		t.Fatal("classifier sub-call settled the caller's reservation")
	}
}

// TestClassifierReservationChargesRealBucket is the real bucket assertion for
// reserved=10, classifier=50, answer=20: the classifier is charged on its own,
// and the answer's later settlement against the untouched 10 reservation adds
// only its under-estimate. Total bucket spend is 70, not the old clamped 30.
func TestClassifierReservationChargesRealBucket(t *testing.T) {
	rl := NewRateLimiter(time.Minute)
	key := &models.APIKey{ID: "key-1"}
	rl.tokens[key.ID] = &tokenBucket{tokens: 100, lastRefill: time.Now()}
	defaults := func(context.Context) Limits { return Limits{TPM: 1000} }

	// The parent request was admitted first: its 10-token reservation is already
	// out of the bucket.
	if !rl.checkTPM(key.ID, 1000, 10, time.Now()) {
		t.Fatal("parent reservation was refused with a full bucket")
	}
	settle, ok := rl.ReserveClassifierTPM(context.Background(), defaults, key, 50)
	if !ok {
		t.Fatal("classifier reservation was refused with headroom")
	}
	// The bucket refills continuously, so a strict float equality is flaky.
	// Assert the deterministic semantics with a tiny bounded tolerance: the
	// reservation really charged 50, not 0 and not more.
	if got := rl.tokens[key.ID].tokens; got > 40.5 || got < 39.5 {
		t.Fatalf("bucket after classifier reservation = %v, want ~40 (100-10-50)", got)
	}
	settle(50)

	// The answer's normal settler still sees the original 10 reservation and
	// corrects only its under-estimate.
	rl.SettleTokenUsage(key.ID, 1000, 10, 20)
	if got := rl.tokens[key.ID].tokens; got > 30.5 || got < 29.5 {
		t.Fatalf("bucket after answer = %v, want ~30 (100-10-50-10)", got)
	}
}

// TestCallerSpendAdmissionUsesAdmissionBaseline pins the post-classifier gate:
// baseline+local spend+final estimate is checked against the same Limits, with
// no async ledger re-read.
func TestCallerSpendAdmissionUsesAdmissionBaseline(t *testing.T) {
	state := &CallerSpendState{
		Limits:     Limits{TokenQuota: 100},
		QuotaUsed:  80,
		QuotaKnown: true,
	}
	if err := state.AdmitLocalSpend(10, 0, 20); !errors.Is(err, ErrCallerBudget) {
		t.Fatalf("admission error = %v, want ErrCallerBudget", err)
	}
	if err := state.AdmitLocalSpend(5, 0, 10); err != nil {
		t.Fatalf("within-budget admission refused: %v", err)
	}

	budgetState := &CallerSpendState{
		Limits:      Limits{Budget: budget.Limits{LimitTokens: 100, HardCutoff: true}},
		BudgetSpend: budget.Spend{Tokens: 90},
		BudgetKnown: true,
	}
	if err := budgetState.AdmitLocalSpend(5, 0, 10); !errors.Is(err, ErrCallerBudget) {
		t.Fatalf("hard budget admission error = %v, want ErrCallerBudget", err)
	}
	if err := budgetState.AdmitLocalSpend(1, 0, 5); err != nil {
		t.Fatalf("within-budget spend refused: %v", err)
	}

	soft := &CallerSpendState{
		Limits:      Limits{Budget: budget.Limits{LimitTokens: 100}},
		BudgetSpend: budget.Spend{Tokens: 99},
		BudgetKnown: true,
	}
	if err := soft.AdmitLocalSpend(5, 0, 10); err != nil {
		t.Fatalf("soft budget became a hard refusal: %v", err)
	}

	costState := &CallerSpendState{
		Limits:      Limits{Budget: budget.Limits{LimitMicros: 1000, HardCutoff: true}},
		BudgetSpend: budget.Spend{Micros: 900},
		BudgetKnown: true,
	}
	if err := costState.AdmitLocalSpend(0, 200, 0); !errors.Is(err, ErrCallerBudget) {
		t.Fatalf("cost admission error = %v, want ErrCallerBudget", err)
	}
	// Exact equality is the ceiling, matching budget.Check's >= semantics.
	if err := costState.AdmitLocalSpend(0, 100, 0); !errors.Is(err, ErrCallerBudget) {
		t.Fatalf("exact-ceiling cost admission error = %v, want ErrCallerBudget", err)
	}
	if !costState.HasHardCostBudget() {
		t.Fatal("hard cost budget not reported")
	}
	costSoft := &CallerSpendState{
		Limits:      Limits{Budget: budget.Limits{LimitMicros: 1000}},
		BudgetSpend: budget.Spend{Micros: 900},
		BudgetKnown: true,
	}
	if err := costSoft.AdmitLocalSpend(0, 200, 0); err != nil {
		t.Fatalf("soft cost budget became a hard refusal: %v", err)
	}
}
