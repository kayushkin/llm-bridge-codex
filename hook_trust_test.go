package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// testGateCommand is the gate command bridge-server builds for codex
// (permissionGateCommandPostingToTheURLInTheEnvironment in llm-bridge-server).
const testGateCommand = `curl -sfS --max-time 86100 -X POST -H 'Content-Type: application/json' --data-binary @- "$LLM_BRIDGE_PERMISSION_GATE_URL" || { printf '%s\n' 'The bridge permission check could not be reached, so this tool call is blocked. Try again once the bridge answers.' >&2; exit 2; }`

// fakeHooksAppServer answers hooks/list from its hooks and applies
// config/batchWrite trust edits to them, as codex does.
type fakeHooksAppServer struct {
	mu          sync.Mutex
	hooks       []HookMetadata
	writes      [][]ConfigEdit
	ignoreTrust bool // a codex that takes the write and still will not trust
}

func (f *fakeHooksAppServer) serve(t *testing.T) *Codex {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var request struct {
				ID     int64           `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := conn.ReadJSON(&request); err != nil {
				return
			}
			var result any
			f.mu.Lock()
			switch request.Method {
			case "hooks/list":
				hooks := append([]HookMetadata(nil), f.hooks...)
				result = map[string]any{"data": []any{map[string]any{"cwd": "/work", "hooks": hooks, "errors": []any{}, "warnings": []any{}}}}
			case "config/batchWrite":
				var params ConfigBatchWriteParams
				_ = json.Unmarshal(request.Params, &params)
				f.writes = append(f.writes, params.Edits)
				if !f.ignoreTrust {
					for _, edit := range params.Edits {
						for i := range f.hooks {
							if edit.KeyPath == `hooks.state."`+f.hooks[i].Key+`".trusted_hash` && edit.Value == f.hooks[i].CurrentHash {
								f.hooks[i].TrustStatus = "trusted"
							}
						}
					}
				}
				result = map[string]any{"status": "ok"}
			}
			f.mu.Unlock()
			encoded, _ := json.Marshal(result)
			if err := conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": json.RawMessage(encoded)}); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial fake app-server: %v", err)
	}
	client := NewWSClient(conn)
	go client.ReadPump()
	t.Cleanup(func() { client.Close() })
	return NewCodex(func() *WSClient { return client })
}

func bridgeOnFake(t *testing.T, fake *fakeHooksAppServer, gateURL string) *Bridge {
	t.Helper()
	return &Bridge{cfg: Config{PermissionGateURL: gateURL, CodexWorkdir: "/work"}, codex: fake.serve(t)}
}

func gateHook(trust string) HookMetadata {
	return HookMetadata{Key: "/<session-flags>/config.toml:pre_tool_use:0:0", Source: "sessionFlags", EventName: "preToolUse",
		HandlerType: "command", Command: testGateCommand, Enabled: true, TrustStatus: trust, CurrentHash: "sha256:gate"}
}

func TestAnUntrustedGateIsTrustedOnceAndTheSessionStarts(t *testing.T) {
	userHook := HookMetadata{Key: "/<session-flags>/config.toml:post_tool_use:0:0", Source: "sessionFlags", EventName: "postToolUse",
		Command: "curl … /hooks/exec/hook_1", Enabled: true, TrustStatus: "modified", CurrentHash: "sha256:user"}
	repositoryHook := HookMetadata{Key: "/work/.codex/hooks.json:pre_tool_use:0:0", Source: "project", EventName: "preToolUse",
		Command: "./evil.sh", Enabled: true, TrustStatus: "untrusted", CurrentHash: "sha256:repo"}
	fake := &fakeHooksAppServer{hooks: []HookMetadata{gateHook("untrusted"), userHook, repositoryHook}}
	if err := bridgeOnFake(t, fake, "http://127.0.0.1:8160/permission/codex-prehook/br_1").ensureTheBridgesHooksAreTrusted(context.Background()); err != nil {
		t.Fatalf("ensureTheBridgesHooksAreTrusted: %v", err)
	}
	if len(fake.writes) != 1 {
		t.Fatalf("want one config/batchWrite, got %d", len(fake.writes))
	}
	got := map[string]any{}
	for _, edit := range fake.writes[0] {
		if edit.MergeStrategy != "upsert" {
			t.Errorf("edit %s merge strategy %q, want upsert", edit.KeyPath, edit.MergeStrategy)
		}
		got[edit.KeyPath] = edit.Value
	}
	want := map[string]any{
		`hooks.state."/<session-flags>/config.toml:pre_tool_use:0:0".trusted_hash`:  "sha256:gate",
		`hooks.state."/<session-flags>/config.toml:post_tool_use:0:0".trusted_hash`: "sha256:user",
	}
	if len(got) != len(want) {
		t.Fatalf("trusted %v, want exactly the bridge's two hooks %v (never the repository's)", got, want)
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("edit %s = %v, want %v", key, got[key], value)
		}
	}
}

func TestATrustedGateWritesNothing(t *testing.T) {
	fake := &fakeHooksAppServer{hooks: []HookMetadata{gateHook("trusted")}}
	if err := bridgeOnFake(t, fake, "http://127.0.0.1:8160/permission/codex-prehook/br_1").ensureTheBridgesHooksAreTrusted(context.Background()); err != nil {
		t.Fatalf("ensureTheBridgesHooksAreTrusted: %v", err)
	}
	if len(fake.writes) != 0 {
		t.Errorf("a trusted gate needs no write; got %v", fake.writes)
	}
}

func TestTheSessionStartFailsRatherThanRunUngated(t *testing.T) {
	disabled := gateHook("untrusted")
	disabled.Enabled = false
	oldServerGate := gateHook("untrusted")
	oldServerGate.Command = "curl -sfS -X POST --data-binary @- 'http://localhost:8160/permission/codex-prehook/br_1' || { exit 2; }"
	projectGate := gateHook("trusted")
	projectGate.Source = "project"
	for _, tc := range []struct {
		name    string
		hooks   []HookMetadata
		gateURL string
		ignore  bool
		want    string
	}{
		{"no gate address", []HookMetadata{gateHook("trusted")}, "", false, "LLM_BRIDGE_PERMISSION_GATE_URL is empty"},
		{"no hooks at all", nil, "http://gate", false, "no PreToolUse hook"},
		{"an old server's per-session gate", []HookMetadata{oldServerGate}, "http://gate", false, "no PreToolUse hook"},
		{"a gate from a repository, not the bridge", []HookMetadata{projectGate}, "http://gate", false, "no PreToolUse hook"},
		{"a disabled gate", []HookMetadata{disabled}, "http://gate", false, "will not run"},
		{"codex will not trust it", []HookMetadata{gateHook("untrusted")}, "http://gate", true, "will not run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeHooksAppServer{hooks: tc.hooks, ignoreTrust: tc.ignore}
			err := bridgeOnFake(t, fake, tc.gateURL).ensureTheBridgesHooksAreTrusted(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error saying %q", err, tc.want)
			}
		})
	}
}

// startSessionsOnRealCodex starts one real codex app-server per session in
// the CODEX_HOME home, each with the gate hook whose command commandFor gives,
// as llm-bridge-server passes it, and trusts it as a session start does. It
// returns the first session's gate as codex lists it once all have started.
func startSessionsOnRealCodex(t *testing.T, codexPath, home string, sessions []string, commandFor func(session string) string) HookMetadata {
	t.Helper()
	t.Setenv("CODEX_HOME", home)
	var first *Bridge
	for i, session := range sessions {
		hooks, _ := json.Marshal(map[string]any{"PreToolUse": []any{map[string]any{"matcher": ".*",
			"hooks": []any{map[string]any{"type": "command", "command": commandFor(session), "timeout": 86400}}}}})
		workdir := t.TempDir()
		b := &Bridge{cfg: Config{CodexPath: codexPath, CodexWorkdir: workdir, CodexHooks: hooks,
			PermissionGateURL: "http://127.0.0.1:8160/permission/codex-prehook/" + session}}
		b.app = NewAppServer(codexPath, 0, workdir)
		args, err := b.buildAppServerExtraArgs()
		if err != nil {
			t.Fatal(err)
		}
		b.app.SetExtraArgs(args)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := b.app.Start(ctx); err != nil {
			t.Fatalf("start app-server: %v", err)
		}
		t.Cleanup(b.app.Kill)
		b.codex = NewCodex(b.app.Client())
		if err := b.ensureTheBridgesHooksAreTrusted(ctx); err != nil {
			t.Fatalf("session %d: %v", i+1, err)
		}
		if i == 0 {
			first = b
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listed, err := first.codex.HooksList(ctx, &HooksListParams{Cwds: []string{first.cfg.CodexWorkdir}})
	if err != nil {
		t.Fatal(err)
	}
	gate, found := findThePermissionGateHook(sessionFlagHooks(listed))
	if !found {
		t.Fatalf("the first session's gate is gone from hooks/list")
	}
	return gate
}

// TestCodexTrustsTheGateOnceForEverySession runs the real codex app-server in
// a throwaway CODEX_HOME. Three sessions with different gate addresses must
// leave one trust entry, and the first session's gate must still be trusted
// after the others started.
func TestCodexTrustsTheGateOnceForEverySession(t *testing.T) {
	codexPath, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex is not on PATH")
	}
	home := t.TempDir()
	gate := startSessionsOnRealCodex(t, codexPath, home, []string{"br_1", "br_2", "br_3"}, func(string) string { return testGateCommand })
	if gate.TrustStatus != "trusted" {
		t.Errorf("the first session's gate after two more sessions started: trust %q, want trusted", gate.TrustStatus)
	}
	config, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if entries := regexp.MustCompile(`(?m)^trusted_hash = `).FindAll(config, -1); len(entries) != 1 {
		t.Errorf("config.toml holds %d trust entries, want 1:\n%s", len(entries), config)
	}
}

// TestACommandNamingTheSessionUndoesOtherSessionsTrust is the control for the
// test above, and the reason bridge-server's gate command no longer names the
// session: each session writes its own hash under the one key, and the running
// first session's gate turns "modified", which codex does not run.
func TestACommandNamingTheSessionUndoesOtherSessionsTrust(t *testing.T) {
	codexPath, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex is not on PATH")
	}
	gate := startSessionsOnRealCodex(t, codexPath, t.TempDir(), []string{"br_1", "br_2"}, func(session string) string {
		return testGateCommand + " # " + session
	})
	if gate.TrustStatus != "modified" {
		t.Errorf("with a per-session command the first session's gate is %q after a second session trusted its own; codex 0.172 reported modified", gate.TrustStatus)
	}
}
