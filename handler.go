package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

// Bridge holds the state for one session managed by this process.
type Bridge struct {
	cfg      Config
	app      *AppServer
	codex    *Codex
	trans    *Translator
	state    *State // local persistent chain (sessions/rollouts/wal)
	bridgeID string // server-assigned bridge_session_id (stable PK)
	clientID string // frontend correlation key
	threadID string // current Codex thread ID — the harness_session_id; rotates on resume/fork
	// openSessionThread opens the thread the start request asked for. It is kept
	// so a request that finds no thread, because that failed, tries again.
	openSessionThread func(context.Context) error
	turnDone          chan struct{}
	// SIGINT can arrive on a separate goroutine. Publish both IDs together.
	activeTurn atomic.Pointer[TurnInterruptParams]
	// activityClock hears about everything the app-server sends; startTurn
	// ends a turn only after cfg.TurnIdleTimeout of quiet.
	activityClock *appServerActivityClock
	emit          func(msg.Event)
}

func NewBridge(cfg Config, emit func(msg.Event)) *Bridge {
	app := NewAppServer(cfg.CodexPath, cfg.CodexWSPort, cfg.CodexWorkdir)
	activityClock := newAppServerActivityClock(time.Now)
	app.SetActivityClock(activityClock)
	b := &Bridge{
		cfg:           cfg,
		app:           app,
		turnDone:      make(chan struct{}, 1),
		activityClock: activityClock,
	}
	return b
}

// currentSessionID returns the thread ID if known, otherwise the bridge ID.
// This is the value emitted as SessionID on events — the server uses the first
// event where SessionID != bridge_id to set harness_id.
func (b *Bridge) currentSessionID() string {
	if b.threadID != "" {
		return b.threadID
	}
	return b.bridgeID
}

// event creates a base event with the correct session IDs populated. New
// fields (BridgeSessionID/HarnessSessionID) are stamped alongside their legacy
// mirrors (BridgeID/SessionID) so consumers on either side of the rename
// rollout see consistent values.
func (b *Bridge) event(typ msg.EventType) msg.Event {
	return msg.Event{
		Type:             typ,
		Harness:          harness,
		BridgeSessionID:  b.bridgeID,
		HarnessSessionID: b.threadID,
		ClientRequestID:  b.clientID,
		Timestamp:        time.Now(),
	}
}

// Init starts the app-server, connects, authenticates, and registers handlers.
func (b *Bridge) Init(ctx context.Context, sessionID, clientID string, emit func(msg.Event)) error {
	b.bridgeID = sessionID
	b.clientID = clientID
	b.emit = emit
	b.trans = NewTranslator(sessionID, clientID, emit)
	b.trans.SetPermissionGateURL(b.cfg.PermissionGateURL)

	// Open the local chain store. Failure here is fatal — without state.db we
	// can't track resume chains and would silently regress to the
	// stub-rollout problem.
	st, err := OpenState(DefaultStatePath())
	if err != nil {
		return fmt.Errorf("open state.db: %w", err)
	}
	b.state = st

	if err := recoverOrphansOnBoot(b.state); err != nil {
		log.Printf("[bridge] WAL recovery: %v", err)
	}

	// Pre-register the bridge_session_id so subsequent rollout inserts have a
	// parent row. current_harness_id starts empty; UpsertSession rotates it
	// each time a new thread_id is minted.
	if err := b.state.UpsertSession(b.bridgeID, ""); err != nil {
		return fmt.Errorf("upsert session: %w", err)
	}

	// Register all notification → event translations.
	b.trans.RegisterHandlers(b.app)
	b.trans.RegisterApprovalHandlers(b.app)

	// Only this thread's terminal notifications reach the callback.
	b.trans.turnFinished = func(turnID string) {
		if active := b.activeTurn.Load(); active != nil && active.TurnID != turnID {
			return
		}
		select {
		case b.turnDone <- struct{}{}:
		default:
		}
	}

	// Note: app.Start is deferred to ensureAppServer (called from
	// startThread / resumeThread) so per-session `-c key=value`
	// config overrides like sandbox_workspace_write.network_access can be
	// applied before the codex process spawns.

	return nil
}

// ensureAppServer starts the codex app-server with any extra `-c` args
// derived from b.cfg, then connects and authenticates. Idempotent — safe
// to call from both startThread and resumeThread, and again after either
// failed. Must be called AFTER applyStartConfig so b.cfg reflects the
// session's overrides.
func (b *Bridge) ensureAppServer(ctx context.Context) error {
	if b.codex != nil {
		if b.app.Connected() {
			return nil
		}
		log.Printf("[bridge] the app-server is gone; starting another")
		b.app.Kill()
		b.codex = nil
	}

	extraArgs, err := b.buildAppServerExtraArgs()
	if err != nil {
		return err
	}
	b.app.SetExtraArgs(extraArgs)

	if err := b.app.Start(ctx); err != nil {
		return fmt.Errorf("start app-server: %w", err)
	}

	b.codex = NewCodex(b.app.Client())

	// Before any thread exists: make codex run the bridge's hooks, and refuse
	// the session when its permission gate will not run.
	if err := b.ensureTheBridgesHooksAreTrusted(ctx); err != nil {
		b.app.Kill()
		b.codex = nil
		return fmt.Errorf("permission gate: %w", err)
	}

	// codex runs on its own stored login, which it refreshes itself. A
	// machine with none fails here rather than at the session's first turn.
	if err := b.requireCodexSignedIn(ctx); err != nil {
		b.app.Kill()
		b.codex = nil
		return err
	}

	return nil
}

