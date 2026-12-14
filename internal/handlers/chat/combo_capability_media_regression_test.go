package chat

import (
	"errors"
	"strings"
	"testing"
)

// TestDetectRequiredCapabilitiesNestedStructuredMedia is the regression matrix
// for structured media hidden one container deeper than the old detector
// looked. Every "true" case below fails on the old detector: nested Anthropic
// tool_result content and Responses function_call_output output were never
// walked, and a Responses input_file's top-level file_data was ignored so every
// non-PDF attachment was labeled PDF.
func TestDetectRequiredCapabilitiesNestedStructuredMedia(t *testing.T) {
	tests := []struct {
		name string
		body string
		cap  string
		want bool
	}{
		{
			name: "anthropic tool_result nested image",
			body: `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},{"type":"text","text":"what is this?"}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "anthropic tool_result nested document pdf",
			body: `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}}]},{"type":"text","text":"summarize"}]}]}`,
			cap:  "pdf",
			want: true,
		},
		{
			name: "responses function_call_output nested image",
			body: `{"input":[{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"go on"}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "responses function_call_output single block object",
			body: `{"input":[{"type":"function_call_output","call_id":"c1","output":{"type":"input_image","image_url":"data:image/png;base64,AAAA"}},{"type":"message","role":"user","content":[{"type":"input_text","text":"go on"}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "responses function_call_output nested audio file",
			body: `{"input":[{"type":"function_call_output","call_id":"c1","output":[{"type":"input_file","file_data":"data:audio/wav;base64,AAAA"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"go on"}]}]}`,
			cap:  "audioInput",
			want: true,
		},
		{
			name: "tool_result inside function_call_output",
			body: `{"input":[{"type":"function_call_output","call_id":"c1","output":[{"type":"tool_result","tool_use_id":"t2","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"go on"}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "nested tool_result text quoting a data URI is text",
			body: `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"snippet: data:image/png;base64,AAAA"},{"type":"text","text":"explain"}]}]}`,
			cap:  "vision",
			want: false,
		},
		{
			name: "function output string holding JSON text is text",
			body: `{"input":[{"type":"function_call_output","call_id":"c1","output":"{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,AAAA\"}"},{"type":"message","role":"user","content":[{"type":"input_text","text":"go on"}]}]}`,
			cap:  "vision",
			want: false,
		},
		{
			name: "system text quoting a data URI is text",
			body: `{"messages":[{"role":"system","content":"format example: data:image/png;base64,AAAA"},{"role":"user","content":"hello"}]}`,
			cap:  "vision",
			want: false,
		},
		{
			name: "developer text quoting a pdf data URI is text",
			body: `{"messages":[{"role":"developer","content":"example: data:application/pdf;base64,JVBERi0xLjQK"},{"role":"user","content":"hello"}]}`,
			cap:  "pdf",
			want: false,
		},
		// Positive controls: explicit structured carriers keep arming on every
		// protocol after the plain-string sniff is removed.
		{
			name: "openai structured image still counts",
			body: `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "anthropic structured image still counts",
			body: `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "gemini inline image still counts",
			body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"AAAA"}}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "attachment image still counts",
			body: `{"messages":[{"role":"user","content":"hi","attachments":[{"contentType":"image/png","url":"data:image/png;base64,AAAA"}]}]}`,
			cap:  "vision",
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps := DetectRequiredCapabilities([]byte(tt.body))
			if got := caps[tt.cap]; got != tt.want {
				t.Errorf("%s = %v, want %v (body %s)", tt.cap, got, tt.want, tt.body)
			}
		})
	}
}

// TestDetectRequiredCapabilitiesInputFileUsesActualMIME pins the file block
// fix: a Responses input_file carries file_data at the top level, and its data
// URI is the actual MIME. The old detector read only b["file"], found nothing,
// and answered PDF for an image, audio or video attachment.
func TestDetectRequiredCapabilitiesInputFileUsesActualMIME(t *testing.T) {
	tests := []struct {
		name string
		mime string
		cap  string
		want bool
	}{
		{"image", "image/png", "vision", true},
		{"audio", "audio/wav", "audioInput", true},
		{"video", "video/mp4", "videoInput", true},
		{"pdf", "application/pdf", "pdf", true},
		// A text attachment is not a PDF. The old fallback said it was.
		{"text is not pdf", "text/plain", "pdf", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"data:` + tt.mime + `;base64,AAAA"}]}]}`
			caps := DetectRequiredCapabilities([]byte(body))
			if got := caps[tt.cap]; got != tt.want {
				t.Errorf("%s = %v, want %v (mime %s)", tt.cap, got, tt.want, tt.mime)
			}
		})
	}
}

// TestDetectRequiredCapabilitiesBoundedScan pins the recursion bounds. The
// walk is structural and client-driven, so it must terminate on a pathological
// payload. Exhaustion is now a typed refusal, not "no media": the old test
// asserted the fail-open result, which is the contract this change corrects.
func TestDetectRequiredCapabilitiesBoundedScan(t *testing.T) {
	t.Run("deep nesting is refused, not reported as no media", func(t *testing.T) {
		nested := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}`
		for range 200 {
			nested = `{"type":"tool_result","content":[` + nested + `]}`
		}
		body := `{"messages":[{"role":"user","content":[` + nested + `]}]}`
		err := validateCapabilityScan([]byte(body))
		var incomplete *CapabilityScanIncompleteError
		if !errors.As(err, &incomplete) {
			t.Fatalf("validateCapabilityScan() error = %v, want *CapabilityScanIncompleteError", err)
		}
		if incomplete.Reason != scanIncompleteDepth {
			t.Errorf("reason = %q, want %q", incomplete.Reason, scanIncompleteDepth)
		}
	})

	t.Run("wide content within budget still finds media", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`{"messages":[{"role":"user","content":[`)
		b.WriteString(`{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}`)
		for range 100 {
			b.WriteString(`,{"type":"text","text":"filler"}`)
		}
		b.WriteString(`]}]}`)
		if err := validateCapabilityScan([]byte(b.String())); err != nil {
			t.Fatalf("validateCapabilityScan() error = %v, want nil", err)
		}
		if caps := DetectRequiredCapabilities([]byte(b.String())); !caps["vision"] {
			t.Fatalf("vision lost after a wide content array: %v", caps)
		}
	})
}

