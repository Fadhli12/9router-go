package thinking

import (
	"context"
	"testing"
	"time"
)

type classifierCallerKey struct{}

// TestClassifierScopeMasksReasoningInputsKeepsCallerContext pins the contract
// the classifier relies on: inside the scope the caller's suffix intent and the
// operator's providerThinking override read as absent, while the parent context
// is unchanged and everything else on it (deadline, authentication value,
// cancellation) still reaches the sub-call.
func TestClassifierScopeMasksReasoningInputsKeepsCallerContext(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	parent, cancel := context.WithDeadline(
		context.WithValue(context.Background(), classifierCallerKey{}, "auth-key"),
		deadline,
	)
	defer cancel()
	parent = WithSuffixIntent(parent, &Intent{Mode: ModeLevel, Level: "high"})
	parent = WithProviderThinkingModes(parent, map[string]string{"groq": "high"})

	if InClassifierScope(parent) {
		t.Fatal("parent context is already classifier-scoped")
	}
	scoped := WithClassifierScope(parent)
	if !InClassifierScope(scoped) {
		t.Fatal("classifier scope marker missing from the derived context")
	}

	if got := SuffixIntentFromContext(scoped); got != nil {
		t.Fatalf("suffix intent inside classifier scope = %+v, want nil", got)
	}
	if mode, ok := ProviderThinkingMode(scoped, "groq"); mode != "" || !ok {
		t.Fatalf("provider thinking inside classifier scope = (%q,%v), want (\"\",true)", mode, ok)
	}

	// The marker must not mutate the caller's own answer intent: the answer
	// path reads the parent after the classifier sub-call.
	if got := SuffixIntentFromContext(parent); got == nil || got.Level != "high" {
		t.Fatalf("caller suffix intent after scoping = %+v, want high", got)
	}
	if mode, ok := ProviderThinkingMode(parent, "groq"); mode != "high" || !ok {
		t.Fatalf("caller provider thinking after scoping = (%q,%v), want (\"high\",true)", mode, ok)
	}

	// Nothing security-relevant was dropped in exchange for the mask.
	gotDeadline, ok := scoped.Deadline()
	if !ok || !gotDeadline.Equal(deadline) {
		t.Fatalf("classifier deadline = (%v,%v), want %v", gotDeadline, ok, deadline)
	}
	if got := scoped.Value(classifierCallerKey{}); got != "auth-key" {
		t.Fatalf("classifier caller value = %v, want auth-key", got)
	}
	if scoped.Err() != nil {
		t.Fatalf("classifier context error = %v, want nil", scoped.Err())
	}
}
