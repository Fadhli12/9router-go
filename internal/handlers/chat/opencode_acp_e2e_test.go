package chat

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"9router/proxy/internal/db"
)

// TestHandleChatCompletionsOpenCodeACP drives a request through the whole
// gateway path — the model id, the provider resolution, the executor and the
// ACP subprocess — against the scripted ACP server, never the real OpenCode
// CLI. The binary is supplied through the connection, so the test does not
// depend on what (if anything) is installed on the machine.
func TestHandleChatCompletionsOpenCodeACP(t *testing.T) {
	bin := buildFakeOpenCodeACP(t)
	home := t.TempDir()
	database, cleanup := setupChatTestDB(t)
	defer cleanup()

	addOpenCodeACPConnection(t, database, "conn-ocacp", bin, home)

	repo := db.NewRepo(database)
	handler := NewChatHandler(repo)

	reqBody := `{"model":"ocacp/big-pickle","messages":[{"role":"user","content":"Reply with exactly: PONG"}],"stream":false}`
	req := httptest.NewRequest("POST", "/chat/completions", strings.NewReader(reqBody))
	rec := httptest.NewRecorder()

	handler.HandleChatCompletions(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v: %s", err, rec.Body.String())
	}
	choices, _ := resp["choices"].([]any)
	if len(choices) == 0 {
		t.Fatalf("no choices: %s", rec.Body.String())
	}
	t.Logf("answer: %s", rec.Body.String())
}
