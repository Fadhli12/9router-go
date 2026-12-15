//go:build integration

package integration

import (
	"net/http"
	"strings"
	"testing"

	"9router/proxy/internal/providers"
)

// Optional vision child for tier-auto: when the parent maps a "vision" child,
// a request carrying real visual input is routed to it deterministically,
// before the text classifier. Every provider call in these fixtures is a fake
// upstream; nothing reaches the network.
//
// The contract these fixtures encode (agreed in the tier-auto vision plan):
//   - the route keys on DetectRequiredCapabilities of the current user turn,
//     not on the literal word "image" in prose;
//   - the vision pool is filtered to members that serve every required hard
//     capability, so an incapable member is never dialled even after a capable
//     one fails;
//   - an unusable pool is an explicit 400, never a fallback to another pool;
//   - the text classifier keeps exactly its four semantic labels.

const (
	visionParentCombo  = "vision-tier-parent"
	visionChildCombo   = "vision-tier-child"
	visionMediumCombo  = "vision-tier-medium"
	visionMissingCombo = "vision-tier-missing"

	visionClassifierModel = "groq/llama-3.3-70b-versatile"
	visionIncapableModel  = "deepseek/deepseek-chat"
	visionCapableModel    = "openai/gpt-4o"
	visionTextModel       = "xai/grok-4.5"

	// tinyPNGBase64 is one valid 1x1 RGBA PNG. Visual input is sent as a data
	// URI, never as a URL: the gateway must not fetch an image to route a turn.
	tinyPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	tinyPNGDataURI = "data:image/png;base64," + tinyPNGBase64
)

// visionProbe is one tier-auto deployment with a fake classifier, a mixed
// vision pool (one incapable member first, one capable member second) and a
// text tier. The incapable member is deliberately first: a pool that is only
// reordered would still dial it on a retry.
type visionProbe struct {
	env        *Env
	classifier *Upstream
	incapable  *Upstream
	capable    *Upstream
	text       *Upstream
}

type visionProbeConfig struct {
	classifier   http.HandlerFunc
	capable      http.HandlerFunc
	visionModels []string
	mediumModels []string
	children     map[string]any
}

// requireVisionCapabilities pins the fixture's premise against the real
// capability catalog, so a cap-table change fails here with a clear message
// instead of silently turning an upstream into the wrong kind of model.
func requireVisionCapabilities(t *testing.T) {
	t.Helper()
	if caps := providers.GetCapabilitiesForModel("openai", "gpt-4o"); !caps.Vision || caps.PDF {
		t.Fatalf("fixture premise: openai/gpt-4o must report vision and no pdf, got vision=%v pdf=%v", caps.Vision, caps.PDF)
	}
	if caps := providers.GetCapabilitiesForModel("deepseek", "deepseek-chat"); caps.Vision {
		t.Fatalf("fixture premise: deepseek/deepseek-chat must not report vision; pick another incapable model")
	}
}

