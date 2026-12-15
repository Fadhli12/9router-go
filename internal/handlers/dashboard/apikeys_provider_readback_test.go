package dashboard

import (
	"bytes"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestAPIKeyProviderReadback pins the list projection used to initialize the
// policy editor. A successful write is not enough: the next GET must carry the
// restriction or a later, unrelated editor save can clear it.
func TestAPIKeyProviderReadback(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	defer cleanup()
	router := setupTestRouter(repo)
	if err := repo.UpdateSettingsRaw(map[string]any{"requireLogin": false}); err != nil {
		t.Fatalf("disable requireLogin: %v", err)
	}

	id, _ := createTestKey(t, router, "Provider-limited key")
	createTestKey(t, router, "Other key")

	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"provider restriction", "/api/keys/" + id + "/allowed-providers", `{"allowedProviders":"deepseek"}`},
		{"concurrent limit", "/api/keys/" + id + "/limit", `{"maxConcurrent":3}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, tc.path, bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("PUT %s = %d: %s", tc.path, rec.Code, rec.Body.String())
			}
		})
	}

	assertProviderReadback(t, router, id)

	// A separate rate-policy edit must not erase the provider restriction.
	req := httptest.NewRequest(http.MethodPut, "/api/keys/"+id, bytes.NewBufferString(`{"rateLimitRpm":17}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT rate policy = %d: %s", rec.Code, rec.Body.String())
	}
	assertProviderReadback(t, router, id)
}

func assertProviderReadback(t *testing.T, router http.Handler, id string) {
	t.Helper()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/keys", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/keys = %d: %s", rec.Code, rec.Body.String())
	}
	var rows []struct {
		ID               string  `json:"id"`
		AllowedProviders *string `json:"allowedProviders"`
		MaxConcurrent    *int    `json:"maxConcurrent"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("decode GET /api/keys: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("GET /api/keys returned %d rows, want 2", len(rows))
	}
	for _, row := range rows {
		if row.ID != id {
			continue
		}
		if row.AllowedProviders == nil || *row.AllowedProviders != "deepseek" {
			t.Errorf("key %s allowedProviders = %v, want deepseek", id, row.AllowedProviders)
		}
		if row.MaxConcurrent == nil || *row.MaxConcurrent != 3 {
			t.Errorf("key %s maxConcurrent = %v, want 3", id, row.MaxConcurrent)
		}
		return
	}
	t.Fatalf("GET /api/keys omitted id %s", id)
}
