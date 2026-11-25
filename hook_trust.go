package main

import (
	"context"
	"fmt"
	"log"
	"strings"
)

// permissionGateURLEnvironmentVariable is where bridge-server's spawn puts
// this session's permission gate address. The bridge's PreToolUse hook reads
// it (its command posts to "$LLM_BRIDGE_PERMISSION_GATE_URL"), and so does
// the approval proxy (Config.PermissionGateURL).
const permissionGateURLEnvironmentVariable = "LLM_BRIDGE_PERMISSION_GATE_URL"

// permissionGateHookCommandMarker is what makes a hook the bridge's
// permission gate: its command posts to the address in the variable above.
// bridge-server builds that command the same in every session and on every
// machine (buildPrehookCommandHookTree in llm-bridge-server), so it has one
// trust hash.
const permissionGateHookCommandMarker = `"$` + permissionGateURLEnvironmentVariable + `"`

// hookSourceSessionFlags is the source codex reports for a hook given with
// `-c hooks.<Event>=…` on its command line, which is how this wrapper passes
// the bridge's hooks (codexHookArgs). Hooks from any other source, such as a
// repository's .codex/hooks.json or the user's own config, are not the
// bridge's, and this wrapper never trusts them.
const hookSourceSessionFlags = "sessionFlags"

// HooksListParams asks codex for the hooks it would run in these folders.
type HooksListParams struct {
	Cwds []string `json:"cwds"`
}

// HooksListResult is codex's answer to hooks/list: one entry per folder.
type HooksListResult struct {
	Data []struct {
		Cwd    string         `json:"cwd"`
		Hooks  []HookMetadata `json:"hooks"`
		Errors []struct {
			Message string `json:"message"`
			Path    string `json:"path"`
		} `json:"errors"`
		Warnings []string `json:"warnings"`
	} `json:"data"`
}

// HookMetadata is one hook as hooks/list reports it. Key names the hook by its
// position (for example `/<session-flags>/config.toml:pre_tool_use:0:0`), and
// CurrentHash is the hash of its definition that a trust entry must hold.
type HookMetadata struct {
	Key         string `json:"key"`
	Source      string `json:"source"`
	EventName   string `json:"eventName"`
	HandlerType string `json:"handlerType"`
	Command     string `json:"command"`
	Enabled     bool   `json:"enabled"`
	TrustStatus string `json:"trustStatus"`
	CurrentHash string `json:"currentHash"`
}

// ConfigEdit is one edit of a config/batchWrite call.
type ConfigEdit struct {
	KeyPath       string `json:"keyPath"`
	Value         any    `json:"value"`
	MergeStrategy string `json:"mergeStrategy"`
}

// ConfigBatchWriteParams writes edits into the user's config.toml in
// CODEX_HOME (no filePath), and with ReloadUserConfig the running app-server
// reads them at once.
type ConfigBatchWriteParams struct {
	Edits            []ConfigEdit `json:"edits"`
	ReloadUserConfig bool         `json:"reloadUserConfig"`
}

func (c *Codex) HooksList(ctx context.Context, params *HooksListParams) (*HooksListResult, error) {
	return callTyped[HooksListResult](c, ctx, "hooks/list", params)
}

func (c *Codex) ConfigBatchWrite(ctx context.Context, params *ConfigBatchWriteParams) error {
	_, err := c.call(ctx, "config/batchWrite", params)
	return err
}

// hookIsTrusted reports whether codex will run h as far as trust goes.
func hookIsTrusted(h HookMetadata) bool {
	return h.TrustStatus == "trusted" || h.TrustStatus == "managed"
}

// sessionFlagHooks returns the hooks of every folder in result that came
// from the command line, the bridge's own.
func sessionFlagHooks(result *HooksListResult) []HookMetadata {
	var hooks []HookMetadata
	for _, folder := range result.Data {
		for _, h := range folder.Hooks {
			if h.Source == hookSourceSessionFlags {
				hooks = append(hooks, h)
			}
		}
	}
	return hooks
}

// hookTrustEdits returns the config edits that trust every bridge hook in
// hooks that codex does not trust yet, one per hook key, exactly as codex's
// own trust prompt stores them: hooks.state."<key>".trusted_hash.
func hookTrustEdits(hooks []HookMetadata) ([]ConfigEdit, error) {
	var edits []ConfigEdit
	seen := map[string]bool{}
	for _, h := range hooks {
		if h.Source != hookSourceSessionFlags || hookIsTrusted(h) || seen[h.Key] {
			continue
		}
		if h.Key == "" || h.CurrentHash == "" {
			return nil, fmt.Errorf("codex listed a bridge hook with no key or hash (key %q, hash %q), so it cannot be trusted", h.Key, h.CurrentHash)
		}
		seen[h.Key] = true
		// tomlString, not json.Marshal: Go's JSON escapes < and > as
		// \u003c and \u003e, and codex then finds no hook under that key.
		edits = append(edits, ConfigEdit{
			KeyPath:       "hooks.state." + tomlString(h.Key) + ".trusted_hash",
			Value:         h.CurrentHash,
			MergeStrategy: "upsert",
		})
	}
	return edits, nil
}

