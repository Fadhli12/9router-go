//go:build integration

package integration

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"9router/proxy/internal/keikey"
	"9router/proxy/internal/middleware"
)

// admitTierEndpoints is every entry point tier-auto is wired into. A policy
// decision that holds on one lane and not another is the bug these tables
// exist to catch.
var admitTierEndpoints = []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"}

// admitTierSlug makes a key id from an endpoint, so a subtest's key is unique
// in the process-wide auth cache and cannot inherit another case's object.
func admitTierSlug(endpoint string) string {
	return strings.NewReplacer("/", "-", ".", "-").Replace(strings.TrimPrefix(endpoint, "/v1/"))
}

// TestTierAutoClassifierAdmissionOnEveryEndpoint pins the three admission
// answers after the classifier spent tokens: token quota is a 429, a hard
// period budget is a 402, and a soft budget still serves. The refusal must be
// terminal on every protocol, never a silent fallback to another tier.
func TestTierAutoClassifierAdmissionOnEveryEndpoint(t *testing.T) {
	tests := []struct {
		name   string
		want   int
		served bool
		seed   func(t *testing.T, probe *tierProbe, keyID string)
	}{
		{
			name: "token-quota-429", want: http.StatusTooManyRequests,
			seed: func(t *testing.T, probe *tierProbe, keyID string) {
				if err := probe.env.Repo.SetApiKeyBudget(keyID, 95, 0); err != nil {
					t.Fatalf("SetApiKeyBudget: %v", err)
				}
			},
		},
		{
			name: "hard-budget-402", want: http.StatusPaymentRequired,
			seed: func(t *testing.T, probe *tierProbe, keyID string) {
				if err := probe.env.Repo.SetApiKeyPeriodBudget(keyID, 0, 100, "monthly", 0, true); err != nil {
					t.Fatalf("SetApiKeyPeriodBudget: %v", err)
				}
			},
		},
		{
			name: "soft-budget-200", want: http.StatusOK, served: true,
			seed: func(t *testing.T, probe *tierProbe, keyID string) {
				if err := probe.env.Repo.SetApiKeyPeriodBudget(keyID, 0, 100, "monthly", 80, false); err != nil {
					t.Fatalf("SetApiKeyPeriodBudget: %v", err)
				}
			},
		},
	}
	for _, endpoint := range admitTierEndpoints {
		for _, tt := range tests {
			t.Run(endpoint+"/"+tt.name, func(t *testing.T) {
				probe := newTierProbe(t, tierReplyWithUsage("high", 100),
					map[string]any{"tierClassifierMaxChars": 128})
				keyID := "admit-" + tt.name + "-" + admitTierSlug(endpoint)
				plaintext := "sk-" + keyID
				if err := probe.env.Repo.CreateApiKey(keyID, plaintext, tt.name, ""); err != nil {
					t.Fatalf("CreateApiKey: %v", err)
				}
				tt.seed(t, probe, keyID)
				res := probe.env.Post(t, endpoint,
					endpointBody(endpoint, tierParentCombo, "classify then answer"), WithAPIKey(plaintext))
				if res.Status != tt.want {
					t.Fatalf("status = %d, want %d (body: %s)", res.Status, tt.want, truncate(res.Body))
				}
				if !tt.served {
					requireNoAnswerCalls(t, probe)
					if tier := res.Header.Get("X-9Router-Tier"); tier != "" {
						t.Errorf("X-9Router-Tier = %q on a refused turn, want empty: a refusal must not name a route", tier)
					}
					return
				}
				requireTier(t, res, "high", tierHighCombo, "classifier")
				if got := probe.high.Count(); got != 1 {
					t.Errorf("high upstream received %d requests under a soft budget, want 1", got)
				}
			})
		}
	}
}

// TestTierAutoClassifierAccessDeniedIsTerminal403 proves a key allowed the
// parent and the answer children but not the classifier model is refused as a
// permission error before any provider call. Routing a fallback answer here
// would spend the caller's budget on a model they were never authorized for.
func TestTierAutoClassifierAccessDeniedIsTerminal403(t *testing.T) {
	for _, endpoint := range admitTierEndpoints {
		t.Run(endpoint, func(t *testing.T) {
			probe := newTierProbe(t, tierReplyResponder("low"))
			allowed := []string{tierParentCombo, tierLowCombo, tierMediumCombo, tierHighCombo, tierResearch}
			if err := probe.env.Repo.SetAllowedModels(seededKeyID(t, probe.env), allowed); err != nil {
				t.Fatalf("SetAllowedModels: %v", err)
			}
			res := probe.env.Post(t, endpoint,
				endpointBody(endpoint, tierParentCombo, "deny the classifier model"))
			if res.Status != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body: %s)", res.Status, truncate(res.Body))
			}
			if got := probe.classifier.Count(); got != 0 {
				t.Errorf("classifier upstream received %d requests, want 0: the deny is checked before the dial", got)
			}
			requireNoAnswerCalls(t, probe)
			if tier := res.Header.Get("X-9Router-Tier"); tier != "" {
				t.Errorf("X-9Router-Tier = %q on a denied turn, want empty", tier)
			}
			if msg := res.ErrorMessage(t); !strings.Contains(msg, tierClassifierModel) {
				t.Errorf("error message = %q, want it to name the denied classifier %q", msg, tierClassifierModel)
			}
		})
	}
}

