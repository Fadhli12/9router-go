package middleware

// The token bucket: the TPM charge, its settlement against the real usage and
// the retry delay a refused charge reports.

import (
	"context"
	"time"

	"9router/proxy/internal/models"
)

// SettleTokenUsage reconciles a reservation against what the turn actually cost.
//
// The pre-dispatch charge is an estimate read off the request body; the real
// cost is only known once the response has been metered. Without this the bucket
// drifts in one direction forever: an over-estimate permanently starves a key
// that is well inside its budget, and an under-estimate lets it spend past the
// very limit that exists to bound it.
//
// Only an under-estimate is corrected. Refunding the surplus would let a client
// bank credit by over-stating its prompt, which is precisely what a token limit
// has to resist.
func (rl *RateLimiter) SettleTokenUsage(keyID string, tpm, reserved, actual int) {
	if tpm <= 0 || keyID == "" || actual <= reserved {
		return
	}

	rl.mu.Lock()
	defer rl.mu.Unlock()
	bucket, exists := rl.tokens[keyID]
	if !exists {
		return
	}
	bucket.tokens -= float64(actual - reserved)
	if bucket.tokens < 0 {
		bucket.tokens = 0
	}
}

// RefundTPM gives back a token-bucket charge that was taken for a request the
// queue then refused.
//
// This is NOT SettleTokenUsage: settle only corrects an under-estimate and
// never refunds, precisely so a client cannot bank credit by over-stating a
// prompt. Here the request was never dispatched, so the charge is not a spend at
// all and the full amount comes back. The refund is capped at the bucket's own
// limit so a refund can never create more headroom than the key was ever given.
func (rl *RateLimiter) RefundTPM(keyID string, tpm, amount int) {
	if tpm <= 0 || keyID == "" || amount <= 0 {
		return
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	bucket, exists := rl.tokens[keyID]
	if !exists {
		return
	}
	bucket.tokens += float64(amount)
	if bucket.tokens > float64(tpm) {
		bucket.tokens = float64(tpm)
	}
}

// windowRetryAfter reports how long until the axis that refused has room. It is
// computed against that axis's own window: a request refused by the daily
// ceiling must not be told to retry in a minute, which the minute window would
// answer even though it is not what blocked.
func (rl *RateLimiter) windowRetryAfter(keyID string, spans []windowSpan, axis string) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	list, exists := rl.windows[keyID]
	if !exists || len(list.stamps) == 0 {
		return 1
	}
	length := rl.window
	for _, span := range spans {
		if span.axis == axis {
			length = span.length
			break
		}
	}
	now := time.Now()
	cutoff := now.Add(-length)
	var oldest time.Time
	for _, t := range list.stamps {
		if t.After(cutoff) && (oldest.IsZero() || t.Before(oldest)) {
			oldest = t
		}
	}
	if oldest.IsZero() {
		return 1
	}
	retryAfter := oldest.Add(length).Sub(now)
	if retryAfter < 0 {
		retryAfter = 0
	}
	return int(retryAfter.Seconds()) + 1
}

func (rl *RateLimiter) checkTPM(keyID string, tpm int, tokens int, now time.Time) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	bucket := rl.refillTPMLocked(keyID, tpm, now)
	if bucket.tokens < float64(tokens) {
		return false
	}

	bucket.tokens -= float64(tokens)
	return true
}

// refillTPMLocked returns the key's token bucket at now, creating it full and
// applying the continuous refill. The caller holds rl.mu.
func (rl *RateLimiter) refillTPMLocked(keyID string, tpm int, now time.Time) *tokenBucket {
	bucket, exists := rl.tokens[keyID]
	if !exists {
		bucket = &tokenBucket{
			tokens:     float64(tpm),
			lastRefill: now,
		}
		rl.tokens[keyID] = bucket
	}
	elapsed := now.Sub(bucket.lastRefill).Seconds()
	if elapsed > 0 {
		refillRate := float64(tpm) / rl.window.Seconds()
		bucket.tokens += elapsed * refillRate
		if bucket.tokens > float64(tpm) {
			bucket.tokens = float64(tpm)
		}
		bucket.lastRefill = now
	}
	return bucket
}

// ReserveClassifierTPM charges one classifier sub-call against the key's token
// bucket only. It deliberately does not call Acquire: the request already holds
// its RPM/concurrency slot, and asking for a second one on a key capped at
// concurrency 1 would deadlock the very request that owns the slot.
//
// The returned settle function reconciles an under-estimate with the real
// classifier usage. A refused reservation means the classifier must not run;
// the caller must surface a typed budget refusal, never a tier fallback.
func (rl *RateLimiter) ReserveClassifierTPM(ctx context.Context, d Defaults, key *models.APIKey, tokens int) (func(actual int), bool) {
	noop := func(int) {}
	if rl == nil || key == nil || tokens <= 0 {
		return noop, true
	}
	limit := rl.EffectiveTPM(ctx, d, key)
	if limit <= 0 {
		return noop, true
	}
	if allowed, _, _ := rl.checkTPMOnly(key.ID, limit, tokens); !allowed {
		return nil, false
	}
	return func(actual int) { rl.SettleTokenUsage(key.ID, limit, tokens, actual) }, true
}

// TPMHeadroom reports the tokens left in the key's bucket after refill. It
// never charges. A key with no TPM limit reports a large sentinel so a caller
// can treat "not armed" as unlimited.
func (rl *RateLimiter) TPMHeadroom(ctx context.Context, d Defaults, key *models.APIKey) int {
	if rl == nil || key == nil {
		return int(^uint(0) >> 1)
	}
	limit := rl.EffectiveTPM(ctx, d, key)
	if limit <= 0 {
		return int(^uint(0) >> 1)
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	bucket := rl.refillTPMLocked(key.ID, limit, time.Now())
	return int(bucket.tokens)
}

func (rl *RateLimiter) tpmRetryAfter(keyID string, tpm int, tokens int) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	bucket, exists := rl.tokens[keyID]
	if !exists {
		return 1
	}

	deficit := float64(tokens) - bucket.tokens
	if deficit <= 0 {
		return 1
	}

	refillRate := float64(tpm) / rl.window.Seconds()
	retryAfter := deficit / refillRate
	return int(retryAfter) + 1
}
