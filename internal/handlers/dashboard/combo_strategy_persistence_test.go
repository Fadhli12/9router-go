package dashboard

import (
	"net/http"
	"testing"

	"9router/proxy/internal/db"
)

func TestComboStrategyPersistence(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	defer cleanup()
	router := setupTestRouter(repo)
	setGlobal := func(strategy string) {
		t.Helper()
		if err := repo.UpdateSettingsRaw(map[string]any{"comboStrategy": strategy}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id, want string) {
		t.Helper()
		combo, err := repo.GetComboById(id)
		if err != nil || combo == nil {
			t.Fatalf("GetComboById(%q): combo=%+v err=%v", id, combo, err)
		}
		if combo.Strategy != want {
			t.Fatalf("combo %q strategy = %q, want %q", id, combo.Strategy, want)
		}
	}
	setGlobal("round-robin")
	for _, tt := range []struct{ id, strategy, want string }{
		{"explicit", "fallback", "fallback"},
		{"inherited", "", "round-robin"},
		{"edited", "random", "random"},
	} {
		body := map[string]any{"id": tt.id, "name": tt.id, "models": []string{"openai/gpt-4o"}}
		if tt.strategy != "" {
			body["strategy"] = tt.strategy
		}
		if rec := postJSON(t, router, "/api/combos", body); rec.Code != http.StatusOK {
			t.Fatalf("create %s: %d %s", tt.id, rec.Code, rec.Body)
		}
		check(tt.id, tt.want)
	}
	if rec := putJSON(t, router, "/api/combos/edited", map[string]any{"strategy": "fallback"}); rec.Code != http.StatusOK {
		t.Fatalf("set explicit fallback: %d %s", rec.Code, rec.Body)
	}
	check("edited", "fallback")
	for _, id := range []string{"edited", "inherited"} {
		if rec := putJSON(t, router, "/api/combos/"+id, map[string]any{"customPrompt": "example"}); rec.Code != http.StatusOK {
			t.Fatalf("edit %s without strategy: %d %s", id, rec.Code, rec.Body)
		}
	}
	setGlobal("random")
	check("edited", "fallback")
	check("inherited", "random")

	if err := repo.SetComboStrategy("edited", db.ComboStrategy{FirstTokenTimeoutMs: 100}); err != nil {
		t.Fatal(err)
	}
	if rec := putJSON(t, router, "/api/combos/edited", map[string]any{"name": "renamed"}); rec.Code != http.StatusOK {
		t.Fatalf("rename without strategy: %d %s", rec.Code, rec.Body)
	}
	check("edited", "fallback")
	if rec := putJSON(t, router, "/api/combos/edited", map[string]any{"strategy": "inherit"}); rec.Code != http.StatusOK {
		t.Fatalf("inherit: %d %s", rec.Code, rec.Body)
	}
	check("edited", "random")
	raw, err := repo.GetSettingsRaw()
	if err != nil {
		t.Fatal(err)
	}
	strategies, _ := raw["comboStrategies"].(map[string]any)
	renamed, _ := strategies["renamed"].(map[string]any)
	if got := renamed["firstTokenTimeoutMs"]; got != float64(100) {
		t.Fatalf("inherit changed stored timeout to %v, want 100 (entry: %v)", got, renamed)
	}
	settings, err := repo.GetSettings()
	if err != nil || settings == nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if got := settings.ComboStrategies["renamed"].FirstTokenTimeoutMs; got != 100 {
		t.Fatalf("parsed timeout = %d, want 100", got)
	}
	if _, ok := strategies["edited"]; ok {
		t.Fatal("rename left settings under the old name")
	}
	if err := repo.DeleteCombo("explicit"); err != nil {
		t.Fatal(err)
	}
	if rec := postJSON(t, router, "/api/combos", map[string]any{"id": "recreated", "name": "explicit"}); rec.Code != http.StatusOK {
		t.Fatalf("recreate: %d %s", rec.Code, rec.Body)
	}
	check("recreated", "random")
}
