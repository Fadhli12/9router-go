package handlers

import (
	"database/sql"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlers/dashboard"
)

// The dashboard ban check is only useful if it asks the engine that serves
// public traffic. SetupDashboardRoutes has to hand the ChatProbe the same
// *chat.ChatHandler SetupRoutes built; when it does not, POST
// /api/connections/{id}/ban-check answers 503 "chat engine not wired" and the
// operator gets no verdict at all.
//
// A unit test on the dashboard handler cannot see this: it constructs
// DashboardHandler with a ChatProbe of its own, so it passes whether or not the
// production route table wires one. What separates the two is the mounted
// route, so the contract asserted here is the HTTP answer of the real
// SetupDashboardRoutes table, with a real engine behind it and a fake upstream
// the seeded connection points at.
func TestSetupDashboardRoutes_WiresEngineChatProbe(t *testing.T) {
	database, cleanup := setupTestDB(t)
	defer cleanup()

	repo := db.NewRepo(database)

	// A fake upstream: the ban check must reach *this* server through the
	// seeded connection, never a real provider host. It records what arrived
	// so the test can tell an engine-backed probe from a verdict invented
	// without one.
	var (
		hits  atomic.Int32
		path  atomic.Value
		model atomic.Value
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		path.Store(r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &payload)
		model.Store(payload.Model)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp-ban","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer upstream.Close()

	// deepseek is a registry provider with a static catalog, so
	// providerServesModel accepts deepseek-chat, and its OpenAI wire is the
	// default lane the fake upstream answers.
	const (
		connID   = "conn-ban-check"
		provider = "deepseek"
		modelID  = "deepseek-chat"
	)
	seedBanCheckConnection(t, database, connID, provider, upstream.URL+"/chat/completions")

	// The stored row must carry the fake URL: an empty baseUrl would fall back
	// to the registry host and turn this into a live call.
	stored, err := repo.GetProviderConnectionByID(connID)
	if err != nil || stored == nil {
		t.Fatalf("read back connection %s: conn=%v err=%v", connID, stored, err)
	}
	if !strings.Contains(stored.Data, upstream.URL) {
		t.Fatalf("connection %s stored data %q, want it to carry the fake upstream URL %q", connID, stored.Data, upstream.URL)
	}

	postBanCheck := func(t *testing.T, r chi.Router) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/connections/"+connID+"/ban-check",
			strings.NewReader(`{"model":"`+modelID+`"}`))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// Control: with no engine handed in, the route must say so rather than
	// answer a verdict it never ran. This is the failure the wiring prevents.
	t.Run("no engine answers 503 instead of a verdict", func(t *testing.T) {
		r := chi.NewRouter()
		SetupDashboardRoutes(r, repo, nil)

		rec := postBanCheck(t, r)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (body %q)", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "chat engine not wired") {
			t.Errorf("body %q does not name the missing engine", rec.Body.String())
		}
		if got := hits.Load(); got != 0 {
			t.Errorf("upstream was dialled %d times with no engine wired, want 0", got)
		}
	})

	t.Run("engine handler returns the upstream verdict", func(t *testing.T) {
		engineChatH := SetupRoutes(chi.NewRouter(), repo, nil)
		if engineChatH == nil {
			t.Fatal("SetupRoutes returned nil; there is no engine to wire")
		}

		r := chi.NewRouter()
		SetupDashboardRoutes(r, repo, engineChatH)

		rec := postBanCheck(t, r)
		if rec.Code == http.StatusServiceUnavailable {
			t.Fatalf("status = 503: the dashboard still has no chat probe (body %q)", rec.Body.String())
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %q)", rec.Code, rec.Body.String())
		}

		var resp dashboard.BanCheckResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		if resp.State != "lifted" {
			t.Fatalf("state = %q, want lifted for a 200 upstream (body %q)", resp.State, rec.Body.String())
		}

		// The verdict must come from the engine reaching the fake upstream on
		// the named account, not from a probe that short-circuited.
		if got := hits.Load(); got != 1 {
			t.Errorf("upstream hits = %d, want 1", got)
		}
		if got, _ := path.Load().(string); !strings.HasSuffix(got, "/chat/completions") {
			t.Errorf("upstream path = %q, want a /chat/completions route", got)
		}
		if got, _ := model.Load().(string); got != modelID {
			t.Errorf("upstream model = %q, want %q", got, modelID)
		}
	})
}

// seedBanCheckConnection stores an active API-key connection whose baseUrl is
// the fake upstream, the same shape the integration harness seeds.
func seedBanCheckConnection(t *testing.T, database *sql.DB, connID, provider, baseURL string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"apiKey": "sk-ban-check", "baseUrl": baseURL})
	if err != nil {
		t.Fatalf("encode connection data: %v", err)
	}
	_, err = database.Exec(
		`INSERT INTO providerConnections (id, provider, authType, name, priority, isActive, data, createdAt, updatedAt)
		 VALUES (?, ?, 'apikey', 'Ban Check', 1, 1, ?, '2026-07-18T00:00:00Z', '2026-07-18T00:00:00Z')`,
		connID, provider, string(data))
	if err != nil {
		t.Fatalf("seed connection %s: %v", connID, err)
	}
}
