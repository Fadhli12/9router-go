package chat

import (
	"errors"
	"strings"
	"testing"
)

// lateImageBody builds a user turn with n text blocks followed by a real
// image. The bounded scan charges the root message as one node, so the image is
// node n+2: it fits while n+2 <= mediaScanMaxNodes and is hidden past it.
func lateImageBody(n int) []byte {
	var b strings.Builder
	b.WriteString(`{"messages":[{"role":"user","content":[`)
	for i := range n {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"type":"text","text":"filler"}`)
	}
	if n > 0 {
		b.WriteString(",")
	}
	b.WriteString(`{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	return []byte(b.String())
}

// TestValidateCapabilityScanNodeBudgetBoundary pins both sides of the node
// budget: the last image that fits is still scanned, and the first one past it
// is an explicit typed refusal rather than a silent "no media".
func TestValidateCapabilityScanNodeBudgetBoundary(t *testing.T) {
	t.Run("image within the budget is scanned", func(t *testing.T) {
		body := lateImageBody(mediaScanMaxNodes - 2)
		if err := validateCapabilityScan(body); err != nil {
			t.Fatalf("validateCapabilityScan() error = %v, want nil at the last node within budget", err)
		}
		if caps := DetectRequiredCapabilities(body); !caps["vision"] {
			t.Fatalf("vision lost at the last node within budget: %v", caps)
		}
	})

	t.Run("image past the budget is refused", func(t *testing.T) {
		body := lateImageBody(mediaScanMaxNodes - 1)
		err := validateCapabilityScan(body)
		var incomplete *CapabilityScanIncompleteError
		if !errors.As(err, &incomplete) {
			t.Fatalf("validateCapabilityScan() error = %v, want *CapabilityScanIncompleteError", err)
		}
		if incomplete.Reason != scanIncompleteNodes {
			t.Errorf("reason = %q, want %q", incomplete.Reason, scanIncompleteNodes)
		}
		if caps := DetectRequiredCapabilities(body); caps["vision"] {
			t.Fatalf("fixture premise: the over-budget image must be unscanned, got %v", caps)
		}
	})
}

// TestDetectRequiredCapabilitiesMIMEConflictKeepsActualModality pins the
// conflict rule: when declared metadata and the embedded payload disagree, the
// payload is the modality the translator reads, so it wins. A known text
// payload stays text instead of falling back to PDF.
func TestDetectRequiredCapabilitiesMIMEConflictKeepsActualModality(t *testing.T) {
	tests := []struct {
		name string
		body string
		want map[string]bool
	}{
		{
			name: "top metadata image loses to audio payload",
			body: `{"input":[{"type":"message","role":"user","content":[{"type":"input_file","mime_type":"image/png","file_data":"data:audio/wav;base64,AAAA"}]}]}`,
			want: map[string]bool{"audioInput": true, "vision": false},
		},
		{
			name: "nested file metadata audio loses to image payload",
			body: `{"messages":[{"role":"user","content":[{"type":"file","mime_type":"audio/wav","file":{"file_data":"data:image/png;base64,AAAA"}}]}]}`,
			want: map[string]bool{"vision": true, "audioInput": false},
		},
		{
			name: "source metadata image loses to pdf payload",
			body: `{"messages":[{"role":"user","content":[{"type":"document","source":{"media_type":"image/png","data":"data:application/pdf;base64,AAAA"}}]}]}`,
			want: map[string]bool{"pdf": true, "vision": false},
		},
		{
			name: "known text payload is text, not pdf",
			body: `{"input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"data:text/plain;base64,AAAA"}]}]}`,
			want: map[string]bool{"pdf": false, "vision": false},
		},
		{
			name: "known text payload stays text despite image metadata",
			body: `{"input":[{"type":"message","role":"user","content":[{"type":"input_file","mime_type":"image/png","file_data":"data:text/plain;base64,AAAA"}]}]}`,
			want: map[string]bool{"vision": false, "pdf": false},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps := DetectRequiredCapabilities([]byte(tt.body))
			for cap, want := range tt.want {
				if got := caps[cap]; got != want {
					t.Errorf("%s = %v, want %v (body %s)", cap, got, want, tt.body)
				}
			}
		})
	}
}

