package dashboard

import (
	"net/http"
	"strings"
	"testing"
)

func TestComboStrategyWriteFailureRollsBack(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	defer cleanup()
	router := setupTestRouter(repo)
	if err := repo.CreateCombo("keep", "keep", "chat", `["openai/gpt-4o"]`, "round-robin", "old prompt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RawDB().Exec(`CREATE TRIGGER reject_combo_settings BEFORE INSERT ON settings
		BEGIN SELECT RAISE(ABORT, 'forced combo settings failure'); END`); err != nil {
		t.Fatal(err)
	}

	create := postJSON(t, router, "/api/combos", map[string]any{
		"id": "new", "name": "new", "models": []string{"openai/gpt-4o"}, "strategy": "fallback",
	})
	if create.Code != http.StatusInternalServerError || !strings.Contains(create.Body.String(), "forced combo settings failure") {
		t.Fatalf("create: %d %s", create.Code, create.Body)
	}
	if combo, err := repo.GetComboById("new"); err != nil || combo != nil {
		t.Fatalf("failed create persisted: combo=%+v err=%v", combo, err)
	}

	update := putJSON(t, router, "/api/combos/keep", map[string]any{
		"name": "renamed", "models": []string{"openai/gpt-4o-mini"}, "strategy": "fallback", "customPrompt": "new prompt",
	})
	if update.Code != http.StatusInternalServerError || !strings.Contains(update.Body.String(), "forced combo settings failure") {
		t.Fatalf("update: %d %s", update.Code, update.Body)
	}
	combo, err := repo.GetComboById("keep")
	if combo == nil || err != nil || combo.Name != "keep" || combo.Strategy != "round-robin" ||
		combo.CustomPrompt != "old prompt" || combo.Models != `["openai/gpt-4o"]` {
		t.Fatalf("failed update changed original: combo=%+v err=%v", combo, err)
	}
	settings, err := repo.GetSettings()
	if err != nil || settings == nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if _, ok := settings.ComboStrategies["renamed"]; ok {
		t.Fatal("failed update persisted renamed strategy")
	}
}
