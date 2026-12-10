package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseKiroRelease(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantVersion string
		wantPubDate string
	}{
		{
			name:        "live win32 metadata shape",
			body:        `{"currentRelease":"1.7.2","releases":[{"version":"1.7.2","updateTo":{"version":"1.7.2","pub_date":"2026-12-09","notes":"Kiro-win32-x64-user-1.7.2","name":"Kiro-win32-x64-user-1.7.2","url":"https://prod.download.desktop.kiro.dev/releases/stable/win32-x64/signed/1.7.2/kiro-ide-1.7.2-stable-win32-x64.exe"}}]}`,
			wantVersion: "1.7.2",
			wantPubDate: "2026-12-09",
		},
		{
			name:        "falls back to releases array when currentRelease is absent",
			body:        `{"releases":[{"version":"1.8.0","updateTo":{"version":"1.8.0","pub_date":"2026-12-15"}}]}`,
			wantVersion: "1.8.0",
			wantPubDate: "2026-12-15",
		},
		{
			name:        "malformed json yields empty version",
			body:        `<?xml version="1.0"?><Error><Code>AccessDenied</Code></Error>`,
			wantVersion: "",
			wantPubDate: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseKiroRelease(tt.body)
			if got.Version != tt.wantVersion {
				t.Errorf("Version = %q, want %q", got.Version, tt.wantVersion)
			}
			if got.PubDate != tt.wantPubDate {
				t.Errorf("PubDate = %q, want %q", got.PubDate, tt.wantPubDate)
			}
		})
	}
}

func TestFetchKiroReleaseUpdatesLastSeen(t *testing.T) {
	ResetKiroRelease()
	t.Cleanup(ResetKiroRelease)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"currentRelease":"1.7.5","releases":[{"version":"1.7.5","updateTo":{"pub_date":"2026-12-10"}}]}`))
	}))
	defer srv.Close()

	rel, err := fetchKiroReleaseFrom(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("fetchKiroReleaseFrom() error = %v", err)
	}
	if rel.Version != "1.7.5" {
		t.Fatalf("rel.Version = %q, want 1.7.5", rel.Version)
	}
	last, seenAt := LastKiroRelease()
	if seenAt.IsZero() || last.Version != "1.7.5" {
		t.Errorf("LastKiroRelease() = (%+v, %v), want version 1.7.5", last, seenAt)
	}
}
