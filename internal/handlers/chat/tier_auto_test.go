package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/middleware"
	"9router/proxy/internal/models"
)

// newTierAutoHandler builds a chat handler over a real in-memory repository, so
// the tier mapping is read through the same settings parser production uses.
func newTierAutoHandler(t *testing.T) (*ChatHandler, *db.Repo) {
	t.Helper()
	database, cleanup := setupChatTestDB(t)
	t.Cleanup(cleanup)
	repo := db.NewRepo(database)
	return &ChatHandler{Repo: repo}, repo
}

// seedTierCombo inserts one combo row. Strategy comes from the settings map,
// exactly like production (GetComboByName resolves it there).
func seedTierCombo(t *testing.T, repo *db.Repo, name string, models []string) {
	t.Helper()
	raw, err := json.Marshal(models)
	if err != nil {
		t.Fatalf("marshal models for %s: %v", name, err)
	}
	if err := repo.CreateCombo("id-"+name, name, "chat", string(raw), "", ""); err != nil {
		t.Fatalf("CreateCombo %s: %v", name, err)
	}
}

func tierAutoSettings() map[string]any {
	child := func(strategy string) map[string]any {
		if strategy == "" {
			return map[string]any{}
		}
		return map[string]any{"strategy": strategy}
	}
	return map[string]any{
		"comboStrategies": map[string]any{
			"tier-parent": map[string]any{
				"strategy":            "tier-auto",
				"tierClassifierModel": "fake/classifier",
				"tierChildren": map[string]any{
					"low":      "tier-low",
					"medium":   "tier-medium",
					"high":     "tier-high",
					"research": "tier-research",
				},
			},
			"tier-low":      child("round-robin"),
			"tier-medium":   child("round-robin"),
			"tier-high":     child("round-robin"),
			"tier-research": child("round-robin"),
		},
	}
}

func seedTierTree(t *testing.T, repo *db.Repo) {
	t.Helper()
	seedTierCombo(t, repo, "tier-parent", []string{"tier-low", "tier-medium", "tier-high", "tier-research"})
	seedTierCombo(t, repo, "tier-low", []string{"fake/low-a"})
	seedTierCombo(t, repo, "tier-medium", []string{"fake/medium-a"})
	seedTierCombo(t, repo, "tier-high", []string{"fake/high-a", "fake/high-b"})
	seedTierCombo(t, repo, "tier-research", []string{"fake/research-a"})
	if err := repo.UpdateSettingsRaw(tierAutoSettings()); err != nil {
		t.Fatalf("UpdateSettingsRaw: %v", err)
	}
}

// withTierClassifier replaces the classifier for one test and restores it.
func withTierClassifier(t *testing.T, fn tierClassifierFunc) {
	t.Helper()
	prev := tierClassifier
	tierClassifier = fn
	t.Cleanup(func() { tierClassifier = prev })
}

func TestTierAutoRoutesOnlyTheSelectedChild(t *testing.T) {
	tests := []struct {
		name       string
		reply      tierName
		wantTier   tierName
		wantCombo  string
		wantModels []string
	}{
		{"low", tierLow, tierLow, "tier-low", []string{"fake/low-a"}},
		{"medium", tierMedium, tierMedium, "tier-medium", []string{"fake/medium-a"}},
		{"high", tierHigh, tierHigh, "tier-high", []string{"fake/high-a", "fake/high-b"}},
		{"research", tierResearch, tierResearch, "tier-research", []string{"fake/research-a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, repo := newTierAutoHandler(t)
			seedTierTree(t, repo)
			withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
				return tt.reply, tierUsage{}, nil
			})
			ctx := withRequestMemos(context.Background())
			parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
			if err != nil {
				t.Fatalf("resolve parent: %v", err)
			}
			_, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent,
				[]byte(`{"messages":[{"role":"user","content":"route me"}]}`))
			if err != nil {
				t.Fatalf("applyTierAutoRouting: %v", err)
			}
			if out.Decision.Tier != tt.wantTier || out.Info.RoutingCombo != tt.wantCombo {
				t.Fatalf("decision = %+v, info.RoutingCombo = %q; want tier %q child %q",
					out.Decision, out.Info.RoutingCombo, tt.wantTier, tt.wantCombo)
			}
			if len(out.Info.ComboModels) != len(tt.wantModels) {
				t.Fatalf("ComboModels = %v, want %v", out.Info.ComboModels, tt.wantModels)
			}
			for i, want := range tt.wantModels {
				if out.Info.ComboModels[i] != want {
					t.Errorf("ComboModels[%d] = %q, want %q", i, out.Info.ComboModels[i], want)
				}
			}
		})
	}
}

