//go:build integration

package integration

import (
	"net/http"
	"sync/atomic"
	"testing"
)

// TestTierAutoVisionRoutesVisualInputs pins the deterministic visual route on
// all three entry points: a real image block (with text, and media-only)
// selects the configured vision child without a classifier call, and the
// capable member receives the image payload itself.
func TestTierAutoVisionRoutesVisualInputs(t *testing.T) {
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		for _, imageOnly := range []bool{false, true} {
			name := endpoint + "/with-text"
			if imageOnly {
				name = endpoint + "/media-only"
			}
			t.Run(name, func(t *testing.T) {
				probe := newVisionProbe(t)
				res := probe.env.Post(t, endpoint, visionBody(endpoint, visionParentCombo, imageOnly))
				requireVisionRouted(t, probe, res)
			})
		}
	}
}

// TestTierAutoVisionTextKeepsClassifier pins the boundary of the visual route:
// prose that mentions an image, media left in an older turn, and a classifier
// that tries to name the vision child all stay on the four-label text path.
func TestTierAutoVisionTextKeepsClassifier(t *testing.T) {
	t.Run("caption mentions image", func(t *testing.T) {
		probe := newVisionProbe(t)
		res := probe.env.Post(t, "/v1/chat/completions",
			endpointBody("/v1/chat/completions", visionParentCombo, "Caption this image: a red fox in snow"))
		if res.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
		}
		requireHeader(t, res, "X-9Router-Tier-Reason", "classifier")
		requireHeader(t, res, "X-9Router-Tier-Combo", visionMediumCombo)
		if got := probe.classifier.Count(); got != 1 {
			t.Errorf("classifier upstream received %d requests, want 1", got)
		}
		requireVisionUpstreamsIdle(t, probe)
	})

	t.Run("historical media does not pin a text turn", func(t *testing.T) {
		probe := newVisionProbe(t)
		body := map[string]any{
			"model": visionParentCombo, "stream": false,
			"messages": []any{
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": "What is this?"},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": tinyPNGDataURI}},
				}},
				map[string]any{"role": "assistant", "content": "a single pixel"},
				map[string]any{"role": "user", "content": "Answer in one word: how many colors?"},
			},
		}
		res := probe.env.Post(t, "/v1/chat/completions", body)
		if res.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
		}
		requireHeader(t, res, "X-9Router-Tier-Reason", "classifier")
		if got := probe.classifier.Count(); got != 1 {
			t.Errorf("classifier upstream received %d requests, want 1: only the current user turn may demand vision", got)
		}
		requireVisionUpstreamsIdle(t, probe)
	})

	t.Run("classifier cannot name the vision child", func(t *testing.T) {
		probe := newVisionProbe(t, func(c *visionProbeConfig) {
			c.classifier = tierReplyResponder("vision")
		})
		res := probe.env.Post(t, "/v1/chat/completions",
			endpointBody("/v1/chat/completions", visionParentCombo, "Route this text turn"))
		if res.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
		}
		requireHeader(t, res, "X-9Router-Tier-Reason", "classifier-error")
		requireHeader(t, res, "X-9Router-Tier-Combo", visionMediumCombo)
		requireVisionUpstreamsIdle(t, probe)
	})
}

// TestTierAutoVisionOptionalMapPreservesOldBehavior proves an existing config
// without a vision mapping keeps the old classifier route for an image request.
func TestTierAutoVisionOptionalMapPreservesOldBehavior(t *testing.T) {
	probe := newVisionProbe(t, func(c *visionProbeConfig) {
		c.children = map[string]any{"medium": visionMediumCombo}
		c.mediumModels = []string{visionCapableModel}
	})
	res := probe.env.Post(t, "/v1/chat/completions", visionBody("/v1/chat/completions", visionParentCombo, false))
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireHeader(t, res, "X-9Router-Tier-Reason", "classifier")
	requireHeader(t, res, "X-9Router-Tier-Combo", visionMediumCombo)
	if got := probe.classifier.Count(); got != 1 {
		t.Errorf("classifier upstream received %d requests, want 1 when no vision child is configured", got)
	}
	if got := probe.capable.Count(); got != 1 {
		t.Errorf("classifier-selected child upstream received %d requests, want 1", got)
	}
	if got := probe.incapable.Count(); got != 0 {
		t.Errorf("incapable upstream received %d requests, want 0", got)
	}
}

// TestTierAutoVisionUnusablePoolIsExplicit400 pins the refusal: a configured
// vision child that cannot serve the request is a 400, with no classifier and
// no dispatch into any other pool.
func TestTierAutoVisionUnusablePoolIsExplicit400(t *testing.T) {
	tests := []struct {
		name string
		opt  func(*visionProbeConfig)
		body map[string]any
	}{
		{
			name: "pool has no vision-capable member",
			opt:  func(c *visionProbeConfig) { c.visionModels = []string{visionIncapableModel} },
			body: visionBody("/v1/chat/completions", visionParentCombo, false),
		},
		{
			name: "configured child combo is empty",
			opt:  func(c *visionProbeConfig) { c.visionModels = []string{} },
			body: visionBody("/v1/chat/completions", visionParentCombo, false),
		},
		{
			name: "configured child combo is missing",
			opt: func(c *visionProbeConfig) {
				c.children = map[string]any{"vision": visionMissingCombo, "medium": visionMediumCombo}
			},
			body: visionBody("/v1/chat/completions", visionParentCombo, false),
		},
		{
			name: "vision capability alone cannot serve a pdf",
			opt:  func(c *visionProbeConfig) { c.visionModels = []string{visionCapableModel} },
			body: visionPDFBody(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probe := newVisionProbe(t, tt.opt)
			res := probe.env.Post(t, "/v1/chat/completions", tt.body)
			if res.Status != http.StatusBadRequest {
				t.Fatalf("status = %d, want an explicit 400 (body: %s)", res.Status, truncate(res.Body))
			}
			requireVisionClassifierSilent(t, probe)
			for name, upstream := range map[string]*Upstream{
				"incapable": probe.incapable, "capable": probe.capable, "text": probe.text,
			} {
				if got := upstream.Count(); got != 0 {
					t.Errorf("%s upstream received %d requests, want 0: an unusable vision pool must not fall back elsewhere", name, got)
				}
			}
		})
	}
}

