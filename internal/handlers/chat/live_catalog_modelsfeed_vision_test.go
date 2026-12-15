package chat

import (
	"testing"
)

func TestParseModelsFeedLiveModelsVisionPresence(t *testing.T) {
	tests := []struct {
		name     string
		entry    string
		wantCaps bool
		want     bool
		known    bool
	}{
		{
			name:     "capabilities vision true",
			entry:    `{"id":"m","capabilities":{"vision":true}}`,
			wantCaps: true, want: true, known: true,
		},
		{
			name:     "capabilities vision false is explicit",
			entry:    `{"id":"m","capabilities":{"vision":false}}`,
			wantCaps: true, want: false, known: true,
		},
		{
			name:     "modalities input includes image",
			entry:    `{"id":"m","modalities":{"input":["text","image"]}}`,
			wantCaps: true, want: true, known: true,
		},
		{
			name:     "modalities input without image is explicit",
			entry:    `{"id":"m","modalities":{"input":["text"]}}`,
			wantCaps: true, want: false, known: true,
		},
		{
			name:     "capabilities wins over modalities",
			entry:    `{"id":"m","capabilities":{"vision":false},"modalities":{"input":["image"]}}`,
			wantCaps: true, want: false, known: true,
		},
		{
			name:     "absent vision stays unknown",
			entry:    `{"id":"m","context_length":1000}`,
			wantCaps: false,
		},
		{
			name:     "unrelated capabilities stay unknown",
			entry:    `{"id":"m","capabilities":{"completion_chat":true}}`,
			wantCaps: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			models := parseModelsFeedLiveModels([]byte(`{"data":[` + tt.entry + `]}`))
			if len(models) != 1 {
				t.Fatalf("parsed %d models, want 1", len(models))
			}
			caps := models[0].Capabilities
			if (caps != nil) != tt.wantCaps {
				t.Fatalf("Capabilities = %+v, want present=%v", caps, tt.wantCaps)
			}
			if caps == nil {
				return
			}
			if caps.Vision != tt.want || caps.VisionKnown != tt.known {
				t.Fatalf("Vision = %v known=%v, want %v/%v", caps.Vision, caps.VisionKnown, tt.want, tt.known)
			}
		})
	}
}
