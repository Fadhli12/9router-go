package middleware

import (
	"context"
	"errors"

	"9router/proxy/internal/budget"
)

// CallerSpendState is the admission-time baseline for one request. It is
// captured once by RequireRateLimit and never re-read from the async usage
// ledger: a classifier sub-call spends inside the same request, and re-reading
// the ledger would either miss that spend (it is not written yet) or count it
// twice (once in the row, once in the local delta).
type CallerSpendState struct {
	Limits Limits

	// QuotaUsed is the lifetime token usage read when the request was admitted.
	QuotaUsed  int
	QuotaKnown bool

	// BudgetSpend is the period spend read when the request was admitted.
	BudgetSpend budget.Spend
	BudgetKnown bool
}

// ErrCallerBudget is the sentinel every local-spend refusal wraps.
var ErrCallerBudget = errors.New("caller budget exhausted")

// CallerBudgetRefusal names the axis that refused. It is a typed error so a
// caller can answer 429 for a quota/rate axis and 402 for a spend budget, and
// so tier routing never mistakes it for a classifier failure and falls back to
// a different tier.
type CallerBudgetRefusal struct {
	Axis string
}

func (e *CallerBudgetRefusal) Error() string { return "caller budget exhausted on " + e.Axis }

func (e *CallerBudgetRefusal) Is(target error) bool { return target == ErrCallerBudget }

type callerSpendKey struct{}

func withCallerSpendState(ctx context.Context, state *CallerSpendState) context.Context {
	return context.WithValue(ctx, callerSpendKey{}, state)
}

// CallerSpendStateFrom returns the admission-time baseline, or nil for a
// request that did not pass the rate-limit middleware.
func CallerSpendStateFrom(ctx context.Context) *CallerSpendState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(callerSpendKey{}).(*CallerSpendState)
	return state
}

// AdmitLocalSpend checks an in-request spend (the classifier) plus the final
// call's expected prompt against the baselines captured at admission. It uses
// the same Limits the middleware enforced, so it cannot disagree with them.
func (s *CallerSpendState) AdmitLocalSpend(additionalTokens, additionalCostMicros int64, finalEstimate int) error {
	if s == nil {
		return nil
	}
	if s.Limits.TokenQuota > 0 && s.QuotaKnown {
		if int64(s.QuotaUsed)+additionalTokens+int64(finalEstimate) > int64(s.Limits.TokenQuota) {
			return &CallerBudgetRefusal{Axis: "token_quota"}
		}
	}
	b := s.Limits.Budget
	if !b.Armed() || !s.BudgetKnown {
		return nil
	}
	// Budget.Check refuses only when the ceiling has a hard cutoff; a soft
	// budget merely warns. Keep that distinction here instead of upgrading a
	// soft ceiling into a hard refusal just because the spend is local.
	// >= matches budget.Check's own hard-cutoff test: reaching the ceiling
	// refuses, it does not wait for the next request to cross it.
	if b.LimitTokens > 0 && b.HardCutoff &&
		s.BudgetSpend.Tokens+additionalTokens+int64(finalEstimate) >= b.LimitTokens {
		return &CallerBudgetRefusal{Axis: "budget_tokens"}
	}
	if b.LimitMicros > 0 && b.HardCutoff &&
		s.BudgetSpend.Micros+additionalCostMicros >= b.LimitMicros {
		return &CallerBudgetRefusal{Axis: "budget_cost"}
	}
	return nil
}

// HasHardCostBudget reports whether an unpriceable classifier call must be
// refused instead of guessed: a hard dollar ceiling with no known cost has no
// safe admission.
func (s *CallerSpendState) HasHardCostBudget() bool {
	return s != nil && s.Limits.Budget.LimitMicros > 0 && s.Limits.Budget.HardCutoff
}
