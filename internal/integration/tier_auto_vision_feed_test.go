//go:build integration

package integration

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"9router/proxy/internal/providers"
)

// Two connections of ONE custom openai-compatible provider publish
// CONFLICTING vision metadata in their own /models feeds. A combo seat that
// names the second connection id explicitly must make the capability filter
// read the second feed, never the first account's.
//
// The seat pin is the whole point: with no pinned connection the resolver
// refuses to guess between several accounts, and a filter that fell back to
// conns[0] would answer from the wrong credential. Every provider call here is
// a fake upstream; nothing reaches the network.

const (
	visionFeedNodePrefix     = "vfeed"
	visionFeedParentCombo    = "vision-feed-parent"
	visionFeedChildCombo     = "vision-feed-child"
	visionFeedMediumCombo    = "vision-feed-medium"
	visionFeedTextModel      = "xai/grok-4.5"
	visionFeedClassifier     = "groq/llama-3.3-70b-versatile"
	visionFeedStaticVision   = "claude-opus-5"   // static catalog: vision true
	visionFeedUnknownModel   = "feed-only-model" // static catalog knows nothing
	visionFeedNodePrefixJSON = `{"prefix":"` + visionFeedNodePrefix + `","apiType":"chat"}`
)

// visionFeedSeq keeps every fixture invocation's provider id, connection ids
// and api keys distinct. The live-catalog cache is process-wide and keyed by
// provider|connection|tokens (not by the upstream base URL), so a -count run
// that reused the same identifiers would read the first iteration's cached feed
// from the old, still-listening fake upstream and never call the new one.
var visionFeedSeq atomic.Uint64

// visionFeedProbe is one deployment whose single custom node fronts two fake
// accounts with conflicting feeds, plus a classifier and a text tier so a
// mis-route is observable as a request count instead of a silent 200.
type visionFeedProbe struct {
	env        *Env
	first      *Upstream
	second     *Upstream
	classifier *Upstream
	text       *Upstream
}

// visionFeedModels wraps raw entry objects in an OpenAI-style models payload.
func visionFeedModels(entries ...string) string {
	return `{"object":"list","data":[` + strings.Join(entries, ",") + `]}`
}

// visionFeedHandler serves the given feed on /models and a canned completion
// everywhere else, so one upstream records both the catalogue read and the
// dispatch that follows it.
func visionFeedHandler(feed string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, feed)
			return
		}
		chatCompletionResponder()(w, r)
	}
}

// countUpstreamPath counts requests an upstream received on one path.
func countUpstreamPath(up *Upstream, path string) int {
	count := 0
	for _, req := range up.Requests() {
		if req.Path == path {
			count++
		}
	}
	return count
}

// newVisionFeedProbe seeds two same-provider accounts (priority 1 and 2) whose
// feeds state firstEntry and secondEntry, and pins the vision child's only
// seat to the SECOND connection id. slug keeps connection ids, api keys and
// therefore the process-wide live-catalog cache entries unique per subtest.
func newVisionFeedProbe(t *testing.T, slug, seatModel, firstEntry, secondEntry string) *visionFeedProbe {
	t.Helper()
	// Unique ids per invocation: the live-catalog cache outlives one Env and is
	// keyed by provider|connection|tokens, never by the base URL.
	seq := visionFeedSeq.Add(1)
	slug = fmt.Sprintf("%s-%d", slug, seq)
	nodeID := fmt.Sprintf("openai-compatible-chat-vfeed-%d", seq)

	env := newEnv(t)
	if _, err := env.Repo.CreateProviderNode(nodeID, "openai-compatible", "Vision Feed Node "+slug, visionFeedNodePrefixJSON); err != nil {
		t.Fatalf("create provider node: %v", err)
	}
	requireVisionFeedStaticPremise(t, nodeID)

	probe := &visionFeedProbe{
		env:        env,
		first:      env.NewUpstream(t, visionFeedHandler(visionFeedModels(firstEntry))),
		second:     env.NewUpstream(t, visionFeedHandler(visionFeedModels(secondEntry))),
		classifier: env.NewUpstream(t, tierReplyResponder("medium")),
		text:       env.NewUpstream(t, chatCompletionResponder()),
	}
	firstConn := "conn-vfeed-first-" + slug
	secondConn := "conn-vfeed-second-" + slug
	env.AddConnectionWithPriority(t, firstConn, nodeID, "Vision Feed First "+slug, probe.first, "sk-vfeed-first-"+slug, 1)
	env.AddConnectionWithPriority(t, secondConn, nodeID, "Vision Feed Second "+slug, probe.second, "sk-vfeed-second-"+slug, 2)
	env.AddConnection(t, "conn-vfeed-classifier-"+slug, "groq", "Vision Feed Classifier "+slug, probe.classifier, "sk-vfeed-classifier-"+slug)
	env.AddConnection(t, "conn-vfeed-text-"+slug, "xai", "Vision Feed Text "+slug, probe.text, "sk-vfeed-text-"+slug)

	env.AddCombo(t, "combo-vfeed-parent", visionFeedParentCombo, []string{visionFeedTextModel})
	env.AddCombo(t, "combo-vfeed-child", visionFeedChildCombo, []string{secondConn + "/" + seatModel})
	env.AddCombo(t, "combo-vfeed-medium", visionFeedMediumCombo, []string{visionFeedTextModel})

	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			visionFeedParentCombo: map[string]any{
				"strategy":            "tier-auto",
				"tierClassifierModel": visionFeedClassifier,
				"tierFallback":        "medium",
				"tierChildren":        map[string]any{"vision": visionFeedChildCombo, "medium": visionFeedMediumCombo},
			},
			visionFeedChildCombo:  map[string]any{"strategy": "fallback"},
			visionFeedMediumCombo: map[string]any{"strategy": "fallback"},
		},
	}); err != nil {
		t.Fatalf("seed vision feed settings: %v", err)
	}
	return probe
}

