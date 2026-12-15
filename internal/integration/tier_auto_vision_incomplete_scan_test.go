//go:build integration

package integration

import (
	"net/http"
	"strings"
	"testing"
)

// lateImageTurn builds a current user turn whose structural media carriers
// spend the whole node budget on text before a real image. The bounded scan
// charges the root message as one node, so the image is the 1025th node: it can
// only be reached by exceeding mediaScanMaxNodes. A scan that silently stops
// there reports "no media" and routes the image to a text-only seat, which is
// the hazard this fixture refuses to accept.
func lateImageTurn(endpoint string) map[string]any {
	content := make([]any, 0, 1024)
	for range 1023 {
		content = append(content, map[string]any{"type": "text", "text": "filler"})
	}
	var image map[string]any
	switch endpoint {
	case "/v1/messages":
		image = map[string]any{"type": "image", "source": map[string]any{
			"type": "base64", "media_type": "image/png", "data": tinyPNGBase64,
		}}
	case "/v1/responses":
		image = map[string]any{"type": "input_image", "image_url": tinyPNGDataURI}
	default:
		image = map[string]any{"type": "image_url", "image_url": map[string]any{"url": tinyPNGDataURI}}
	}
	content = append(content, image)

	switch endpoint {
	case "/v1/messages":
		return map[string]any{
			"model": visionParentCombo, "stream": false, "max_tokens": 64,
			"messages": []any{map[string]any{"role": "user", "content": content}},
		}
	case "/v1/responses":
		return map[string]any{
			"model": visionParentCombo, "stream": false,
			"input": []any{map[string]any{"type": "message", "role": "user", "content": content}},
		}
	default:
		return map[string]any{
			"model": visionParentCombo, "stream": false,
			"messages": []any{map[string]any{"role": "user", "content": content}},
		}
	}
}

// TestTierAutoVisionIncompleteScanRefused pins the bounded-scan contract on all
// three entry points: when the structural walk exhausts its node budget with an
// image still unscanned, the request is refused with an explicit 400 before the
// classifier, the capacity adapter or any upstream runs. The pre-fix behavior
// forwarded the image to a text seat because the partial report said "text".
func TestTierAutoVisionIncompleteScanRefused(t *testing.T) {
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		t.Run(endpoint, func(t *testing.T) {
			probe := newVisionProbe(t)
			res := probe.env.Post(t, endpoint, lateImageTurn(endpoint))
			if res.Status != http.StatusBadRequest {
				t.Fatalf("status = %d, want an explicit 400 for an incomplete scan (body: %s)", res.Status, truncate(res.Body))
			}
			if !strings.Contains(string(res.Body), "capability scan incomplete") {
				t.Errorf("body %q does not name the incomplete scan", truncate(res.Body))
			}
			requireVisionClassifierSilent(t, probe)
			requireVisionUpstreamsIdle(t, probe)
			if got := probe.text.Count(); got != 0 {
				t.Errorf("text tier upstream received %d requests, want 0: an unproven scan must not dispatch", got)
			}
		})
	}
}
