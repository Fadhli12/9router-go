//go:build integration

package integration

import (
	"net/http"
	"testing"

	"9router/proxy/internal/db"
	"9router/proxy/internal/keikey"
	"9router/proxy/internal/middleware"
)

// TestEnvsDoNotShareAuthCache pins the isolation the harness promises: each Env
// is a separate gateway with its own database, so a row cached while serving
// one fixture must never authenticate a request in the next.
//
// The auth cache is process-wide and keyed by the client key's lookup hash, not
// by the database. Two Envs seeded with the same plaintext key therefore share
// one cached *models.APIKey, and a test that arms a period budget on its key
// poisons every later fixture with that ceiling. That is the exact shape of the
// cascade this test reproduces: arm a ceiling in the first Env, warm the cache,
// then assert the second Env still serves traffic.
func TestEnvsDoNotShareAuthCache(t *testing.T) {
	first := newEnv(t)
	firstKeyID := seededKeyID(t, first)
	if err := first.Repo.SetApiKeyPeriodBudget(firstKeyID, 0, 1, "monthly", 0, true); err != nil {
		t.Fatalf("SetApiKeyPeriodBudget: %v", err)
	}
	// The same invalidation a dashboard mutation performs. Without it the
	// request below authenticates from the pre-budget row and the cache never
	// holds the armed ceiling this test needs it to hold.
	middleware.InvalidateApiKeyCache()
	keikey.DefaultAuthCache().InvalidateByID(firstKeyID)
	if res := first.Get(t, "/v1/files"); res.Status != http.StatusOK {
		t.Fatalf("first Env request status = %d, want 200: %s", res.Status, truncate(res.Body))
	}

	second := newEnv(t)
	// Spend on the second Env's own ledger. With the first Env's ceiling cached
	// under the same key the next request is refused; with isolated keys it is
	// admitted because the second Env has no budget armed.
	if err := second.Repo.WriteUsageBundle(db.UsageBundleWrite{
		Provider:       "openai",
		Model:          "gpt-4o",
		APIKey:         second.APIKey,
		PromptTokens:   5,
		CompletionTkns: 5,
		Cost:           0.0001,
		Status:         "success",
	}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
	if res := second.Get(t, "/v1/files"); res.Status != http.StatusOK {
		t.Fatalf("second Env request status = %d, want 200 - a cached row from another Env's database leaked: %s",
			res.Status, truncate(res.Body))
	}
}