// buildAppServerExtraArgs translates b.cfg flags that ship at app-server
// spawn time (not per-turn) into `-c key=value` CLI arguments. Anything
// per-turn (model, approval, sandbox) is set via TurnStart params, not
// here. Only flags that codex's protocol exposes ONLY at the config
// layer (e.g. sandbox_workspace_write.network_access, hooks, disabled
// tools) belong here.
func (b *Bridge) buildAppServerExtraArgs() ([]string, error) {
	var args []string
	if b.cfg.DisableNetwork {
		args = append(args, "-c", "sandbox_workspace_write.network_access=false")
	}
	hookArgs, err := b.codexHookArgs()
	if err != nil {
		return nil, err
	}
	args = append(args, hookArgs...)
	disablingArgs, err := appServerArgsDisablingTools(b.cfg.DisabledTools)
	if err != nil {
		return nil, err
	}
	args = append(args, disablingArgs...)
	return args, nil
}

// codexHookArgs translates b.cfg.CodexHooks (a JSON tree shaped like CC
// settings.json's .hooks block) into `-c hooks.<EventName>=<inline-toml>`
// arguments. One -c arg per top-level event key so codex doesn't have
// to parse a single mega-blob.
//
// An unparseable tree is an error. It used to be logged and dropped, and the
// session started without the permission gate the tree carries.
func (b *Bridge) codexHookArgs() ([]string, error) {
	if len(b.cfg.CodexHooks) == 0 {
		return nil, nil
	}
	var tree map[string]json.RawMessage
	if err := json.Unmarshal(b.cfg.CodexHooks, &tree); err != nil {
		return nil, fmt.Errorf("codex_hooks unparseable: %w", err)
	}
	keys := make([]string, 0, len(tree))
	for k := range tree {
		keys = append(keys, k)
	}
	// Deterministic order for log and test reproducibility.
	sortStringsForOrder(keys)
	args := make([]string, 0, 2*len(keys))
	for _, event := range keys {
		var value any
		if err := json.Unmarshal(tree[event], &value); err != nil {
			return nil, fmt.Errorf("codex_hooks.%s unparseable: %w", event, err)
		}
		inline, err := jsonValueToInlineTOML(value)
		if err != nil {
			return nil, fmt.Errorf("codex_hooks.%s: TOML render: %w", event, err)
		}
		args = append(args, "-c", fmt.Sprintf("hooks.%s=%s", event, inline))
	}
	return args, nil
}