// TestDetectRequiredCapabilitiesMultiplePayloadCarriers pins the carrier
// conflict rule for file blocks: when one block states payload mimes on more
// than one carrier (top-level file_data plus a nested file.file_data), no
// carrier is globally authoritative. A text top-level payload must not mask a
// nested image, and an arbitrary/unknown top-level data URI must not either:
// the detector keeps every modality a translator could read, and never
// downgrades a real image to text.
func TestDetectRequiredCapabilitiesMultiplePayloadCarriers(t *testing.T) {
	tests := []struct {
		name string
		body string
		want map[string]bool
	}{
		{
			name: "top text does not mask nested file image",
			body: `{"messages":[{"role":"user","content":[{"type":"file","file_data":"data:text/plain;base64,AAAA","file":{"file_data":"data:image/png;base64,AAAA"}}]}]}`,
			want: map[string]bool{"vision": true, "pdf": false},
		},
		{
			name: "arbitrary top data does not mask nested file image",
			body: `{"messages":[{"role":"user","content":[{"type":"file","data":"data:application/octet-stream;base64,AAAA","file":{"file_data":"data:image/png;base64,AAAA"}}]}]}`,
			want: map[string]bool{"vision": true, "pdf": false},
		},
		{
			name: "top image is kept when nested carrier is text",
			body: `{"messages":[{"role":"user","content":[{"type":"file","file_data":"data:image/png;base64,AAAA","file":{"file_data":"data:text/plain;base64,AAAA"}}]}]}`,
			want: map[string]bool{"vision": true, "pdf": false},
		},
		{
			name: "conflicting media carriers keep both modalities",
			body: `{"messages":[{"role":"user","content":[{"type":"file","file_data":"data:audio/wav;base64,AAAA","file":{"file_data":"data:image/png;base64,AAAA"}}]}]}`,
			want: map[string]bool{"audioInput": true, "vision": true},
		},
		{
			name: "all text carriers stay text",
			body: `{"messages":[{"role":"user","content":[{"type":"file","file_data":"data:text/plain;base64,AAAA","file":{"file_data":"data:text/plain;base64,AAAA"}}]}]}`,
			want: map[string]bool{"vision": false, "pdf": false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps := DetectRequiredCapabilities([]byte(tt.body))
			for cap, want := range tt.want {
				if got := caps[cap]; got != want {
					t.Errorf("%s = %v, want %v (body %s)", cap, got, want, tt.body)
				}
			}
		})
	}
}

// TestDetectRequiredCapabilitiesPerCarrierMIME pins the per-carrier decision:
// each carrier contributes its own URI mimes, or its own metadata when it has
// no URI. A sibling carrier's text URI must not suppress a raw source's PDF (or
// audio/image) metadata, and conflicting URIs inside one carrier keep every
// modality.
func TestDetectRequiredCapabilitiesPerCarrierMIME(t *testing.T) {
	tests := []struct {
		name string
		body string
		want map[string]bool
	}{
		{
			name: "raw source pdf survives sibling text uri",
			body: `{"messages":[{"role":"user","content":[{"type":"document","file_data":"data:text/plain;base64,AAAA","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]}]}`,
			want: map[string]bool{"pdf": true, "vision": false},
		},
		{
			name: "raw source audio survives sibling text uri",
			body: `{"messages":[{"role":"user","content":[{"type":"document","file_data":"data:text/plain;base64,AAAA","source":{"type":"base64","media_type":"audio/wav","data":"AAAA"}}]}]}`,
			want: map[string]bool{"audioInput": true},
		},
		{
			name: "raw source image survives sibling text uri",
			body: `{"messages":[{"role":"user","content":[{"type":"document","file_data":"data:text/plain;base64,AAAA","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`,
			want: map[string]bool{"vision": true},
		},
		{
			name: "conflicting uris in one carrier keep both",
			body: `{"messages":[{"role":"user","content":[{"type":"file","file_data":"data:image/png;base64,AAAA","data":"data:audio/wav;base64,AAAA"}]}]}`,
			want: map[string]bool{"vision": true, "audioInput": true},
		},
		{
			name: "container metadata does not arm nested modality",
			body: `{"messages":[{"role":"user","content":[{"type":"file","media_type":"audio/wav","file":{"file_data":"data:image/png;base64,AAAA"}}]}]}`,
			want: map[string]bool{"vision": true, "audioInput": false},
		},
		{
			name: "reference carrier metadata still counts",
			body: `{"input":[{"type":"message","role":"user","content":[{"type":"input_file","file_id":"file-1","mime_type":"image/png"}]}]}`,
			want: map[string]bool{"vision": true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps := DetectRequiredCapabilities([]byte(tt.body))
			for cap, want := range tt.want {
				if got := caps[cap]; got != want {
					t.Errorf("%s = %v, want %v (body %s)", cap, got, want, tt.body)
				}
			}
		})
	}
}
