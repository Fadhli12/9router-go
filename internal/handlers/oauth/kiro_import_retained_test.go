package oauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"9router/proxy/internal/db"
	proxyoauth "9router/proxy/internal/proxy/oauth"
)

// Import validation has no current token to ride on: a fail-soft refresh mints
// nothing, so it must answer "unavailable" instead of importing an empty
// credential under a fabricated 3600s expiry.
func TestHandleKiroImport_RetainedTokenIsUnavailable(t *testing.T) {
	database, cleanup := setupOAuthTestDB(t)
	defer cleanup()
	handler := NewOAuthHandler(db.NewRepo(database))

	original := proxyoauth.Get("kiro")
	proxyoauth.ResetRefreshCache()
	proxyoauth.ResetRefreshSlots()
	proxyoauth.Register("kiro", func(context.Context, *proxyoauth.Params) (*proxyoauth.TokenResult, error) {
		return &proxyoauth.TokenResult{RetainedToken: true}, nil
	})
	t.Cleanup(func() {
		if original != nil {
			proxyoauth.Register("kiro", original)
		} else {
			proxyoauth.Unregister("kiro")
		}
		proxyoauth.ResetRefreshCache()
		proxyoauth.ResetRefreshSlots()
	})

	req := httptest.NewRequest(http.MethodPost, "/api/oauth/kiro/import", strings.NewReader(`{"refreshToken":"rt"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.HandleKiroImport(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	var count int
	if err := database.QueryRow(`SELECT COUNT(*) FROM providerConnections`).Scan(&count); err != nil {
		t.Fatalf("count connections: %v", err)
	}
	if count != 0 {
		t.Fatalf("imported %d connection(s) from a retained token, want 0", count)
	}
}