// findThePermissionGateHook returns the bridge's PreToolUse permission gate
// among hooks, and whether there is one.
func findThePermissionGateHook(hooks []HookMetadata) (HookMetadata, bool) {
	for _, h := range hooks {
		if h.Source == hookSourceSessionFlags && h.EventName == "preToolUse" &&
			strings.Contains(h.Command, permissionGateHookCommandMarker) {
			return h, true
		}
	}
	return HookMetadata{}, false
}

// ensureTheBridgesHooksAreTrusted makes codex run the hooks bridge-server
// passed for this session, and fails when the permission gate among them
// will not run, so a session never starts ungated.
//
// Codex runs only a hook it trusts. Until 2026-11-25 the bridge's gate hook
// loaded as "untrusted" and never fired, in every mode (measured on the PC
// test instance, codex 0.170). Trust lives in the user's config.toml as
// hooks.state."<key>".trusted_hash, where the key is the hook's position and
// the hash covers its command. bridge-server now builds the gate's command
// the same in every session, so this writes one entry per machine, once; a
// later session finds the hook trusted and writes nothing.
//
// It trusts only hooks whose source is sessionFlags, the ones this wrapper
// passed with -c. bypass_hook_trust on thread/start would also make codex run
// hooks a repository ships, which is a decision about running someone else's
// code, so it is not used.
func (b *Bridge) ensureTheBridgesHooksAreTrusted(ctx context.Context) error {
	if b.cfg.PermissionGateURL == "" {
		return fmt.Errorf("%s is empty, so the permission gate has no address and every tool call would be blocked; bridge-server sets it on every codex spawn (too old a bridge-server?)", permissionGateURLEnvironmentVariable)
	}
	listParams := &HooksListParams{Cwds: []string{b.cfg.CodexWorkdir}}
	listed, err := b.codex.HooksList(ctx, listParams)
	if err != nil {
		return fmt.Errorf("hooks/list: %w", err)
	}
	if _, found := findThePermissionGateHook(sessionFlagHooks(listed)); !found {
		return fmt.Errorf("codex lists no PreToolUse hook posting to %s among the hooks this session passed, so it would run ungated; bridge-server builds that hook (too old a bridge-server?)", permissionGateHookCommandMarker)
	}
	edits, err := hookTrustEdits(sessionFlagHooks(listed))
	if err != nil {
		return err
	}
	if len(edits) > 0 {
		keys := make([]string, len(edits))
		for i, edit := range edits {
			keys[i] = edit.KeyPath
		}
		log.Printf("[hook-trust] trusting %d bridge hook(s) in the user's codex config: %s", len(edits), strings.Join(keys, ", "))
		if err := b.codex.ConfigBatchWrite(ctx, &ConfigBatchWriteParams{Edits: edits, ReloadUserConfig: true}); err != nil {
			return fmt.Errorf("config/batchWrite trusting the bridge's hooks: %w", err)
		}
	}
	relisted, err := b.codex.HooksList(ctx, listParams)
	if err != nil {
		return fmt.Errorf("hooks/list after trusting: %w", err)
	}
	gate, found := findThePermissionGateHook(sessionFlagHooks(relisted))
	if !found {
		return fmt.Errorf("after trusting, codex lists no PreToolUse hook posting to %s, so the session would run ungated", permissionGateHookCommandMarker)
	}
	if !gate.Enabled || !hookIsTrusted(gate) {
		return fmt.Errorf("codex will not run the bridge's permission gate hook %s (enabled %t, trust %q), so the session would run ungated", gate.Key, gate.Enabled, gate.TrustStatus)
	}
	for _, h := range sessionFlagHooks(relisted) {
		if !h.Enabled || !hookIsTrusted(h) {
			log.Printf("[hook-trust] bridge hook %s (%s) will not run: enabled %t, trust %q", h.Key, h.EventName, h.Enabled, h.TrustStatus)
		}
	}
	log.Printf("[hook-trust] permission gate hook %s is enabled and trusted", gate.Key)
	return nil
}