// TestTierAutoVisionMixedPoolNeverDispatchesIncapable fails the capable member
// on purpose: an incapable member that was only reordered would now be dialled
// as the fallback, so a zero count proves it was filtered out of the pool.
func TestTierAutoVisionMixedPoolNeverDispatchesIncapable(t *testing.T) {
	probe := newVisionProbe(t, func(c *visionProbeConfig) {
		c.capable = JSONResponder(http.StatusInternalServerError, `{"error":{"message":"capable vision member down"}}`)
	})
	res := probe.env.Post(t, "/v1/chat/completions", visionBody("/v1/chat/completions", visionParentCombo, false))
	if res.Status < 400 {
		t.Fatalf("status = %d, want an error after the capable member failed (body: %s)", res.Status, truncate(res.Body))
	}
	requireVisionClassifierSilent(t, probe)
	if got := probe.capable.Count(); got == 0 {
		t.Error("capable member received no request; the vision pool was never tried")
	}
	if got := probe.incapable.Count(); got != 0 {
		t.Errorf("incapable member upstream received %d requests after the capable member failed, want 0: it must be excluded, not reordered", got)
	}
	if got := probe.text.Count(); got != 0 {
		t.Errorf("text tier upstream received %d requests, want 0", got)
	}
}

// TestTierAutoVisionRequiresModelAccess pins the auth gate: a key that may call
// the parent but not the vision child is refused with 403 before any dispatch.
func TestTierAutoVisionRequiresModelAccess(t *testing.T) {
	probe := newVisionProbe(t)
	if err := probe.env.Repo.SetAllowedModels(seededKeyID(t, probe.env), []string{visionParentCombo}); err != nil {
		t.Fatalf("SetAllowedModels: %v", err)
	}
	res := probe.env.Post(t, "/v1/chat/completions", visionBody("/v1/chat/completions", visionParentCombo, false))
	if res.Status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body: %s)", res.Status, truncate(res.Body))
	}
	requireVisionClassifierSilent(t, probe)
	requireVisionUpstreamsIdle(t, probe)
}

// TestTierAutoVisionToolContinuationKeepsPin pins the ordering rule: the tool
// continuation is resolved from the vision turn's pin before any vision route,
// so the second request stays on the same child and the same model.
func TestTierAutoVisionToolContinuationKeepsPin(t *testing.T) {
	var capableCalls atomic.Int32
	capable := func(w http.ResponseWriter, r *http.Request) {
		if capableCalls.Add(1) == 1 {
			JSONResponder(http.StatusOK, visionToolReply)(w, r)
			return
		}
		chatCompletionResponder()(w, r)
	}
	probe := newVisionProbe(t, func(c *visionProbeConfig) { c.capable = capable })
	session := WithHeader("X-Session-ID", "vision-tool-pin")

	first := visionBody("/v1/chat/completions", visionParentCombo, false)
	first["tools"] = visionTools()
	res := probe.env.Post(t, "/v1/chat/completions", first, session)
	if res.Status != http.StatusOK {
		t.Fatalf("opening turn status = %d, want 200 (body: %s)", res.Status, truncate(res.Body))
	}
	requireHeader(t, res, "X-9Router-Tier-Reason", "vision-capability")
	if got := probe.capable.Count(); got != 1 {
		t.Fatalf("opening turn served by capable member %d times, want 1", got)
	}

	continuation := map[string]any{
		"model": visionParentCombo, "stream": false, "tools": visionTools(),
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "Describe the attached image."},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": tinyPNGDataURI}},
			}},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_vision_read", "type": "function", "function": map[string]any{
					"name": "read_file", "arguments": `{"path":"main.go"}`,
				}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_vision_read", "content": "package main"},
		},
	}
	next := probe.env.Post(t, "/v1/chat/completions", continuation, session)
	if next.Status != http.StatusOK {
		t.Fatalf("tool continuation status = %d, want 200 (body: %s)", next.Status, truncate(next.Body))
	}
	requireHeader(t, next, "X-9Router-Tier-Reason", "pinned-tool")
	requireHeader(t, next, "X-9Router-Tier-Combo", visionChildCombo)
	if got := probe.capable.Count(); got != 2 {
		t.Errorf("pinned member received %d requests, want opening plus continuation", got)
	}
	requireVisionClassifierSilent(t, probe)
	if got := probe.incapable.Count(); got != 0 {
		t.Errorf("incapable member upstream received %d requests, want 0", got)
	}
}
