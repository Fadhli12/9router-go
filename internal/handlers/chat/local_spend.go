package chat

import "context"

// localSpend is request-local, typed spend recorded synchronously by the
// canonical usage path. It exists for in-request sub-calls (the tier classifier)
// whose spend must be admitted before the async usage ledger can possibly see
// it. The pointer is handed out by withLocalSpend and filled by noteLocalSpend;
// no global state is involved.
type localSpend struct {
	Tokens     int
	CostMicros int64
}

type localSpendKey struct{}

func withLocalSpend(ctx context.Context) (context.Context, *localSpend) {
	spend := &localSpend{}
	return context.WithValue(ctx, localSpendKey{}, spend), spend
}

// noteLocalSpend records one metered answer. It is called from logUsage after
// the token total and cost are computed and before the row is enqueued, so a
// caller observes exactly what the ledger will later record.
func noteLocalSpend(ctx context.Context, tokens int, costMicros int64) {
	if ctx == nil || (tokens <= 0 && costMicros <= 0) {
		return
	}
	spend, _ := ctx.Value(localSpendKey{}).(*localSpend)
	if spend == nil {
		return
	}
	spend.Tokens += tokens
	spend.CostMicros += costMicros
}