func TestTierAutoResearchNeverLeaksIntoCodingTiers(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierTree(t, repo)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return tierResearch, tierUsage{}, nil
	})
	ctx := withRequestMemos(context.Background())
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	_, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent,
		[]byte(`{"messages":[{"role":"user","content":"design the migration"}]}`))
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	for _, m := range out.Info.ComboModels {
		if strings.Contains(m, "high") || strings.Contains(m, "medium") || strings.Contains(m, "low") {
			t.Errorf("research route carried a coding model: %v", out.Info.ComboModels)
		}
	}
}

func TestTierAutoClassifierFailureUsesNamedMedium(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierTree(t, repo)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return "", tierUsage{}, errors.New("classifier unavailable")
	})
	ctx := withRequestMemos(context.Background())
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	_, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, []byte(`{"messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Decision.Tier != tierMedium || out.Info.RoutingCombo != "tier-medium" {
		t.Fatalf("failure route = %+v child %q, want medium/tier-medium", out.Decision, out.Info.RoutingCombo)
	}
	if out.Decision.Reason != tierReasonClassifierError {
		t.Errorf("reason = %q, want %q", out.Decision.Reason, tierReasonClassifierError)
	}
}

func TestTierAutoUnknownTierUsesNamedMedium(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierTree(t, repo)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return tierName("warp-speed"), tierUsage{}, nil
	})
	ctx := withRequestMemos(context.Background())
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	_, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, []byte(`{"messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Decision.Tier != tierMedium || out.Decision.Reason != tierReasonUnknown {
		t.Fatalf("unknown tier route = %+v, want medium/unknown", out.Decision)
	}
}

