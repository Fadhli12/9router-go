package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"9router/proxy/internal/auth"
	"9router/proxy/internal/db"
	"9router/proxy/internal/handlers/dashboard"

	"github.com/go-chi/chi/v5"
)

// customDashboardRoutes are the dashboard endpoints this build carries on top
// of upstream's split. They must exist on BOTH route tables:
//
//   - dashboard.RegisterRoutes, the table the dashboard package's own tests
//     mount, and
//   - the production router SetupServerRouter builds, because a route added to
//     the first table alone answers 200 in a unit test and 404 on a real boot.
//
// The resilience trio is also covered by TestSetupServerRouter_ResilienceRoutesAreLive;
// this table is the parity guard for the key-governance trio, which had no
// production-side test at all.
var customDashboardRoutes = []string{
	"GET /api/resilience",
	"POST /api/resilience/reset",
	"POST /api/resilience/suspensions/clear",
	"GET /api/keys/concurrency",
	"PUT /api/keys/{id}/limit",
	"PUT /api/keys/{id}/allowed-providers",
}

// TestSetupServerRouter_KeysRoutesAreLive proves the key-governance endpoints
// are registered on the router the server actually mounts, and that their
// handlers run: an unknown key id still answers 200 from the handler, while a
// missing route is chi's plain-text 404.
func TestSetupServerRouter_KeysRoutesAreLive(t *testing.T) {
	t.Setenv("JWT_SECRET", "keys-router-test-secret")
	database, cleanup := setupTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)

	r := chi.NewRouter()
	SetupServerRouter(r, repo, nil)

	token, err := auth.Sign("keys-router-test-secret", time.Now())
	if err != nil {
		t.Fatalf("sign session token: %v", err)
	}

	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/keys/concurrency", ""},
		{http.MethodPut, "/api/keys/missing-key/limit", `{"maxConcurrent":1}`},
		{http.MethodPut, "/api/keys/missing-key/allowed-providers", `{"allowedProviders":"opencode"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: token})
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if isChiNotFound(rec) {
			t.Errorf("%s %s is not registered on the production router: %s",
				tc.method, tc.path, strings.TrimSpace(rec.Body.String()))
			continue
		}
		if rec.Code != http.StatusOK {
			t.Errorf("%s %s status = %d, want %d; body = %s",
				tc.method, tc.path, rec.Code, http.StatusOK, strings.TrimSpace(rec.Body.String()))
		}
	}
}

// TestDashboardRouteParity_CustomRoutes compares the production route table
// against dashboard.RegisterRoutes for the custom endpoints. It fails when one
// table gains a route the other lost, which is the drift that made the
// resilience latch one-way and left the key-governance routes tests-only.
func TestDashboardRouteParity_CustomRoutes(t *testing.T) {
	t.Setenv("JWT_SECRET", "route-parity-test-secret")
	database, cleanup := setupTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)

	production := chi.NewRouter()
	SetupServerRouter(production, repo, nil)

	registerRoutes := chi.NewRouter()
	dashboard.RegisterRoutes(registerRoutes, dashboard.NewDashboardHandler(repo, nil))

	collect := func(t *testing.T, r chi.Router) map[string]bool {
		t.Helper()
		seen := make(map[string]bool)
		err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			seen[method+" "+route] = true
			return nil
		})
		if err != nil {
			t.Fatalf("walk routes: %v", err)
		}
		return seen
	}
	productionRoutes := collect(t, production)
	testsOnlyRoutes := collect(t, registerRoutes)

	for _, route := range customDashboardRoutes {
		if !testsOnlyRoutes[route] {
			t.Errorf("%s missing from dashboard.RegisterRoutes", route)
		}
		if !productionRoutes[route] {
			t.Errorf("%s missing from the production router", route)
		}
	}
}
