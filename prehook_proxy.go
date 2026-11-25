package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
)

// gateViaPrehook posts a codex approval request to the session's permission
// gate, gateURL (the full …/permission/codex-prehook/<session> address the
// spawn set in LLM_BRIDGE_PERMISSION_GATE_URL, with the session id already
// escaped by bridge-server), and returns the decision.
//
// The gate for every tool call is the bridge's PreToolUse hook, which codex
// runs once this wrapper has trusted it (hook_trust.go). Approval requests
// come on top of that, when approval_policy = on-request and a call wants out
// of the sandbox, and are asked of the same gate.
//
// Hooks did not run until 2026-11-25. Codex runs only a hook it trusts, and
// the bridge's was untrusted; bypass_hook_trust on thread/start would make
// them run (measured on codex 0.147), but it also trusts hooks a repository
// ships in .codex/hooks.json, which is a decision about running someone
// else's code, so it is not used. The --dangerously-bypass-hook-trust flag
// works only for the exec and tui front ends.
//
// The payload shape matches ccPrehookPayload on the server side — same
// JSON fields, same response contract — so the existing prehook handler
// works unchanged.
//
// Returns (approved, reason). On HTTP / decode errors the call is denied
// (fail-closed) — a permission gate that returns "allow" on error would
// silently bypass the rule engine.
//
// timeout is intentionally generous (24h) because the prehook may park
// for a human resolver via the parked-asks banner; codex's own WebSocket
// keeps the approval-request open without timing out on our side.
func gateViaPrehook(ctx context.Context, gateURL, bridgeID, toolName string, toolInput any, toolUseID string) (bool, string) {
	payload := map[string]any{
		"session_id":      bridgeID,
		"tool_name":       toolName,
		"tool_input":      toolInput,
		"tool_use_id":     toolUseID,
		"hook_event_name": "PreToolUse",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[prehook-proxy] marshal payload: %v", err)
		return false, fmt.Sprintf("marshal prehook payload: %v", err)
	}

	url := gateURL
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		log.Printf("[prehook-proxy] build request: %v", err)
		return false, fmt.Sprintf("build prehook request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	// 24h timeout — covers the parked-ask human-resolve window. The bridge
	// prehook blocks until the user clicks Allow/Deny.
	client := &http.Client{Timeout: 24 * time.Hour}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[prehook-proxy] POST %s: %v", url, err)
		return false, fmt.Sprintf("prehook unreachable: %v", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Printf("[prehook-proxy] read response: %v", err)
		return false, fmt.Sprintf("read prehook response: %v", err)
	}
	if resp.StatusCode/100 != 2 {
		log.Printf("[prehook-proxy] HTTP %d: %s", resp.StatusCode, truncateAtRuneBoundaryWithEllipsis(string(respBody), 200))
		return false, fmt.Sprintf("prehook HTTP %d", resp.StatusCode)
	}

	var out struct {
		HookSpecificOutput struct {
			PermissionDecision       string `json:"permissionDecision"`
			PermissionDecisionReason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil {
		log.Printf("[prehook-proxy] decode response: %v", err)
		return false, fmt.Sprintf("decode prehook response: %v", err)
	}

	decision := out.HookSpecificOutput.PermissionDecision
	reason := out.HookSpecificOutput.PermissionDecisionReason
	log.Printf("[prehook-proxy] %s → %s (%s)", toolName, decision, truncateAtRuneBoundaryWithEllipsis(reason, 80))

	// "allow" is the only outcome that permits execution. "deny" and "ask"
	// both block — for the codex approval-request path, "ask" can't be
	// answered via a return value (codex expects approve|deny), so we
	// treat it as deny with a hint in the reason. The parked-ask flow on
	// the bridge side ALREADY surfaces a banner for "ask"; what we return
	// here is just what codex itself sees after the human resolved.
	//
	// Note: in practice, when the bridge parks, gateViaPrehook blocks
	// until the user clicks; if they pick Allow the prehook returns
	// permissionDecision=allow, so this branch fires only on outright
	// denies (rules-based) or on the fail-closed paths above.
	return decision == "allow", reason
}
