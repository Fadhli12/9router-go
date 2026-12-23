package dashboard

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	json "encoding/json/v2"

	"9router/proxy/internal/tokensaver"
)

func TestDashboard_HandleTestRTK(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	defer cleanup()
	h := NewDashboardHandler(repo)

	body := []byte(`{"text":"diff --git a/foo.go b/foo.go\n--- a/foo.go\n+++ b/foo.go\n@@ -1 +1 @@\n-old\n+new"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/tokensaver/rtk/test", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	h.HandleTestRTK(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got: %d (%s)", rec.Code, rec.Body.String())
	}

	var res map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if cat, _ := res["detectedCategory"].(string); cat != "git" {
		t.Errorf("expected detectedCategory = 'git', got: %v", cat)
	}
	if _, ok := res["originalTokens"]; !ok {
		t.Errorf("expected originalTokens in response")
	}
	if _, ok := res["compressedTokens"]; !ok {
		t.Errorf("expected compressedTokens in response")
	}
}

func TestDashboard_HandleGetRTKFilters(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	defer cleanup()
	h := NewDashboardHandler(repo)

	req := httptest.NewRequest(http.MethodGet, "/api/tokensaver/rtk/filters", nil)
	rec := httptest.NewRecorder()

	h.HandleGetRTKFilters(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got: %d (%s)", rec.Code, rec.Body.String())
	}

	var res struct {
		Filters []struct {
			ID       string `json:"id"`
			Label    string `json:"label"`
			Category string `json:"category"`
			Enabled  bool   `json:"enabled"`
		} `json:"filters"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	// The catalog is the embedded filters/*.json set, not a hand-maintained
	// count: upstream 66143dafa added filters (uv-sync and terraform apply among
	// them) and the old literal went stale, failing the endpoint for returning
	// every filter. Compare the response against the loaded catalog exactly, so
	// a dropped, duplicated or renamed filter still fails.
	catalog := tokensaver.LoadFilters()
	if len(res.Filters) != len(catalog) {
		t.Fatalf("filters = %d, want %d (the embedded catalog)", len(res.Filters), len(catalog))
	}
	want := make(map[string]string, len(catalog))
	for _, f := range catalog {
		want[f.ID] = f.Category
	}
	seen := make(map[string]bool, len(res.Filters))
	for _, f := range res.Filters {
		if seen[f.ID] {
			t.Errorf("filter %q served twice", f.ID)
			continue
		}
		seen[f.ID] = true
		category, ok := want[f.ID]
		if !ok {
			t.Errorf("filter %q is not in the embedded catalog", f.ID)
			continue
		}
		if f.Category != category {
			t.Errorf("filter %q category = %q, want %q", f.ID, f.Category, category)
		}
	}
	for id := range want {
		if !seen[id] {
			t.Errorf("filter %q missing from the response", id)
		}
	}
	// The ping filter is pinned by id so its presence in the operator-facing
	// catalog is asserted, not just the count. The build filters and the
	// ts-test filters ride the same dispatch, so pin one of each too.
	found := map[string]bool{}
	for _, f := range res.Filters {
		found[f.ID] = true
	}
	for _, id := range []string{"ping", "build-go", "build-cpp", "build-ninja", "test-coverage", "kubectl-logs", "hexdump", "devserver-requests", "npm-ls", "docker-compose"} {
		if !found[id] {
			t.Errorf("%s filter missing from the RTK filter catalog", id)
		}
	}
}

func TestDashboard_HandleTestCaveman_PromptPreview(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	defer cleanup()
	h := NewDashboardHandler(repo)

	// Mode preview / empty text
	body := []byte(`{"level":"full","language":"id"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/tokensaver/caveman/test", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	h.HandleTestCaveman(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got: %d (%s)", rec.Code, rec.Body.String())
	}

	var res TestCavemanResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if !strings.Contains(res.Text, "manusia purba") {
		t.Errorf("expected Indonesian caveman prompt, got: %s", res.Text)
	}
}

func TestDashboard_HandleTestCaveman_InputCompression(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	defer cleanup()
	h := NewDashboardHandler(repo)

	body := []byte(`{"text":"Hello, can you please help me to fix the database bug? Thank you!"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/tokensaver/caveman/test", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	h.HandleTestCaveman(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got: %d (%s)", rec.Code, rec.Body.String())
	}

	var res TestCavemanResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if !strings.Contains(res.Text, "fix the database bug?") {
		t.Errorf("expected compressed substance, got: %s", res.Text)
	}
	if res.OriginalTokens <= res.CompressedTokens {
		t.Errorf("expected originalTokens (%d) > compressedTokens (%d)", res.OriginalTokens, res.CompressedTokens)
	}
	if res.SavedPct <= 0 {
		t.Errorf("expected savedPct > 0, got: %f", res.SavedPct)
	}
}