func sortStringsForOrder(s []string) {
	// stdlib sort.Strings without importing sort here — keep this file's
	// import set tight. tiny insertion sort is fine for ≤10 hook events.
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

// requireCodexSignedIn asks codex which account its own login
// ($CODEX_HOME/auth.json) names, and refuses the session when the configured
// provider needs an OpenAI login and codex has none.
//
// Until 2026-12-12 this was initAuth. It read auth.json and handed the access
// token back to codex as a "chatgptAuthTokens" login, a type codex's schema
// marks for OpenAI's internal use only, with the plan hardcoded as "plus". That
// left codex holding tokens the client must refresh, while this bridge refuses
// every account/chatgptAuthTokens/refresh request, and it told codex the wrong
// plan. Its read-back used the wrong field names, so it logged "plan= auth="
// on every start, and any failure was logged and ignored.
func (b *Bridge) requireCodexSignedIn(ctx context.Context) error {
	answer, err := b.codex.AccountRead(ctx, &AccountReadParams{})
	if err != nil {
		return fmt.Errorf("ask codex which account it is signed in to: %w", err)
	}
	if answer.Account == nil {
		if answer.RequiresOpenaiAuth {
			return fmt.Errorf("codex is not signed in on this machine: run `codex login` as this user")
		}
		log.Printf("[bridge] codex's configured provider needs no OpenAI login")
		return nil
	}
	log.Printf("[bridge] codex is signed in: account type %s, plan %s", answer.Account.Type, answer.Account.PlanType)
	return nil
}

// recoverOrphansOnBoot marks any pending WAL rows from a prior crash as
// orphaned so they don't shadow future operations. Idempotent: a second
// call after recovery is a no-op.
func recoverOrphansOnBoot(s *State) error {
	pending, err := s.ListPendingWAL()
	if err != nil {
		return fmt.Errorf("list pending: %w", err)
	}
	for _, w := range pending {
		if err := s.OrphanWAL(w.ID); err != nil {
			log.Printf("[bridge] WAL recovery: orphan id=%d: %v", w.ID, err)
			continue
		}
		log.Printf("[bridge] WAL recovery: orphaned id=%d intent=%s parent=%s", w.ID, w.Intent, w.ParentHarnessID)
	}
	return nil
}

// recordChain writes the (bridge_session_id, harness_session_id) pair into
// state.db under WAL: open a pending row, run the harness call, commit on
// success or orphan on failure. Returns the new harness_session_id from the
// harness call. The mint closure must perform the actual codex JSON-RPC call
// and return the new thread id (or an error).
//
// kind ∈ {"start", "resume", "fork"}; parentHarnessID is empty for "start".
func (b *Bridge) recordChain(intent, parentHarnessID string, sequence int, mint func() (string, error)) (string, error) {
	walID, err := b.state.InsertWAL(WALRow{
		BridgeSessionID: b.bridgeID,
		Intent:          intent,
		ParentHarnessID: parentHarnessID,
	})
	if err != nil {
		return "", fmt.Errorf("wal insert: %w", err)
	}

	newID, mintErr := mint()
	if mintErr != nil {
		if oErr := b.state.OrphanWAL(walID); oErr != nil {
			log.Printf("[bridge] orphan WAL after mint failure: %v", oErr)
		}
		return "", mintErr
	}

	// Best-effort rollout path discovery — codex writes its session_meta
	// rollout on disk asynchronously, so we may miss the file on the first
	// try. Empty path is fine; consumers can locate it later via thread_id.
	rolloutPath := findRolloutForThread(newID)

	if err := b.state.CommitWAL(walID, newID, rolloutPath); err != nil {
		return "", fmt.Errorf("wal commit: %w", err)
	}

	if err := b.state.InsertRollout(RolloutRow{
		HarnessSessionID: newID,
		BridgeSessionID:  b.bridgeID,
		RolloutPath:      rolloutPath,
		Sequence:         sequence,
		ParentHarnessID:  parentHarnessID,
		Kind:             intent,
	}); err != nil {
		log.Printf("[bridge] insert rollout: %v", err)
	}
	if err := b.state.UpsertSession(b.bridgeID, newID); err != nil {
		log.Printf("[bridge] update session current_harness_id: %v", err)
	}
	return newID, nil
}

// nextSequence returns the sequence number to use for the next rollout in
// the chain for this bridge_session_id.
func (b *Bridge) nextSequence() int {
	if b.state == nil {
		return 0
	}
	rs, err := b.state.ListRollouts(b.bridgeID)
	if err != nil || len(rs) == 0 {
		return 0
	}
	return rs[len(rs)-1].Sequence + 1
}

// applyStartConfig folds StartParams overrides into b.cfg. Precedence (last
// write wins): explicit fields → auto_approve → bypass_permissions → canonical
// permission_mode. The canonical mode is last because it's the new
// single-source signal from bridge-server; nothing on the per-session level
// should be able to override the user's mode choice silently.
//
// It fails on a disabled_tools name codex cannot honor, before anything is
// spawned or recorded.
func (b *Bridge) applyStartConfig(params StartParams) error {
	if _, err := appServerArgsDisablingTools(params.DisabledTools); err != nil {
		return err
	}
	// DisabledTools: tool-store names, turned into app-server arguments in
	// buildAppServerExtraArgs.
	b.cfg.DisabledTools = params.DisabledTools
	if params.Model != "" {
		b.cfg.CodexModel = params.Model
	}
	if params.WorkDir != "" {
		b.cfg.CodexWorkdir = params.WorkDir
	}
	// ApprovalMode accepts either codex-vocab strings (on-request, never,
	// granular, untrusted) or — for back-compat with direct callers — passes
	// through unchanged. Canonical bridge values (ask/auto/bypass) are
	// translated below via params.ApprovalMode → applyCanonicalPermissionMode.
	if params.ApprovalMode != "" && !isCanonicalPermissionMode(params.ApprovalMode) {
		b.cfg.ApprovalMode = params.ApprovalMode
	}
	if params.Sandbox != "" {
		b.cfg.SandboxPolicy = params.Sandbox
	}
	if params.Effort != "" {
		b.cfg.Effort = params.Effort
	}
	b.cfg.Persistent = params.Persistent
	b.cfg.ServiceTier = params.ServiceTier
	if params.AutoApprove != nil && *params.AutoApprove {
		b.cfg.ApprovalMode = "never"
		b.cfg.SandboxPolicy = "workspace-write"
	}
	if params.BypassPermissions {
		b.cfg.ApprovalMode = "never"
		b.cfg.SandboxPolicy = "danger-full-access"
	}
	// DisableNetwork is a sandbox-layer flag, independent of approval
	// policy. Applied at app-server spawn time via buildAppServerExtraArgs.
	b.cfg.DisableNetwork = params.DisableNetwork
	// CodexHooks: the synthesized hooks tree from bridge-server. Stored
	// as raw JSON; translated to `-c hooks.<EventName>=<inline-toml>`
	// arguments in buildAppServerExtraArgs.
	b.cfg.CodexHooks = params.CodexHooks
	// Canonical bridge mode (ask/auto/bypass) — arrives via the same
	// permission_mode wire field. Translates to codex's native vocabulary.
	if isCanonicalPermissionMode(params.ApprovalMode) {
		b.applyCanonicalPermissionMode(params.ApprovalMode)
	}
	// Custom mode's raw knobs override the canonical translation. Empty
	// fields fall through so partial overrides work (e.g. set sandbox
	// without touching approval).
	if params.ApprovalMode == msg.PermissionModeCustom && params.PermissionModeCustom != nil {
		if params.PermissionModeCustom.Approval != "" {
			b.cfg.ApprovalMode = params.PermissionModeCustom.Approval
		}
		if params.PermissionModeCustom.Sandbox != "" {
			b.cfg.SandboxPolicy = params.PermissionModeCustom.Sandbox
		}
	}

	// Host-level escape hatch: if CODEX_DISABLE_SANDBOX=1, force every
	// session to "danger-full-access" regardless of canonical mode or
	// Custom override. This is for hosts where bwrap can't initialize
	// (e.g. unprivileged user namespaces without CAP_NET_ADMIN — symptom:
	// "bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted").
	// On those hosts every codex tool call fails at sandbox setup BEFORE
	// the model can dispatch the tool, so the bridge prehook never gets
	// the chance to gate it. Pinning to danger-full-access skips bwrap
	// entirely; the bridge prehook + permission-store remain the gate.
	// MUST run last so it overrides all earlier per-mode + Custom logic.
	if b.cfg.DisableSandbox {
		b.cfg.SandboxPolicy = "danger-full-access"
	}
	return nil
}

// isCanonicalPermissionMode reports whether m is one of the bridge-canonical
// values rather than a codex-vocab string. Every value here MUST also have
// a case in applyCanonicalPermissionMode.
func isCanonicalPermissionMode(m string) bool {
	switch m {
	case msg.PermissionModeBlockAll,
		msg.PermissionModePlan,
		msg.PermissionModeRead,
		msg.PermissionModeAskAll,
		msg.PermissionModeAsk,
		msg.PermissionModeAuto,
		msg.PermissionModeBypass,
		msg.PermissionModeCustom:
		return true
	}
	return false
}

// applyCanonicalPermissionMode maps the bridge-canonical mode to codex's
// ApprovalMode + SandboxPolicy combo, applied per-turn via TurnStart so the
// mode change takes effect on the next turn without respawning codex.
//
// The gate itself is the bridge's PreToolUse hook, which codex runs before
// every tool call in every mode once it is trusted
// (ensureTheBridgesHooksAreTrusted), whatever the sandbox. approval_policy =
// "on-request" in every gated mode adds codex's own approval requests, which
// codex sends only when a call wants out of the sandbox; the bridge's
// RegisterApprovalHandlers posts each one to the same gate. Bypass uses
// "never": the gate allows everything there anyway.
//
// Sandbox varies by mode (defense-in-depth — codex still enforces it
// where bwrap works; on hosts where bwrap is broken, CODEX_DISABLE_SANDBOX
// forces danger-full-access regardless):
//
//   - Plan / Read  → read-only
//   - Bypass       → danger-full-access (no gate at all on this axis)
//   - All others   → workspace-write
//
// Bypass is the only mode that uses approval_policy = "never" — there's
// nothing to gate, no need for codex to round-trip through us. Custom
// mode leaves codex's config alone so the user's raw knobs win.
func (b *Bridge) applyCanonicalPermissionMode(mode string) {
	switch mode {
	case msg.PermissionModeBlockAll, msg.PermissionModeAskAll:
		// The gate hook denies or parks every call.
		b.cfg.ApprovalMode = "on-request"
		b.cfg.SandboxPolicy = "workspace-write"
	case msg.PermissionModePlan, msg.PermissionModeRead:
		// Defense-in-depth: codex's read-only sandbox blocks writes even
		// if the prehook whitelist somehow drifts. Approval still routes
		// through the bridge so the user sees a banner instead of a
		// silent codex-side rejection.
		b.cfg.ApprovalMode = "on-request"
		b.cfg.SandboxPolicy = "read-only"
	case msg.PermissionModeAsk:
		// The gate hook decides each call.
		// Explicitly reset both axes so a previous mode (e.g. Bypass →
		// danger-full-access) doesn't leak into Ask. Without this reset,
		// switching from Bypass back to Ask would keep the wide-open
		// sandbox because the no-op fallthrough never wrote new values.
		b.cfg.ApprovalMode = "on-request"
		b.cfg.SandboxPolicy = "workspace-write"
	case msg.PermissionModeAuto:
		b.cfg.ApprovalMode = "on-request"
		b.cfg.SandboxPolicy = "workspace-write"
	case msg.PermissionModeBypass:
		b.cfg.ApprovalMode = "never"
		b.cfg.SandboxPolicy = "danger-full-access"
	case msg.PermissionModeCustom:
		// Caller controls raw knobs via HarnessConfig.permission_mode_custom.
		// Leave codex config alone so those override on the next applyStartConfig.
	}
}

// openThread applies the start request's settings once and opens the session's
// thread with open. It keeps both, so ensureThread can try again.
func (b *Bridge) openThread(ctx context.Context, params StartParams, open func(context.Context, StartParams) error) error {
	settingsApplied := false
	b.openSessionThread = func(ctx context.Context) error {
		// Once only: by a later try the person may have changed the model or
		// the permission mode, and the start request's must not come back.
		if !settingsApplied {
			if err := b.applyStartConfig(params); err != nil {
				return err
			}
			settingsApplied = true
		}
		return open(ctx, params)
	}
	return b.openSessionThread(ctx)
}

// ensureThread makes sure the session has a thread, opening it again when the
// start request failed to. Until 2027-01-01 a session whose app-server was slow
// once answered every message with that first failure until the idle reaper
// ended the wrapper.
func (b *Bridge) ensureThread(ctx context.Context) error {
	if b.threadID != "" {
		return nil
	}
	if b.openSessionThread == nil {
		return fmt.Errorf("no active thread")
	}
	log.Printf("[bridge] the session has no thread; trying again to open it")
	if err := b.openSessionThread(ctx); err != nil {
		return fmt.Errorf("the conversation could not be opened, so this did not run; send it again to retry: %w", err)
	}
	return nil
}

// HandleStart creates a new thread and starts the first turn.
func (b *Bridge) HandleStart(ctx context.Context, params StartParams) error {
	if err := b.openThread(ctx, params, b.startThread); err != nil {
		return err
	}
	if params.Prompt == "" {
		return nil
	}
	return b.startTurn(ctx, params.Prompt)
}

// startThread opens a new thread, or a fork of params.Fork.
func (b *Bridge) startThread(ctx context.Context, params StartParams) error {
	if err := b.ensureAppServer(ctx); err != nil {
		return err
	}

	// If forking from a parent session, use thread/fork. Wrap the mint in WAL
	// so the (bridge_session_id, new_thread_id) row is durable before any
	// turn runs against it.
	seq := b.nextSequence()
	if params.Fork != "" {
		newID, err := b.recordChain("fork", params.Fork, seq, func() (string, error) {
			result, err := b.codex.ThreadFork(ctx, &ThreadForkParams{ThreadID: params.Fork})
			if err != nil {
				return "", fmt.Errorf("thread/fork: %w", err)
			}
			b.trans.setModel(result.Model)
			return result.GetThreadID(), nil
		})
		if err != nil {
			return err
		}
		b.threadID = newID
		b.trans.SetSessionID(b.threadID)
		log.Printf("[bridge] forked thread %s from %s", b.threadID, params.Fork)
	} else {
		newID, err := b.recordChain("start", "", seq, func() (string, error) {
			result, err := b.codex.ThreadStart(ctx, &ThreadStartParams{
				Model:                 b.cfg.CodexModel,
				ApprovalPolicy:        b.cfg.ApprovalMode,
				Sandbox:               b.cfg.SandboxPolicy,
				Cwd:                   b.cfg.CodexWorkdir,
				DeveloperInstructions: params.SystemPrompt,
			})
			if err != nil {
				return "", fmt.Errorf("thread/start: %w", err)
			}
			b.trans.setModel(result.Model)
			return result.GetThreadID(), nil
		})
		if err != nil {
			return err
		}
		b.threadID = newID
		b.trans.SetSessionID(b.threadID)
		log.Printf("[bridge] started thread %s", b.threadID)
	}
	return b.setAutoCompactThreshold(ctx)
}

// HandleMessage sends a follow-up message to the existing thread.
func (b *Bridge) HandleMessage(ctx context.Context, content string) error {
	if err := b.ensureThread(ctx); err != nil {
		return err
	}
	return b.startTurn(ctx, content)
}

// HandleResume resumes a previously interrupted thread by sending a continuation prompt.
func (b *Bridge) HandleResume(ctx context.Context) error {
	if err := b.ensureThread(ctx); err != nil {
		return err
	}
	return b.startTurn(ctx, "Continue where you left off.")
}

// threadToResume is the codex thread a resume continues. state.db is the
// bridge-local source of truth, so the latest rollout of this session's chain
// wins over what bridge-server sent, which may be a value it cached before
// the last resume. The chain is found under the bridge session id, or, for a
// session discovered on disk (whose rollouts state.db filed under its thread
// id), under the chain that thread id belongs to. With no chain, the thread id
// bridge-server sent is the one to resume. With none of these there is nothing
// to resume, which is an error here rather than a request codex refuses.
func threadToResume(state *State, bridgeSessionID string, params StartParams) (string, error) {
	latestOf := func(chainID string) (string, error) {
		rollouts, err := state.ListRollouts(chainID)
		if err != nil {
			return "", fmt.Errorf("read rollouts of %s: %w", chainID, err)
		}
		if len(rollouts) == 0 {
			return "", nil
		}
		return rollouts[len(rollouts)-1].HarnessSessionID, nil
	}
	if thread, err := latestOf(bridgeSessionID); err != nil || thread != "" {
		return thread, err
	}
	sentThread := params.HarnessSessionID
	if sentThread == "" {
		sentThread = params.SessionID // older bridge-server binaries
	}
	if sentThread == "" {
		return "", fmt.Errorf("resume %s: state.db has no rollout for it and bridge-server sent no harness_session_id, so there is no codex thread to resume", bridgeSessionID)
	}
	chainID, found, err := state.BridgeSessionIDForHarness(sentThread)
	if err != nil {
		return "", fmt.Errorf("find the chain of thread %s: %w", sentThread, err)
	}
	if found {
		if thread, err := latestOf(chainID); err != nil || thread != "" {
			return thread, err
		}
	}
	return sentThread, nil
}

// HandleResumeThread resumes the session's existing thread, then starts a turn
// only if the start carried a prompt.
//
// Resuming opens the thread and waits, as Claude Code's resume does. It
// used to start a "Continue where you left off." turn every time, so
// every respawn of a finished conversation — a mode switch back from
// pty, a resume after the idle reaper — put a turn nobody asked for
// ahead of the person's message. A turn the restart cut off is not lost
// by this: the server sends that turn's message again itself
// (autoResume in llm-bridge-server).
func (b *Bridge) HandleResumeThread(ctx context.Context, params StartParams) error {
	if err := b.openThread(ctx, params, b.resumeThread); err != nil {
		return err
	}
	if params.Prompt == "" {
		return nil
	}
	return b.startTurn(ctx, params.Prompt)
}

// resumeThread resumes an existing thread by ID using the ThreadResume API.
// Codex mints a new thread_id on resume; we record (bridge_session_id, new
// thread_id) under WAL so the chain survives bridge crashes — exactly the
// stub-rollout case that motivated this design.
func (b *Bridge) resumeThread(ctx context.Context, params StartParams) error {
	if err := b.ensureAppServer(ctx); err != nil {
		return err
	}
	parent, err := threadToResume(b.state, b.bridgeID, params)
	if err != nil {
		return err
	}
	seq := b.nextSequence()
	newID, err := b.recordChain("resume", parent, seq, func() (string, error) {
		result, err := b.codex.ThreadResume(ctx, &ThreadResumeParams{ThreadID: parent})
		if err != nil && strings.Contains(err.Error(), codexActiveWriterRefusal) {
			if releaseErr := b.closeCodexHoldingThread(parent); releaseErr != nil {
				return "", fmt.Errorf("thread/resume: %w; and could not close the codex holding it: %v", err, releaseErr)
			}
			result, err = b.codex.ThreadResume(ctx, &ThreadResumeParams{ThreadID: parent})
		}
		if err != nil {
			return "", fmt.Errorf("thread/resume: %w", err)
		}
		b.trans.setModel(result.Model)
		return result.GetThreadID(), nil
	})
	if err != nil {
		return err
	}
	b.threadID = newID
	b.trans.SetSessionID(b.threadID)
	log.Printf("[bridge] resumed thread %s (parent %s)", b.threadID, parent)
	return b.setAutoCompactThreshold(ctx)
}

// setAutoCompactThreshold reads configuration once after Codex creates a
// thread. Codex reports an explicit override but not its internal default.
// The translator therefore receives only a total-context override; a
// body_after_prefix limit cannot be drawn on the whole-context ring.
func (b *Bridge) setAutoCompactThreshold(ctx context.Context) error {
	config, err := b.codex.ConfigRead(ctx)
	if err != nil {
		return fmt.Errorf("config/read for auto-compact threshold: %w", err)
	}
	b.trans.SetAutoCompactThresholdTokens(b.threadID, config.autoCompactThresholdTokens())
	return nil
}

// closeCodexHoldingThread stops the codex that has the thread open, so this
// session can resume it, and says so in the session's chat. Codex refuses the
// resume with "already has an active writer" while another codex writes the
// thread. That is either a codex terminal, which hands its threads to codex's
// shared background app-server, or this session's own wrapper from before
// llm-bridge-server restarted, still running with its app-server.
func (b *Bridge) closeCodexHoldingThread(threadID string) error {
	codexHome, err := codexHomeDirectory()
	if err != nil {
		return err
	}
	stopped, err := releaseThreadWriterLock(procProcessTable{}, threadWriterLockPath(codexHome, threadID), os.Getpid(), b.bridgeID, 10*time.Second)
	if err != nil {
		return err
	}
	names := make([]string, len(stopped))
	leftoverWrapper := false
	for index, process := range stopped {
		names[index] = process.String()
		if process.isBridgeWrapper() {
			leftoverWrapper = true
		}
	}
	subtype := "codex_terminal_closed"
	notice := fmt.Sprintf("A codex terminal on this machine had this conversation open, so codex would not let the session continue it. Closed it: %s.", strings.Join(names, "; "))
	if leftoverWrapper {
		subtype = "codex_leftover_wrapper_closed"
		notice = fmt.Sprintf("This session's codex from before the bridge restarted was still running and had the conversation open, so codex would not let the session continue it. Stopped it: %s.", strings.Join(names, "; "))
	}
	log.Printf("[bridge] %s", notice)
	event := b.event(msg.EventSystem)
	event.System = &msg.SystemEvent{Subtype: subtype, Message: notice}
	b.emit(event)
	return nil
}

// HandleCompact triggers context compaction on the thread.
func (b *Bridge) HandleCompact(ctx context.Context) error {
	if err := b.ensureThread(ctx); err != nil {
		return err
	}
	return b.codex.ThreadCompactStart(ctx, &ThreadCompactParams{ThreadID: b.threadID})
}

// HandleInterrupt interrupts the current turn.
func (b *Bridge) HandleInterrupt(ctx context.Context) error {
	turn := b.activeTurn.Load()
	if turn == nil {
		return nil
	}
	return b.codex.TurnInterrupt(ctx, turn)
}

// HandleSetModel changes the model used for subsequent turns.
func (b *Bridge) HandleSetModel(model string) {
	b.cfg.CodexModel = model
	log.Printf("[bridge] model changed to %s", model)
}

// HandleSetPermissionMode changes the approval/sandbox policy for subsequent
// turns. Accepts either canonical bridge values (ask/auto/bypass/plan/read/
// block_all/ask_all/custom) which route through applyCanonicalPermissionMode,
// or raw codex-vocab strings (on-request/never/granular/untrusted) which
// pass through to ApprovalMode unchanged for back-compat with direct callers.
//
// Per-turn application: the next TurnStart pulls b.cfg.ApprovalMode and
// b.cfg.SandboxPolicy, so a canonical mode change can flip both axes
// without respawning codex.
func (b *Bridge) HandleSetPermissionMode(mode string) {
	if isCanonicalPermissionMode(mode) {
		b.applyCanonicalPermissionMode(mode)
		log.Printf("[bridge] permission mode changed to %s (approval=%s sandbox=%s)",
			mode, b.cfg.ApprovalMode, b.cfg.SandboxPolicy)
		return
	}
	b.cfg.ApprovalMode = mode
	log.Printf("[bridge] approval mode changed to %s", mode)
}

// HandleConfig handles mid-session config updates (config:<json> method).
func (b *Bridge) HandleConfig(configJSON string) {
	var cfg struct {
		Model      string `json:"model,omitempty"`
		Effort     string `json:"effort,omitempty"`
		Persistent *bool  `json:"persistent,omitempty"`
		// ServiceTier is nil when the change says nothing about speed, and
		// empty for standard speed.
		ServiceTier *string `json:"service_tier,omitempty"`
	}
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		log.Printf("[bridge] parse config: %v", err)
		return
	}
	if cfg.Model != "" {
		b.HandleSetModel(cfg.Model)
	}
	if cfg.Effort != "" {
		b.cfg.Effort = cfg.Effort
		log.Printf("[bridge] effort changed to %s", cfg.Effort)
	}
	if cfg.Persistent != nil {
		b.cfg.Persistent = *cfg.Persistent
		log.Printf("[bridge] persistent mode set to %t", *cfg.Persistent)
	}
	if cfg.ServiceTier != nil {
		b.cfg.ServiceTier = *cfg.ServiceTier
		log.Printf("[bridge] service tier set to %s", turnServiceTier(b.cfg))
	}
}

