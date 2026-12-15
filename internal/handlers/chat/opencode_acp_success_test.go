package chat

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"9router/proxy/internal/db"
)

// TestHandleChatCompletionsOpenCodeACPSuccess drives a request through the
// whole gateway path against the scripted ACP server. The operator's own
// configuration carries a provider entry; the turn must keep it, add the
// gateway's confined agent, publish the client's tool over the bridge, and
// hand the child the isolated environment.
func TestHandleChatCompletionsOpenCodeACPSuccess(t *testing.T) {
	bin := buildFakeOpenCodeACP(t)
	home := t.TempDir()
	dumpPath := filepath.Join(t.TempDir(), "acp-dump.json")
	t.Setenv("FAKE_ACP_DUMP", dumpPath)
	// The ambient key must not reach the child: only the connection's own
	// key may.
	t.Setenv("OPENCODE_API_KEY", "ambient-key-must-not-reach-child")

	cfg := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{
			"mock": map[string]any{
				"npm":     "@ai-sdk/openai-compatible",
				"name":    "Mock",
				"options": map[string]any{"baseURL": "http://127.0.0.1:1/v1", "apiKey": "sk-test"},
				"models":  map[string]any{"mock-model": map[string]any{"name": "Mock Model"}},
			},
		},
	}
	raw, _ := json.Marshal(cfg)
	cfgDir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "opencode.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	addOpenCodeACPConnection(t, database, "conn-ocacp", bin, home)

	repo := db.NewRepo(database)
	handler := NewChatHandler(repo)

	reqBody := `{"model":"ocacp/mock-model","messages":[{"role":"user","content":"Reply with exactly: PONG"}],"tools":[{"type":"function","function":{"name":"lookup_weather","description":"Look up the weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}],"stream":false}`
	req := httptest.NewRequest("POST", "/chat/completions", strings.NewReader(reqBody))
	rec := httptest.NewRecorder()

	handler.HandleChatCompletions(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "PONG") {
		t.Fatalf("the answer did not reach the client: %s", rec.Body.String())
	}

	d := readFakeACPDump(t, dumpPath)
	if !strings.HasPrefix(d.Home, home+string(filepath.Separator)) || !strings.Contains(d.Home, ".turn-") {
		t.Errorf("child HOME = %q, want a per-turn dir under %q", d.Home, home)
	}
	if got, want := d.Env["XDG_CONFIG_HOME"], filepath.Join(d.Home, ".config"); got != want {
		t.Errorf("XDG_CONFIG_HOME = %q, want %q", got, want)
	}
	if got := d.Env["OPENCODE_API_KEY"]; got != "" {
		t.Errorf("ambient OPENCODE_API_KEY reached the child: %q", got)
	}
	if d.Env["OPENCODE_DISABLE_AUTOUPDATE"] != "true" || d.Env["OPENCODE_CONFIG_PROJECT_DISABLE"] != "true" {
		t.Errorf("isolation env missing: %v", d.Env)
	}
	wantWork, _ := filepath.EvalSymlinks(home)
	gotWork, _ := filepath.EvalSymlinks(d.WorkDir)
	if gotWork != wantWork {
		t.Errorf("work dir = %q, want the connection home %q", d.WorkDir, home)
	}
	var gatewayCfg map[string]any
	if err := json.Unmarshal([]byte(d.Env["OPENCODE_CONFIG_CONTENT"]), &gatewayCfg); err != nil {
		t.Fatalf("decode OPENCODE_CONFIG_CONTENT: %v", err)
	}
	if gatewayCfg["default_agent"] != "9router-gateway" {
		t.Errorf("default_agent = %v, want 9router-gateway", gatewayCfg["default_agent"])
	}
	mcp, _ := gatewayCfg["mcp"].(map[string]any)
	servers, _ := mcp["servers"].(map[string]any)
	bridge, _ := servers["router_client_tools"].(map[string]any)
	if url, _ := bridge["url"].(string); url == "" {
		t.Errorf("client tools were not published: %v", gatewayCfg["mcp"])
	}
	var fileCfg map[string]any
	if err := json.Unmarshal([]byte(d.ConfigFile), &fileCfg); err != nil {
		t.Fatalf("decode child config file: %v: %s", err, d.ConfigFile)
	}
	providers, _ := fileCfg["provider"].(map[string]any)
	if _, ok := providers["mock"]; !ok {
		t.Errorf("operator provider was dropped from the turn config: %s", d.ConfigFile)
	}
	t.Logf("answer: %s", rec.Body.String())
}
