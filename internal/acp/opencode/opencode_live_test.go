package opencode

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"9router/proxy/internal/acp"
)

// The live CLI test is opt-in: a standard `go test` run must never depend on
// an installed OpenCode CLI, its version or its signed-in state. The offline
// protocol contract is covered by the scripted server in opencode_test.go.
const (
	// liveGateEnv opts in to the real-CLI test.
	liveGateEnv = "OPENCODE_ACP_LIVE"
	// liveBinaryEnv selects the CLI binary; when unset the one on PATH is used.
	liveBinaryEnv = "OPENCODE_ACP_BINARY"
	// liveMinMajor is the oldest CLI major the gateway supports: the
	// configuration it writes uses V2 permissions
	// (agents.<name>.permissions), which a V1 CLI rejects at startup.
	liveMinMajor = 2
)

// liveOpenCodeCLI resolves the CLI an opted-in run should drive. Once the
// gate is set it fails rather than skips: a live run that asked for the test
// must be told why it cannot run, not quietly pass.
func liveOpenCodeCLI(t *testing.T) string {
	t.Helper()
	if !liveGateEnabled() {
		t.Skipf("skipping live OpenCode ACP test (set %s=1 to run)", liveGateEnv)
	}
	bin := strings.TrimSpace(os.Getenv(liveBinaryEnv))
	if bin == "" {
		found, err := exec.LookPath("opencode")
		if err != nil {
			t.Fatalf("%s=1 but no opencode CLI on PATH; set %s to an OpenCode V%d+ binary",
				liveGateEnv, liveBinaryEnv, liveMinMajor)
		}
		bin = found
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("run %s --version: %v: %s", bin, err, out)
	}
	version := strings.TrimSpace(string(out))
	major := majorVersion(t, version)
	if major < liveMinMajor {
		t.Fatalf("OpenCode CLI at %s is V%d (%s); the gateway writes V2 configuration "+
			"(agents.<name>.permissions) and a V1 CLI rejects it at startup; set %s to an "+
			"OpenCode V%d+ binary", bin, major, version, liveBinaryEnv, liveMinMajor)
	}
	return bin
}

// liveGateEnabled reports whether the opt-in variable asks for the live test.
func liveGateEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(liveGateEnv))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// majorVersion reads the first numeric component out of a version string.
func majorVersion(t *testing.T, version string) int {
	t.Helper()
	for _, field := range strings.Fields(version) {
		field = strings.TrimPrefix(field, "v")
		if field == "" || field[0] < '0' || field[0] > '9' {
			continue
		}
		major, err := strconv.Atoi(strings.SplitN(field, ".", 2)[0])
		if err == nil {
			return major
		}
	}
	t.Fatalf("cannot parse OpenCode CLI version %q", version)
	return 0
}

// TestOpenCodeACPToolCallLive drives the real OpenCode CLI through a tool
// call: the request declares one tool, the gateway publishes it over the
// loopback MCP server, and the agent calls it.
//
// The upstream is a mock that asks for the tool, so the test does not spend
// the free tier's quota and the tool call itself is deterministic.
//
// Opt in with:
//
//	OPENCODE_ACP_LIVE=1 go test ./internal/acp/opencode \
//	    -run TestOpenCodeACPToolCallLive -v
//
// Set OPENCODE_ACP_BINARY to choose the CLI (required when the V2 binary is
// not the `opencode` on PATH).
func TestOpenCodeACPToolCallLive(t *testing.T) {
	bin := liveOpenCodeCLI(t)
	upstream := newToolMock(t)

	home := t.TempDir()
	cfg := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{
			"mock": map[string]any{
				"npm":     "@ai-sdk/openai-compatible",
				"name":    "Mock",
				"options": map[string]any{"baseURL": upstream + "/v1", "apiKey": "sk-test"},
				"models":  map[string]any{"mock-model": map[string]any{"name": "Mock Model"}},
			},
		},
	}
	raw, _ := json.Marshal(cfg)
	dir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	opts := TurnOptions{
		Binary:  bin,
		Home:    home,
		WorkDir: home,
		MCPTools: []acp.MCPTool{{
			Name:        "lookup_weather",
			Description: "Look up the weather",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"city": map[string]any{"type": "string"}},
			},
		}},
	}
	var calls []string
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	err := RunTurn(ctx, opts, "mock-model",
		[]acp.PromptBlock{{Type: "text", Text: "Call the lookup_weather tool for Paris."}},
		func(ev TurnEvent) {
			if ev.Kind == acp.UpdateToolCall && ev.ToolCall != nil {
				calls = append(calls, ev.ToolCall.Name)
			}
		})
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	if len(calls) == 0 {
		t.Fatalf("the agent did not call the client's tool; calls=%v", calls)
	}
	if !strings.Contains(calls[0], "lookup_weather") {
		t.Errorf("tool call = %q, want the declared tool", calls[0])
	}
	t.Logf("tool calls: %v", calls)
}