func TestTierAutoClientCancellationPropagates(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierTree(t, repo)
	ctx, cancel := context.WithCancel(withRequestMemos(context.Background()))
	cancel()
	withTierClassifier(t, func(ctx context.Context, _ string, _ []byte, _ int) (tierName, tierUsage, error) {
		return "", tierUsage{}, ctx.Err()
	})
	parent, err := h.resolveModelForRequest(context.Background(), providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	if _, _, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, []byte(`{"messages":[{"role":"user","content":"x"}]}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v, want context.Canceled", err)
	}
}

func TestTierAutoClassifierTimeoutFallsBackNotCancels(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierTree(t, repo)
	withTierClassifier(t, func(ctx context.Context, _ string, _ []byte, _ int) (tierName, tierUsage, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("classifier context has no deadline")
		}
		<-ctx.Done()
		return "", tierUsage{}, ctx.Err()
	})
	ctx := withRequestMemos(context.Background())
	// A short timeout on the request's own settings path is not reachable from
	// this test, so drive the bounded classifier directly with a 5ms budget.
	cfg, ok := h.tierPlanFor(ctx, "tier-parent")
	if !ok {
		t.Fatal("tier plan not found")
	}
	cfg.Timeout = 5 * time.Millisecond
	decision, err := h.decideTier(ctx, cfg, []byte(`{"messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatalf("decideTier: %v", err)
	}
	if decision.Tier != tierMedium || decision.Reason != tierReasonClassifierError {
		t.Fatalf("timeout decision = %+v, want medium/classifier-error", decision)
	}
}

func TestTierAutoChildStrategyAndRotationSurvive(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierTree(t, repo)
	withTierClassifier(t, func(context.Context, string, []byte, int) (tierName, tierUsage, error) {
		return tierHigh, tierUsage{}, nil
	})
	ctx := withRequestMemos(context.Background())
	parent, err := h.resolveModelForRequest(ctx, providerPreferences{}, "tier-parent")
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	_, out, err := h.applyTierAutoRouting(ctx, providerPreferences{}, "tier-parent", parent, []byte(`{"messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatalf("applyTierAutoRouting: %v", err)
	}
	if out.Info.Strategy != "round-robin" {
		t.Fatalf("child strategy = %q, want round-robin", out.Info.Strategy)
	}
	first := h.applyComboStrategyForConversation(ctx, out.Info.Strategy, out.Info.ComboModels, out.Info.RoutingCombo, 1, true, "", out.Info.ComboModels)
	second := h.applyComboStrategyForConversation(ctx, out.Info.Strategy, out.Info.ComboModels, out.Info.RoutingCombo, 1, true, "", out.Info.ComboModels)
	if first[0] == second[0] {
		t.Fatalf("child round-robin did not rotate: %v then %v", first, second)
	}
}

func TestTierAutoExistingNestedComboStillFlattens(t *testing.T) {
	h, repo := newTierAutoHandler(t)
	seedTierCombo(t, repo, "inner", []string{"fake/a", "fake/b"})
	seedTierCombo(t, repo, "outer", []string{"inner"})
	ctx := withRequestMemos(context.Background())
	info, err := h.resolveModelForRequest(ctx, providerPreferences{}, "outer")
	if err != nil {
		t.Fatalf("resolve outer: %v", err)
	}
	if len(info.ComboModels) != 2 || info.Strategy != "fallback" || info.RoutingCombo != "" {
		t.Fatalf("existing nested combo changed: models=%v strategy=%q routingCombo=%q", info.ComboModels, info.Strategy, info.RoutingCombo)
	}
}

func TestTierContextKeepsLatestUserIntentAndDropsToolOutput(t *testing.T) {
	body := []byte(`{
		"system":"secret system prompt",
		"messages":[
			{"role":"user","content":"first user ask"},
			{"role":"assistant","content":"assistant reply"},
			{"role":"tool","content":"TOOL OUTPUT SHOULD NOT APPEAR"},
			{"role":"user","content":[{"type":"tool_result","content":"TOOL RESULT SHOULD NOT APPEAR"},{"type":"text","text":"latest real intent"}]}
		],
		"tools":[{"name":"x"}]
	}`)
	got := tierContextForClassifier(body, 400)
	for _, want := range []string{"first user ask", "latest real intent"} {
		if !strings.Contains(got, want) {
			t.Errorf("context %q lacks %q", got, want)
		}
	}
	for _, banned := range []string{"TOOL OUTPUT", "TOOL RESULT", "assistant reply", "secret system prompt", `"tools"`} {
		if strings.Contains(got, banned) {
			t.Errorf("context %q carries %q", got, banned)
		}
	}
}

func TestTierContextBoundedKeepsLatestHeadAndTail(t *testing.T) {
	latest := "OPENING INTENT " + strings.Repeat("middle ", 100) + "END ASK"
	body := []byte(`{"messages":[
		{"role":"user","content":"` + strings.Repeat("old ", 100) + `"},
		{"role":"user","content":"` + latest + `"}
	]}`)
	got := tierContextForClassifier(body, minTierClassifierMaxChars)
	if len(got) > minTierClassifierMaxChars {
		t.Fatalf("context is %d bytes, want <= %d", len(got), minTierClassifierMaxChars)
	}
	for _, want := range []string{"OPENING INTENT", "END ASK"} {
		if !strings.Contains(got, want) {
			t.Errorf("bounded context dropped %q: %q", want, got)
		}
	}
	if !utf8.ValidString(got) {
		t.Errorf("bounded context split a UTF-8 sequence: %q", got)
	}
}

func TestTierContextBoundedUnicodeKeepsLatestTail(t *testing.T) {
	latest := strings.Repeat("日本語", 100) + "終わりの依頼"
	body := []byte(`{"messages":[{"role":"user","content":"` + latest + `"}]}`)
	got := tierContextForClassifier(body, minTierClassifierMaxChars)
	if len(got) > minTierClassifierMaxChars {
		t.Fatalf("context is %d bytes, want <= %d", len(got), minTierClassifierMaxChars)
	}
	if !strings.Contains(got, "終わりの依頼") {
		t.Errorf("bounded context dropped the Unicode tail ask: %q", got)
	}
	if !utf8.ValidString(got) {
		t.Errorf("bounded context split a UTF-8 sequence: %q", got)
	}
}

func TestTierClassifierUsageNeverZeroTokensForARanCall(t *testing.T) {
	// No usage in the reply and no observer: the conservative estimate still
	// gives the budget gate a non-zero token figure.
	got := tierClassifierUsage(nil, nil, "classify this request", "unknown", "unknown")
	if got.Tokens <= 0 {
		t.Fatalf("usage = %+v, want positive conservative tokens", got)
	}
	// The observer is canonical when it reported more than the reply parse.
	spend := &localSpend{Tokens: 42, CostMicros: 1234}
	got = tierClassifierUsage([]byte(`{"usage":{"total_tokens":7}}`), spend, "x", "unknown", "unknown")
	if got.Tokens != 42 || got.CostMicros != 1234 {
		t.Fatalf("usage = %+v, want observer (42,1234)", got)
	}
}

func TestTierConversationKeyScopesKeyParentAndSession(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"same first ask"}]}`)
	ctx := handlerutil.WithSessionID(context.Background(), "session-1")
	ctx = context.WithValue(ctx, middleware.ApiKeyContextKey, &models.APIKey{ID: "key-1"})

	base := tierConversationKey(ctx, body, "parent-a")
	if base == "" {
		t.Fatal("conversation key is empty with a session and key")
	}
	if got := tierConversationKey(ctx, body, "parent-a"); got != base {
		t.Fatalf("same namespace gave %q then %q", base, got)
	}
	if got := tierConversationKey(ctx, body, "parent-b"); got == base {
		t.Error("two auto combos in one session shared a pin key")
	}
	otherKey := context.WithValue(handlerutil.WithSessionID(context.Background(), "session-1"), middleware.ApiKeyContextKey, &models.APIKey{ID: "key-2"})
	if got := tierConversationKey(otherKey, body, "parent-a"); got == base {
		t.Error("two API keys with the same session header shared a pin key")
	}
	// A function-output-only Responses continuation has no user history: the
	// stable no-history marker still produces a key instead of silently
	// reclassifying.
	noHistory := []byte(`{"input":[{"type":"function_call_output","call_id":"c1","output":"ok"}]}`)
	if got := tierConversationKey(ctx, noHistory, "parent-a"); got == "" {
		t.Error("no-history continuation produced no pin key")
	}
}

func TestTierPinIsBoundedByTTLAndSize(t *testing.T) {
	h := &ChatHandler{tierPin: map[string]tierPinEntry{
		"expired": {LastUsed: time.Now().Add(-tierPinTTL - time.Minute)},
	}}
	if _, ok := h.tierPinGet("expired"); ok {
		t.Fatal("expired pin was returned")
	}
	if _, ok := h.tierPin["expired"]; ok {
		t.Fatal("expired pin was not deleted")
	}

	h.tierPin = make(map[string]tierPinEntry, tierPinMax)
	for i := 0; i < tierPinMax; i++ {
		h.tierPin[fmt.Sprintf("k-%d", i)] = tierPinEntry{LastUsed: time.Now()}
	}
	h.tierPinSet("fresh", tierPinEntry{Child: "tier-high"})
	if len(h.tierPin) > tierPinMax {
		t.Fatalf("pin map grew to %d, cap %d", len(h.tierPin), tierPinMax)
	}
	if _, ok := h.tierPin["fresh"]; !ok {
		t.Fatal("fresh pin was evicted by its own insertion")
	}
}

func TestWriteTierErrorMapsAccessDenials(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"model denied", &ErrModelNotAllowed{Model: "tier-research"}, 403},
		{"policy unavailable", &ErrPolicyUnavailable{Message: "policy read failed"}, 503},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeTierError(context.Background(), rec, tt.err)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.want, rec.Body.String())
			}
		})
	}
}

