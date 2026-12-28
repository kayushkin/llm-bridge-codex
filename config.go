package main

import (
	"encoding/json"
	"log"
	"os"
	"strconv"
	"time"
)

// Config holds all bridge configuration loaded from env vars.
type Config struct {
	CodexPath     string // Path to codex binary
	CodexWSPort   int    // WebSocket port for app-server
	CodexModel    string // Model override
	CodexWorkdir  string // Working directory for codex
	ApprovalMode  string // "on-request", "never", "granular", "untrusted"
	SandboxPolicy string // "read-only", "workspace-write", "danger-full-access"
	Effort        string // Effort level for turns

	// Persistent runs each turn in persistent mode, whatever Effort is: see
	// turnEffort.
	Persistent bool

	// ServiceTier is the speed each turn asks codex for: the id of one of the
	// model's service_tiers, such as "priority", which answers faster and uses
	// more of the plan's allowance. Empty is standard speed: see
	// turnServiceTier.
	ServiceTier string

	// DisableNetwork toggles codex's sandbox network gate. When true, the
	// harness adds `-c sandbox_workspace_write.network_access=false` to
	// the app-server spawn. Orthogonal to ApprovalMode/SandboxPolicy.
	DisableNetwork bool

	// CodexHooks is the per-session hooks tree forwarded by bridge-server
	// (HarnessConfig.codex_hooks). Stored as raw JSON; translated to
	// `-c hooks.<EventName>=<inline-toml>` args at app-server spawn time.
	// Empty / nil → no overrides.
	CodexHooks json.RawMessage

	// DisabledTools is the session's disabled_tools, tool-store names.
	// Rendered to `--disable <feature>` / `-c web_search="disabled"` at
	// app-server spawn time.
	DisabledTools []string

	// DisableSandbox is a host-level escape hatch for environments where
	// codex's bwrap-based sandbox can't initialize (e.g. unprivileged
	// user namespaces without CAP_NET_ADMIN, raising
	// "bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted").
	//
	// When true, every codex session's SandboxPolicy is pinned to
	// "danger-full-access" regardless of the canonical permission mode
	// (so Plan / Read / Auto / Rules / Ask All all run unsandboxed at
	// the codex layer). The bridge prehook + permission-store remain
	// the security gate; codex's sandbox was always defense-in-depth.
	//
	// Set via CODEX_DISABLE_SANDBOX=1. Off by default.
	DisableSandbox bool

	// PermissionGateURL is this session's permission gate on bridge-server,
	// its full address (/permission/codex-prehook/<session>), which the spawn
	// sets in LLM_BRIDGE_PERMISSION_GATE_URL. The bridge's PreToolUse hook
	// posts every tool call there, and the approval requests codex sends are
	// posted there too (prehook_proxy.go). There is no default: until
	// 2026-11-25 an unset address fell back to localhost:8160, which on a
	// runner machine is the tunnel to another bridge, so a test server's
	// session was answered by the production bridge. An empty address fails
	// the session start (ensureTheBridgesHooksAreTrusted).
	PermissionGateURL string

	// TurnIdleTimeout ends a turn when the app-server sends nothing for
	// this long while none of its requests is pending. 0 turns it off.
	// Set via CODEX_TURN_IDLE_TIMEOUT_SEC; see turn_idle_timeout.go.
	TurnIdleTimeout time.Duration
}

func loadConfig() Config {
	cfg := Config{
		CodexPath:         envOr("CODEX_PATH", "codex"),
		CodexModel:        os.Getenv("CODEX_MODEL"),
		CodexWorkdir:      os.Getenv("CODEX_WORKDIR"),
		ApprovalMode:      envOr("CODEX_APPROVAL_MODE", "never"),
		SandboxPolicy:     envOr("CODEX_SANDBOX", "workspace-write"),
		Effort:            os.Getenv("CODEX_EFFORT"),
		DisableSandbox:    envBool("CODEX_DISABLE_SANDBOX"),
		PermissionGateURL: os.Getenv(permissionGateURLEnvironmentVariable),
	}

	// CODEX_WS_PORT="0" (the default) makes the bridge pick an ephemeral
	// port via the kernel — each codex bridge process gets its own port
	// and never collides with another concurrent session on the same host.
	// Pin an explicit port (e.g. "19836") only when an external client
	// needs to attach to a known port.
	port, err := strconv.Atoi(envOr("CODEX_WS_PORT", "0"))
	if err != nil {
		log.Fatalf("invalid CODEX_WS_PORT: %v", err)
	}
	cfg.CodexWSPort = port

	idleTimeout, err := turnIdleTimeoutFromEnvironment()
	if err != nil {
		log.Fatal(err)
	}
	cfg.TurnIdleTimeout = idleTimeout

	if cfg.CodexWorkdir == "" {
		cfg.CodexWorkdir, _ = os.Getwd()
	}

	return cfg
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// envBool returns true if the named env var is set to a truthy value
// (1, true, yes — case-insensitive). Unset / empty / anything else → false.
func envBool(key string) bool {
	switch v := os.Getenv(key); v {
	case "1", "true", "TRUE", "True", "yes", "YES", "Yes":
		return true
	}
	return false
}