// HandleControl dispatches generic control commands.
func (b *Bridge) HandleControl(ctx context.Context, params ControlParams) error {
	switch params.Subtype {
	case "set_model":
		if m, ok := params.Payload["model"]; ok {
			b.HandleSetModel(m)
		}
		return nil
	case "set_permission_mode":
		if m, ok := params.Payload["mode"]; ok {
			b.HandleSetPermissionMode(m)
		}
		return nil
	case "interrupt":
		return b.HandleInterrupt(ctx)
	default:
		log.Printf("[bridge] unknown control subtype: %s", params.Subtype)
		return nil
	}
}

// sandboxModeToPolicy converts user-facing sandbox mode strings to the tagged enum
// format required by turn/start. Thread/start uses the string directly (SandboxMode).
func sandboxModeToPolicy(mode string) *SandboxPolicy {
	switch mode {
	case "workspace-write":
		return &SandboxPolicy{Type: "workspaceWrite"}
	case "read-only":
		return &SandboxPolicy{Type: "readOnly"}
	case "danger-full-access":
		return &SandboxPolicy{Type: "dangerFullAccess"}
	default:
		if mode != "" {
			return &SandboxPolicy{Type: mode}
		}
		return nil
	}
}

// turnEffort is the reasoning effort a turn starts with. Codex has persistent
// mode as an effort level of the models that offer it, so while the mode is on
// that level goes out in place of the effort chosen, which is kept for when it
// is off again. A turn keeps the effort it started with: codex refuses
// turn/settings/update without step_model_switching, a feature still in
// development in codex-cli 0.180.0.
func turnEffort(cfg Config) string {
	if cfg.Persistent {
		return msg.EffortPersistent
	}
	return cfg.Effort
}

