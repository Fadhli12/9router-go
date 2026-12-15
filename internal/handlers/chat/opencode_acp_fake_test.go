package chat

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// fakeOpenCodeACPSource is a tiny ACP-speaking server used as a stand-in for
// the OpenCode CLI. It answers the handshake the real CLI uses
// (initialize -> session/new -> session/set_config_option -> session/prompt)
// and, when FAKE_ACP_DUMP names a file, records the environment and the
// configuration the gateway handed it so a test can assert on them.
//
// It exists so the handler tests never depend on an installed OpenCode CLI:
// the CLI on PATH is whatever version the machine happens to have, and an
// incompatible one fails the test for a reason that has nothing to do with
// the gateway.
const fakeOpenCodeACPSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

func dumpState() {
	path := os.Getenv("FAKE_ACP_DUMP")
	if path == "" {
		return
	}
	keys := []string{
		"HOME", "USERPROFILE",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
		"OPENCODE_CONFIG_CONTENT", "OPENCODE_API_KEY",
		"OPENCODE_DISABLE_AUTOUPDATE", "OPENCODE_CONFIG_PROJECT_DISABLE",
		"HTTPS_PROXY",
	}
	env := map[string]string{}
	for _, k := range keys {
		env[k] = os.Getenv(k)
	}
	cfg, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".config", "opencode", "opencode.json"))
	wd, _ := os.Getwd()
	state := map[string]any{
		"home":       os.Getenv("HOME"),
		"workDir":    wd,
		"env":        env,
		"configFile": string(cfg),
	}
	b, _ := json.MarshalIndent(state, "", "  ")
	_ = os.WriteFile(path, b, 0o600)
}

func main() {
	dumpState()
	r := bufio.NewReader(os.Stdin)
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		method, _ := m["method"].(string)
		id := m["id"]
		switch method {
		case "initialize":
			fmt.Fprintf(w, "{\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{\"protocolVersion\":1,\"agentInfo\":{\"name\":\"fake-opencode\",\"version\":\"1\"}}}\n", id)
		case "session/new":
			result := map[string]any{
				"sessionId": "s-1",
				"configOptions": []map[string]any{{
					"id": "model", "name": "Model", "category": "model", "type": "select",
					"currentValue": "opencode/big-pickle",
					"options": []map[string]any{
						{"value": "opencode/big-pickle"},
						{"value": "opencode/mock-model"},
					},
				}},
			}
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
			fmt.Fprintln(w, string(b))
		case "session/set_config_option":
			fmt.Fprintf(w, "{\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n", id)
		case "session/prompt":
			fmt.Fprintln(w, "{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s-1\",\"update\":{\"sessionUpdate\":\"agent_message_chunk\",\"content\":{\"type\":\"text\",\"text\":\"PONG\"}}}}")
			w.Flush()
			fmt.Fprintf(w, "{\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{\"stopReason\":\"end_turn\"}}\n", id)
		}
		w.Flush()
	}
}
`

// buildFakeOpenCodeACP compiles the scripted ACP server and returns its path.
func buildFakeOpenCodeACP(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(srcPath, []byte(fakeOpenCodeACPSource), 0o600); err != nil {
		t.Fatalf("write fake opencode source: %v", err)
	}
	bin := filepath.Join(dir, "fakeopencode")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go toolchain not found: %v", err)
	}
	if out, err := exec.Command(goBin, "build", "-o", bin, srcPath).CombinedOutput(); err != nil {
		t.Fatalf("build fake opencode: %v: %s", err, out)
	}
	return bin
}

// addOpenCodeACPConnection inserts an opencode-acp connection whose
// provider-specific data points the executor at bin and home.
func addOpenCodeACPConnection(t *testing.T, database *sql.DB, id, bin, home string) {
	t.Helper()
	connData, _ := json.Marshal(map[string]any{
		"providerSpecificData": map[string]any{
			"opencodePath": bin,
			"opencodeHome": home,
		},
	})
	if _, err := database.Exec(`INSERT INTO providerConnections (id, provider, authType, name, priority, isActive, data, createdAt, updatedAt) VALUES
		(?, 'opencode-acp', 'none', 'OpenCode CLI', 0, 1, ?, '2026-07-18T00:00:00Z', '2026-07-18T00:00:00Z')`,
		id, string(connData)); err != nil {
		t.Fatalf("insert connection: %v", err)
	}
}

// fakeACPDump is what the fake server recorded: the environment the gateway
// built for the child, and the configuration files it could read.
type fakeACPDump struct {
	Home       string            `json:"home"`
	WorkDir    string            `json:"workDir"`
	Env        map[string]string `json:"env"`
	ConfigFile string            `json:"configFile"`
}

// readFakeACPDump reads and decodes the state the fake server wrote.
func readFakeACPDump(t *testing.T, path string) fakeACPDump {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fake ACP dump: %v", err)
	}
	var d fakeACPDump
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("decode fake ACP dump: %v: %s", err, raw)
	}
	return d
}