// TestTierAutoClassifierProviderExcludedIsTerminal403 is the allowedProviders
// half: the key may use the answer children's providers but not the
// classifier's, so the classifier must be refused before its upstream is
// dialled rather than failing later inside the shared forwarder.
func TestTierAutoClassifierProviderExcludedIsTerminal403(t *testing.T) {
	for _, endpoint := range admitTierEndpoints {
		t.Run(endpoint, func(t *testing.T) {
			probe := newTierProbe(t, tierReplyResponder("low"))
			keyID := seededKeyID(t, probe.env)
			original := ""
			if key, err := probe.env.Repo.GetApiKeyByKey(probe.env.APIKey); err == nil && key != nil && key.AllowedProviders != nil {
				original = *key.AllowedProviders
			}
			if err := probe.env.Repo.UpdateApiKeyAllowedProviders(keyID, "deepseek,openrouter,together,xai"); err != nil {
				t.Fatalf("UpdateApiKeyAllowedProviders: %v", err)
			}
			keikey.DefaultAuthCache().InvalidateByID(keyID)
			middleware.InvalidateApiKeyCache()
			t.Cleanup(func() {
				if err := probe.env.Repo.UpdateApiKeyAllowedProviders(keyID, original); err != nil {
					t.Errorf("restore allowedProviders: %v", err)
				}
				keikey.DefaultAuthCache().InvalidateByID(keyID)
				middleware.InvalidateApiKeyCache()
			})
			res := probe.env.Post(t, endpoint,
				endpointBody(endpoint, tierParentCombo, "exclude the classifier provider"))
			if res.Status != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body: %s)", res.Status, truncate(res.Body))
			}
			if got := probe.classifier.Count(); got != 0 {
				t.Errorf("classifier upstream received %d requests, want 0: groq is excluded", got)
			}
			requireNoAnswerCalls(t, probe)
			if tier := res.Header.Get("X-9Router-Tier"); tier != "" {
				t.Errorf("X-9Router-Tier = %q on a denied turn, want empty", tier)
			}
		})
	}
}

// TestTierAutoPolicyUnavailableIsTerminal503 proves a policy storage failure is
// a typed 503, not a classifier-error fallback.
//
// The failing read is injected by renaming the allowlist table in this Env's
// private database. It surfaces on the entry-point access check because the
// request-scoped allowlist memo then serves the classifier from that same
// failed read; a classifier-only injection is not reachable end to end without
// a production hook, and the terminal contract is the same one either way.
func TestTierAutoPolicyUnavailableIsTerminal503(t *testing.T) {
	probe := newTierProbe(t, tierReplyResponder("low"))
	if _, err := probe.env.Repo.RawDB().Exec(
		`ALTER TABLE api_key_model_access RENAME TO api_key_model_access_unavailable`); err != nil {
		t.Fatalf("rename allowlist table: %v", err)
	}
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, "policy read fails"))
	if res.Status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body: %s)", res.Status, truncate(res.Body))
	}
	if !strings.Contains(string(res.Body), "policy_unavailable") {
		t.Errorf("body = %s, want the policy_unavailable code", truncate(res.Body))
	}
	if got := probe.classifier.Count(); got != 0 {
		t.Errorf("classifier upstream received %d requests, want 0", got)
	}
	requireNoAnswerCalls(t, probe)
}

// admitTierClosedClassifier accepts the request and drops the connection, the
// transport failure a classifier can hit after its slot was reserved.
func admitTierClosedClassifier(w http.ResponseWriter, _ *http.Request) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		return
	}
	_ = conn.Close()
}

// TestTierAutoClassifierTransportFailureNamesMediumBounded proves a classifier
// transport failure still ends on the named medium fallback, promptly, and
// without touching another tier pool.
func TestTierAutoClassifierTransportFailureNamesMediumBounded(t *testing.T) {
	probe := newTierProbe(t, admitTierClosedClassifier)
	start := time.Now()
	res := probe.env.Post(t, "/v1/chat/completions",
		endpointBody("/v1/chat/completions", tierParentCombo, "classifier transport dies"))
	elapsed := time.Since(start)
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the named fallback (body: %s)", res.Status, truncate(res.Body))
	}
	requireTier(t, res, "medium", tierMediumCombo, "classifier-error")
	if elapsed > 5*time.Second {
		t.Errorf("request took %s, want a bounded classifier failure", elapsed)
	}
	if got := probe.classifier.Count(); got == 0 {
		t.Error("classifier upstream received no request; the transport failure was not exercised")
	}
	if got := probe.medium.Count(); got != 1 {
		t.Errorf("medium fallback upstream received %d requests, want 1", got)
	}
	for name, up := range map[string]*Upstream{
		"low": probe.low, "high": probe.high, "research": probe.research,
	} {
		if got := up.Count(); got != 0 {
			t.Errorf("%s upstream received %d requests after a classifier failure, want 0", name, got)
		}
	}
}

// TestTierAutoClassifierCancellationOnEveryEndpoint cancels the client while
// the classifier is in flight: the handler must unwind on every protocol and
// must not start a fallback tier.
func TestTierAutoClassifierCancellationOnEveryEndpoint(t *testing.T) {
	for _, endpoint := range admitTierEndpoints {
		t.Run(endpoint, func(t *testing.T) {
			started := make(chan struct{})
			finished := make(chan struct{})
			var startOnce, finishOnce sync.Once
			classifier := func(_ http.ResponseWriter, r *http.Request) {
				startOnce.Do(func() { close(started) })
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
				finishOnce.Do(func() { close(finished) })
			}
			probe := newTierProbe(t, classifier)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				_, err := probe.doRaw(ctx, endpoint,
					endpointBody(endpoint, tierParentCombo, "cancel this turn"))
				done <- err
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("classifier request never started")
			}
			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("request succeeded after cancellation")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("canceled request hung")
			}
			select {
			case <-finished:
			case <-time.After(2 * time.Second):
				t.Fatal("classifier handler hung after cancellation")
			}
			requireNoAnswerCalls(t, probe)
		})
	}
}