// codexStandardServiceTier is codex's word for standard speed.
const codexStandardServiceTier = "default"

// turnServiceTier is the service tier a turn starts with, and it is always
// sent: codex gives a turn that names none, or null, the tier the thread's last
// turn ran at, so a chat could never go back to standard speed (measured
// against codex-cli 0.180.0 on 2026-12-28, which also takes any made-up tier
// without a word).
func turnServiceTier(cfg Config) string {
	if cfg.ServiceTier == "" {
		return codexStandardServiceTier
	}
	return cfg.ServiceTier
}

func (b *Bridge) startTurn(ctx context.Context, prompt string) error {
	// Drain any stale turnDone signals.
	select {
	case <-b.turnDone:
	default:
	}

	// A turn can override the model Codex selected when it opened the thread.
	if b.cfg.CodexModel != "" {
		b.trans.setModel(b.cfg.CodexModel)
	}
	b.trans.setServiceTier(b.cfg.ServiceTier)
	b.activityClock.beginTurn()
	started, err := b.codex.TurnStart(ctx, &TurnStartParams{
		ThreadID:       b.threadID,
		Input:          TextInput(prompt),
		Model:          b.cfg.CodexModel,
		ApprovalPolicy: b.cfg.ApprovalMode,
		SandboxPolicy:  sandboxModeToPolicy(b.cfg.SandboxPolicy),
		Effort:         turnEffort(b.cfg),
		ServiceTier:    turnServiceTier(b.cfg),
	})
	if err != nil {
		return fmt.Errorf("turn/start: %w", err)
	}
	turn := &TurnInterruptParams{ThreadID: b.threadID, TurnID: started.Turn.ID}
	b.activeTurn.Store(turn)

	// Block until the turn completes or fails, or codex goes quiet for
	// cfg.TurnIdleTimeout. A quiet turn is interrupted, so codex stops
	// working on a turn the bridge has already reported as ended.
	err = waitForTurnEnd(ctx, b.turnDone, b.activityClock, b.cfg.TurnIdleTimeout)
	var idleErr *turnIdleTimeoutError
	if errors.As(err, &idleErr) {
		interruptCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if interruptErr := b.codex.TurnInterrupt(interruptCtx, turn); interruptErr != nil {
			return fmt.Errorf("%w; interrupting the turn also failed: %v", err, interruptErr)
		}
		b.activeTurn.Store(nil)
		return fmt.Errorf("%w; interrupted the turn", err)
	}
	// On cancellation Shutdown still needs the target.
	if err == nil {
		b.activeTurn.Store(nil)
	}
	return err
}