// newVisionProbe seeds the tier tree and the settings row that opts the parent
// into tier-auto with a vision child mapping.
func newVisionProbe(t *testing.T, opts ...func(*visionProbeConfig)) *visionProbe {
	t.Helper()
	requireVisionCapabilities(t)
	cfg := visionProbeConfig{
		classifier:   tierReplyResponder("medium"),
		capable:      chatCompletionResponder(),
		visionModels: []string{visionIncapableModel, visionCapableModel},
		mediumModels: []string{visionTextModel},
		children:     map[string]any{"vision": visionChildCombo, "medium": visionMediumCombo},
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	env := newEnv(t)
	probe := &visionProbe{
		env:        env,
		classifier: env.NewUpstream(t, cfg.classifier),
		incapable:  env.NewUpstream(t, chatCompletionResponder()),
		capable:    env.NewUpstream(t, cfg.capable),
		text:       env.NewUpstream(t, chatCompletionResponder()),
	}
	env.AddConnection(t, "conn-vision-classifier", "groq", "Vision Classifier", probe.classifier, "sk-vision-classifier")
	env.AddConnection(t, "conn-vision-incapable", "deepseek", "Vision Incapable", probe.incapable, "sk-vision-incapable")
	env.AddConnection(t, "conn-vision-capable", "openai", "Vision Capable", probe.capable, "sk-vision-capable")
	env.AddConnection(t, "conn-vision-text", "xai", "Vision Text Tier", probe.text, "sk-vision-text")
	env.AddCombo(t, "combo-vision-parent", visionParentCombo, []string{visionTextModel})
	env.AddCombo(t, "combo-vision-child", visionChildCombo, cfg.visionModels)
	env.AddCombo(t, "combo-vision-medium", visionMediumCombo, cfg.mediumModels)

	if err := env.Repo.UpdateSettingsRaw(map[string]any{
		"comboStrategies": map[string]any{
			visionParentCombo: map[string]any{
				"strategy":            "tier-auto",
				"tierClassifierModel": visionClassifierModel,
				"tierFallback":        "medium",
				"tierChildren":        cfg.children,
			},
			visionChildCombo:  map[string]any{"strategy": "fallback"},
			visionMediumCombo: map[string]any{"strategy": "fallback"},
		},
	}); err != nil {
		t.Fatalf("seed vision tier settings: %v", err)
	}
	return probe
}

// visionBody builds a request carrying one real image block in the protocol's
// own shape. imageOnly drops the text block, so the request is pure media: a
// user turn the continuation detector must still treat as a new ask, not as a
// tool result.
func visionBody(endpoint, model string, imageOnly bool) map[string]any {
	text := "Describe the attached image."
	switch endpoint {
	case "/v1/messages":
		content := []any{map[string]any{"type": "image", "source": map[string]any{
			"type": "base64", "media_type": "image/png", "data": tinyPNGBase64,
		}}}
		if !imageOnly {
			content = append([]any{map[string]any{"type": "text", "text": text}}, content...)
		}
		return map[string]any{
			"model": model, "max_tokens": 64, "stream": false,
			"messages": []any{map[string]any{"role": "user", "content": content}},
		}
	case "/v1/responses":
		content := []any{map[string]any{"type": "input_image", "image_url": tinyPNGDataURI}}
		if !imageOnly {
			content = append([]any{map[string]any{"type": "input_text", "text": text}}, content...)
		}
		return map[string]any{
			"model": model, "stream": false,
			"input": []any{map[string]any{"type": "message", "role": "user", "content": content}},
		}
	default:
		content := []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": tinyPNGDataURI}}}
		if !imageOnly {
			content = append([]any{map[string]any{"type": "text", "text": text}}, content...)
		}
		return map[string]any{
			"model": model, "stream": false,
			"messages": []any{map[string]any{"role": "user", "content": content}},
		}
	}
}

// visionPDFBody asks for a pdf, a hard capability distinct from vision.
func visionPDFBody() map[string]any {
	return map[string]any{
		"model": visionParentCombo, "stream": false,
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "Summarize the attached document."},
			map[string]any{"type": "file", "file": map[string]any{"file_data": "data:application/pdf;base64,JVBERi0xLjQK"}},
		}}},
	}
}

// visionTools is one tool declaration, so the opening turn can emit a tool
// call and the continuation can carry its result.
func visionTools() []any {
	return []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":       "read_file",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
		},
	}}
}

// visionToolReply is the OpenAI-shaped tool call the capable member emits.
const visionToolReply = `{"id":"chatcmpl-vision-tool","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_vision_read","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`

// requireVisionClassifierSilent pins the bypass: a visual turn must never spend
// the cheap text model.
func requireVisionClassifierSilent(t *testing.T, probe *visionProbe) {
	t.Helper()
	if got := probe.classifier.Count(); got != 0 {
		t.Errorf("classifier upstream received %d requests, want 0 on a visual turn", got)
	}
}

// requireVisionUpstreamsIdle asserts neither vision pool member was dialled.
func requireVisionUpstreamsIdle(t *testing.T, probe *visionProbe) {
	t.Helper()
	for name, upstream := range map[string]*Upstream{"incapable": probe.incapable, "capable": probe.capable} {
		if got := upstream.Count(); got != 0 {
			t.Errorf("%s vision upstream received %d requests, want 0", name, got)
		}
	}
}

// requireVisionRouted pins the deterministic visual route: the reason names the
// capability, the classifier never ran, and the capable member served the real
// image payload on the upstream wire.
func requireVisionRouted(t *testing.T, probe *visionProbe, res *Result) {
	t.Helper()
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireHeader(t, res, "X-9Router-Tier-Reason", "vision-capability")
	requireHeader(t, res, "X-9Router-Tier-Combo", visionChildCombo)
	requireVisionClassifierSilent(t, probe)
	if got := probe.incapable.Count(); got != 0 {
		t.Errorf("incapable member upstream received %d requests, want 0: the vision pool must be filtered, not merely reordered (models %v)",
			got, servedModels(probe.incapable))
	}
	if got := probe.capable.Count(); got != 1 {
		t.Fatalf("capable member upstream received %d requests, want 1", got)
	}
	if got := probe.text.Count(); got != 0 {
		t.Errorf("text tier upstream received %d requests on a visual turn, want 0", got)
	}
	last := probe.capable.Last(t)
	if got := last.Model(t); got != "gpt-4o" {
		t.Errorf("upstream model = %q, want gpt-4o", got)
	}
	if !strings.Contains(string(last.Body), tinyPNGBase64) {
		t.Errorf("upstream body lost the image payload: %s", truncate(last.Body))
	}
}