// requireVisionFeedStaticPremise pins the fixture against the real catalog: the
// deny case is only meaningful when the static table says vision true, and the
// admit-unknown case only when it says nothing.
func requireVisionFeedStaticPremise(t *testing.T, nodeID string) {
	t.Helper()
	if caps := providers.GetCapabilitiesForModel(nodeID, visionFeedStaticVision); !caps.Vision {
		t.Fatalf("fixture premise: %s must resolve static vision=true", visionFeedStaticVision)
	}
	if caps := providers.GetCapabilitiesForModel(nodeID, visionFeedUnknownModel); caps.Vision {
		t.Fatalf("fixture premise: %s must not resolve a static vision capability", visionFeedUnknownModel)
	}
}

// requireVisionFeedOutcome asserts the pinned second account, and only it, was
// consulted: one /models read on the second feed, zero on the first, the
// expected dispatch count, and no classifier or text-tier spend.
func requireVisionFeedOutcome(t *testing.T, probe *visionFeedProbe, res *Result, wantStatus int, wantModel string) {
	t.Helper()
	if res.Status != wantStatus {
		t.Fatalf("status = %d, want %d (body: %s)", res.Status, wantStatus, truncate(res.Body))
	}
	if got := probe.classifier.Count(); got != 0 {
		t.Errorf("classifier upstream received %d requests, want 0 on a visual turn", got)
	}
	if got := probe.text.Count(); got != 0 {
		t.Errorf("text tier upstream received %d requests, want 0", got)
	}
	if got := countUpstreamPath(probe.first, "/models"); got != 0 {
		t.Errorf("first account's /models read %d times, want 0: the pinned seat names the second connection", got)
	}
	if got := probe.first.Count(); got != 0 {
		t.Errorf("first account received %d requests, want 0 (paths: %v)", got, servedPaths(probe.first))
	}
	if got := countUpstreamPath(probe.second, "/models"); got != 1 {
		t.Errorf("second account's /models read %d times, want exactly 1 (request-scoped memo)", got)
	}
	for name, up := range map[string]*Upstream{"first": probe.first, "second": probe.second, "classifier": probe.classifier, "text": probe.text} {
		for _, req := range up.Requests() {
			if req.Path != "/models" && req.Path != "/chat/completions" {
				t.Errorf("%s upstream received unexpected path %q", name, req.Path)
			}
		}
	}
	if wantStatus != http.StatusOK {
		if got := countUpstreamPath(probe.second, "/chat/completions"); got != 0 {
			t.Errorf("second account dispatched %d completions after a refused capability filter, want 0", got)
		}
		return
	}
	requireHeader(t, res, "X-9Router-Tier-Reason", "vision-capability")
	requireHeader(t, res, "X-9Router-Tier-Combo", visionFeedChildCombo)
	if got := countUpstreamPath(probe.second, "/chat/completions"); got != 1 {
		t.Fatalf("second account received %d completions, want 1", got)
	}
	if got := probe.second.Last(t).Model(t); got != wantModel {
		t.Errorf("upstream model = %q, want %q", got, wantModel)
	}
}

// servedPaths lists the paths one upstream was called on, for failure output.
func servedPaths(up *Upstream) []string {
	paths := make([]string, 0, up.Count())
	for _, req := range up.Requests() {
		paths = append(paths, req.Path)
	}
	return paths
}

// TestTierAutoVisionFeedPinnedConnection pins the per-connection feed split:
// the first account's feed contradicts the second's in every case, so reading
// the wrong connection changes the outcome (not just the request count).
func TestTierAutoVisionFeedPinnedConnection(t *testing.T) {
	tests := []struct {
		name        string
		slug        string
		seatModel   string
		firstEntry  string
		secondEntry string
		wantStatus  int
	}{
		{
			name:        "feed true admits unknown model with image",
			slug:        "admit",
			seatModel:   visionFeedUnknownModel,
			firstEntry:  `{"id":"` + visionFeedUnknownModel + `","capabilities":{"vision":false}}`,
			secondEntry: `{"id":"` + visionFeedUnknownModel + `","capabilities":{"vision":true}}`,
			wantStatus:  http.StatusOK,
		},
		{
			name:        "explicit false denies static vision true",
			slug:        "deny",
			seatModel:   visionFeedStaticVision,
			firstEntry:  `{"id":"` + visionFeedStaticVision + `","capabilities":{"vision":true}}`,
			secondEntry: `{"id":"` + visionFeedStaticVision + `","capabilities":{"vision":false}}`,
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "absent metadata preserves static vision true",
			slug:        "absent",
			seatModel:   visionFeedStaticVision,
			firstEntry:  `{"id":"` + visionFeedStaticVision + `","capabilities":{"vision":false}}`,
			secondEntry: `{"id":"` + visionFeedStaticVision + `","context_length":128000}`,
			wantStatus:  http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probe := newVisionFeedProbe(t, tt.slug, tt.seatModel, tt.firstEntry, tt.secondEntry)
			res := probe.env.Post(t, "/v1/chat/completions", visionBody("/v1/chat/completions", visionFeedParentCombo, false))
			requireVisionFeedOutcome(t, probe, res, tt.wantStatus, tt.seatModel)
		})
	}
}