// Shutdown interrupts the running turn and stops the app-server.
func (b *Bridge) Shutdown() {
	if b.activeTurn.Load() != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := b.HandleInterrupt(ctx); err != nil {
			log.Printf("[bridge] interrupt on shutdown: %v", err)
		}
	}
	if b.app != nil {
		b.app.Kill()
	}
	if b.state != nil {
		b.state.Close()
	}
}

// StartParams matches the harness protocol start request.
type StartParams struct {
	// BridgeSessionID is the bridge-server stable id (preferred). SessionID
	// is the legacy field the older bridge-server still populates; we read
	// from BridgeSessionID first and fall back if it's empty.
	BridgeSessionID string `json:"bridge_session_id,omitempty"`
	SessionID       string `json:"session_id"`
	// HarnessSessionID is the codex thread id bridge-server has for the
	// session (`harness_session_id`), which it sends on every resume. Until
	// 2026-10-28 this struct had no such field, so a session whose rollouts
	// state.db files under another id (one discovered on disk, keyed by its
	// thread id) resumed with no thread id and codex refused it.
	HarnessSessionID string `json:"harness_session_id,omitempty"`
	ClientID         string `json:"client_id,omitempty"`
	DisplayName      string `json:"display_name,omitempty"`
	AgentID          string `json:"agent_id,omitempty"`
	Prompt           string `json:"prompt,omitempty"`
	Resume           bool   `json:"resume,omitempty"`
	Fork             string `json:"fork,omitempty"`
	Model            string `json:"model,omitempty"`
	WorkDir          string `json:"work_dir,omitempty"`
	ApprovalMode     string `json:"permission_mode,omitempty"`
	Sandbox          string `json:"sandbox,omitempty"`
	SystemPrompt     string `json:"system_prompt,omitempty"`
	Effort           string `json:"effort,omitempty"`
	Persistent       bool   `json:"persistent,omitempty"`
	ServiceTier      string `json:"service_tier,omitempty"`
	AutoApprove      *bool  `json:"auto_approve,omitempty"`

	// BypassPermissions is the canonical "this session is bypassed" signal
	// forwarded by bridge-server when the user has the global Bypass
	// Permissions toggle on. Codex's harness-level interpretation: skip the
	// approval prompt path (approval=never) AND drop the bwrap sandbox
	// (sandbox=danger-full-access). The latter is what makes bypass useful
	// on Ubuntu 24.04 hosts where workspace-write fails at the bwrap
	// loopback step (RTM_NEWADDR EPERM). Wins over both per-session
	// permission_mode/sandbox and auto_approve.
	BypassPermissions bool `json:"bypass_permissions,omitempty"`

	// DisableNetwork toggles codex's sandbox network gate. When true, the
	// harness adds `-c sandbox_workspace_write.network_access=false` to
	// the app-server spawn so outbound network is blocked in the sandbox
	// layer. Orthogonal to permission_mode — both can be set independently.
	DisableNetwork bool `json:"disable_network,omitempty"`

	// PermissionModeCustom carries the raw approval/sandbox knobs picked
	// in the bridge-ui Custom panel. Only consulted when
	// ApprovalMode == "custom". When set, these values override codex's
	// env-loaded defaults on the next turn.
	PermissionModeCustom *PermissionModeCustomConfig `json:"permission_mode_custom,omitempty"`

	// CodexHooks is the synthesized hooks tree bridge-server writes into
	// HarnessConfig.codex_hooks (see hook_settings.go:buildCodexHookConfig).
	// Shape:
	//
	//   { "PreToolUse": [
	//       { "matcher": ".*",
	//         "hooks": [{"type":"command","command":"curl …","timeout":86400}] }
	//   ] }
	//
	// At app-server spawn time the bridge translates each top-level event
	// key to a `-c hooks.<EventName>=<inline-toml>` argument so codex
	// loads the hooks via its TOML override path (codex has no hooks-file
	// flag). Empty / absent → no overrides.
	CodexHooks json.RawMessage `json:"codex_hooks,omitempty"`

	// DisabledTools is harness_config.disabled_tools from bridge-server:
	// tool-store's codex tool names (codex feature names such as shell_tool,
	// plus web_search). Each becomes app-server arguments that turn the tool
	// off (see appServerArgsByDisabledToolName); an unknown name fails the
	// start.
	DisabledTools []string `json:"disabled_tools,omitempty"`
}

// PermissionModeCustomConfig holds the raw codex-vocab knobs surfaced
// through bridge-ui Custom mode. Approval matches codex's approval_policy
// enum (untrusted / on-request / never); Sandbox matches sandbox_mode
// (read-only / workspace-write / danger-full-access). Empty fields fall
// through to codex's env defaults.
type PermissionModeCustomConfig struct {
	Approval string `json:"approval,omitempty"`
	Sandbox  string `json:"sandbox,omitempty"`
}

// MessageParams matches the harness protocol message request.
type MessageParams struct {
	Content string `json:"content"`
}

// SetModelParams matches the harness protocol set_model request.
type SetModelParams struct {
	Model string `json:"model"`
}

// SetPermissionModeParams matches the harness protocol set_permission_mode request.
type SetPermissionModeParams struct {
	Mode string `json:"mode"`
}

// ControlParams matches the harness protocol control request.
type ControlParams struct {
	Subtype string            `json:"subtype"`
	Payload map[string]string `json:"payload,omitempty"`
}