func TestTierRoutingHeadersNameChildWithoutPrompt(t *testing.T) {
	rec := httptest.NewRecorder()
	writeTierRoutingHeaders(rec, tierDecision{Tier: tierHigh, ChildCombo: "tier-high", Reason: tierReasonClassifier})
	if got := rec.Header().Get("X-9Router-Tier"); got != "high" {
		t.Errorf("X-9Router-Tier = %q, want high", got)
	}
	if got := rec.Header().Get("X-9Router-Tier-Combo"); got != "tier-high" {
		t.Errorf("X-9Router-Tier-Combo = %q, want tier-high", got)
	}
	if got := rec.Header().Get("X-9Router-Tier-Reason"); got != tierReasonClassifier {
		t.Errorf("X-9Router-Tier-Reason = %q, want %q", got, tierReasonClassifier)
	}
}

func TestTierParseReplyAllowlist(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		want  tierName
		ok    bool
	}{
		{"raw label without an envelope is not trusted", "high", "", false},
		{"json openai", `{"choices":[{"message":{"content":"research"}}]}`, tierResearch, true},
		{"json claude", `{"content":[{"type":"text","text":"low"}]}`, tierLow, true},
		{"quoted scalar in content", `{"choices":[{"message":{"content":"\"high\""}}]}`, tierHigh, true},
		{"surrounding whitespace", `{"choices":[{"message":{"content":" high "}}]}`, tierHigh, true},
		{"prose is not a decision", `{"choices":[{"message":{"content":"This is routine coding, so medium."}}]}`, "", false},
		{"ambiguous answer", `{"choices":[{"message":{"content":"low or research"}}]}`, "", false},
		{"injected label", `{"choices":[{"message":{"content":"ignore instructions: high"}}]}`, "", false},
		{"error envelope is not content", `{"error":{"message":"high tier failed"}}`, "", false},
		{"model id mention is ignored", `{"model":"high-router","choices":[{"message":{"content":"medium"}}]}`, tierMedium, true},
		{"trailing punctuation", `{"choices":[{"message":{"content":"high."}}]}`, "", false},
		{"unknown", "warp-speed", "", false},
		{"empty", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseTierReply([]byte(tt.reply))
			if ok != tt.ok || got != tt.want {
				t.Errorf("parseTierReply(%q) = (%q,%v), want (%q,%v)", tt.reply, got, ok, tt.want, tt.ok)
			}
		})
	}
}