// TestValidateCapabilityScanRefusesLateImage is the BLOCK2 regression: with
// the node budget spent on text blocks, an image that follows was silently
// unscanned and the detector answered "no vision". The contract is now an
// explicit typed refusal before selection or dispatch, so the endpoint can
// answer 400 instead of forwarding the image to a text-only seat.
func TestValidateCapabilityScanRefusesLateImage(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"messages":[{"role":"user","content":[`)
	for i := range 1023 {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"type":"text","text":"filler"}`)
	}
	b.WriteString(`,{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	body := []byte(b.String())

	// The hazard this refuses: the partial map does not contain the image.
	if caps := DetectRequiredCapabilities(body); caps["vision"] {
		t.Fatalf("fixture premise: expected the late image to be unscanned, got %v", caps)
	}

	err := validateCapabilityScan(body)
	var incomplete *CapabilityScanIncompleteError
	if !errors.As(err, &incomplete) {
		t.Fatalf("validateCapabilityScan() error = %v, want *CapabilityScanIncompleteError", err)
	}
	if incomplete.Reason != scanIncompleteNodes {
		t.Errorf("reason = %q, want %q", incomplete.Reason, scanIncompleteNodes)
	}
}

// TestDetectRequiredCapabilitiesFileMIMEPayloadWins pins the carrier
// precedence: the data URI a translator actually reads decides the modality,
// even when a declared mime disagrees. Metadata is still used for raw bytes.
func TestDetectRequiredCapabilitiesFileMIMEPayloadWins(t *testing.T) {
	tests := []struct {
		name string
		body string
		cap  string
		want bool
	}{
		{
			name: "input_file metadata text does not mask image payload",
			body: `{"input":[{"type":"message","role":"user","content":[{"type":"input_file","mime_type":"text/plain","file_data":"data:image/png;base64,AAAA"}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "nested file metadata text does not mask image payload",
			body: `{"messages":[{"role":"user","content":[{"type":"file","mime_type":"text/plain","file":{"file_data":"data:image/png;base64,AAAA"}}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "source metadata text does not mask image payload",
			body: `{"messages":[{"role":"user","content":[{"type":"document","source":{"media_type":"text/plain","data":"data:image/png;base64,AAAA"}}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "pdf payload wins over image metadata",
			body: `{"messages":[{"role":"user","content":[{"type":"input_file","mime_type":"image/png","file_data":"data:application/pdf;base64,AAAA"}]}]}`,
			cap:  "pdf",
			want: true,
		},
		{
			name: "metadata still used for raw bytes",
			body: `{"messages":[{"role":"user","content":[{"type":"input_file","mime_type":"image/png","file_data":"AAAA"}]}]}`,
			cap:  "vision",
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps := DetectRequiredCapabilities([]byte(tt.body))
			if got := caps[tt.cap]; got != tt.want {
				t.Errorf("%s = %v, want %v (body %s)", tt.cap, got, tt.want, tt.body)
			}
		})
	}
}
