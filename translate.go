package main

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

// harness is the identity this wrapper stamps on every event it emits and every
// session it discovers. identity_test.go pins it to the rest of this checkout's
// identity (module path, state dir, wrapper binary name).
const harness = msg.HarnessCodex

// Translator converts Codex app-server notifications into canonical msg.Event
// and emits them via the provided emit function.
type Translator struct {
	mu        sync.Mutex
	sessionID string // harness session ID (thread ID once known, bridge ID before)
	// threadID is the Codex thread this translates for: this session's own,
	// empty until SetSessionID names it, or a subagent's. A notification for
	// any other thread goes to subagents: see onThisThread.
	threadID string
	// isSubagent is set on the translator of a subagent's thread.
	isSubagent bool
	// subagents is shared by the session's translator and its subagents'.
	subagents *subagentThreads
	bridgeID  string // server-assigned bridge_id (stable PK)
	clientID  string // frontend correlation key (passed through unchanged)
	emit      func(msg.Event)

	// permissionGateURL is this session's permission gate, the full address
	// (…/permission/codex-prehook/{bridge_id}) the spawn set in
	// LLM_BRIDGE_PERMISSION_GATE_URL. Approval-request handlers post each
	// request there. Set via SetPermissionGateURL after construction.
	permissionGateURL string

	// A resume replays the previous call before the first turn starts.
	// Codex can also repeat a token notification within a turn.
	turnStarted     bool
	lastTotalTokens int

	// Signal the waiter only after the terminal event for our thread.
	turnFinished func(turnID string)

	// Per-turn accumulators.
	text      map[string]*strings.Builder // threadID → accumulated text
	toolCalls map[string]int              // threadID → tool count
	usage     map[string]*msg.TokenUsage  // threadID → latest usage
	// autoCompactThresholdTokens carries Codex's explicit total-context
	// override for each thread. No map entry means Codex reported no usable
	// threshold, including its undocumented internal default.
	autoCompactThresholdTokens map[string]int              // threadID → explicit total-context limit
	model                      string                      // model for this thread, including any turn override or reroute
	serviceTier                string                      // speed the running turn started at; "" is standard
	finalAnswerIDs             map[string]struct{}         // item IDs that are "final_answer" phase
	startedTools               map[string]struct{}         // item IDs already emitted as tool_call
	completedTools             map[string]struct{}         // item IDs already emitted as tool_result
	toolNames                  map[string]string           // item ID → canonical name used by tool_call
	toolOutput                 map[string]*strings.Builder // item ID → output deltas retained until completion
	// subagentActivities holds the subAgentActivity item IDs already
	// reported. Codex sends each such item twice, on item/started and on
	// item/completed, with the same contents.
	subagentActivities map[string]struct{}
}

// SetPermissionGateURL sets where approval-request handlers post each
// request. Empty denies every approval request.
func (t *Translator) SetPermissionGateURL(url string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.permissionGateURL = url
}

func NewTranslator(sessionID, clientID string, emit func(msg.Event)) *Translator {
	return &Translator{
		sessionID:                  sessionID,
		bridgeID:                   sessionID,
		clientID:                   clientID,
		emit:                       emit,
		text:                       make(map[string]*strings.Builder),
		toolCalls:                  make(map[string]int),
		usage:                      make(map[string]*msg.TokenUsage),
		autoCompactThresholdTokens: make(map[string]int),
		finalAnswerIDs:             make(map[string]struct{}),
		startedTools:               make(map[string]struct{}),
		completedTools:             make(map[string]struct{}),
		toolNames:                  make(map[string]string),
		toolOutput:                 make(map[string]*strings.Builder),

		subagentActivities: make(map[string]struct{}),
		subagents:          newSubagentThreads(),
	}
}

// SetSessionID updates the session ID emitted on events. Called once the
// Codex thread ID is known — this becomes the harness_id on the server side.
func (t *Translator) SetSessionID(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sessionID = id
	t.threadID = id
}

// SetAutoCompactThresholdTokens records the app-server's explicit total
// context limit for a thread. A zero value clears the marker rather than
// claiming a limit Codex did not provide.
func (t *Translator) SetAutoCompactThresholdTokens(threadID string, limit int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if limit == 0 {
		delete(t.autoCompactThresholdTokens, threadID)
		return
	}
	t.autoCompactThresholdTokens[threadID] = limit
}

// onThisThread returns a function that registers a handler for a notification
// method, and hands each notification that names a thread other than this
// translator's own to the subagent whose thread it is (see subagentThreads).
//
// A notification that names no thread, and every notification before
// SetSessionID names this session's thread, passes through.
func (t *Translator) onThisThread(register func(string, NotificationHandler)) func(string, NotificationHandler) {
	return func(method string, h NotificationHandler) {
		register(method, t.handOverOtherThreads(method, h))
	}
}

func (t *Translator) handOverOtherThreads(method string, h NotificationHandler) NotificationHandler {
	return func(m string, params json.RawMessage) {
		var named struct {
			ThreadID string `json:"threadId"`
		}
		// A body that does not decode is left to the handler, which reports
		// it or not as it always has.
		if json.Unmarshal(params, &named) == nil && named.ThreadID != "" {
			t.mu.Lock()
			own := t.threadID
			t.mu.Unlock()
			if own != "" && named.ThreadID != own {
				t.subagents.notify(named.ThreadID, method, params)
				return
			}
		}
		h(m, params)
	}
}

// subagentActivityEvent turns a subAgentActivity item into the task frame
// Claude Code sends for the same moment, so llm-bridge-server promotes the
// subagent to a session of its own and lists it among the parent's running
// subagents. It returns false for an item that is not a subAgentActivity, or
// one already reported.
//
// Codex reports a subagent's life on the parent's thread as these items
// (codex-cli 0.165.0, app-server schema SubAgentActivityThreadItem): kind
// "started" when spawn_agent starts it, "interacted" when the parent sends it
// more work, "completed" when it finishes, and "interrupted" when the parent
// closes or interrupts it. The task id is the child's thread id, which every
// one of them names, and that id is also the child's own session id.
func (t *Translator) subagentActivityEvent(item CodexItem) (msg.Event, bool) {
	if item.Type != "subAgentActivity" || item.ID == "" || item.AgentThreadID == "" {
		return msg.Event{}, false
	}
	t.mu.Lock()
	_, seen := t.subagentActivities[item.ID]
	t.subagentActivities[item.ID] = struct{}{}
	t.mu.Unlock()
	if seen {
		return msg.Event{}, false
	}

	e := t.event(msg.EventSystem)
	switch item.Kind {
	case "started", "interacted":
		e.System = &msg.SystemEvent{
			Subtype:                  "task_started",
			TaskID:                   item.AgentThreadID,
			ToolUseID:                item.ID,
			TaskType:                 msg.TaskTypeLocalAgent,
			Description:              item.AgentPath,
			SubagentHarnessSessionID: item.AgentThreadID,
		}
		if t.isSubagent {
			e.System.ParentTaskID = t.threadID
		}
	case "completed":
		e.System = &msg.SystemEvent{
			Subtype: "task_notification", TaskID: item.AgentThreadID, TaskStatus: msg.TaskStatusCompleted,
		}
	case "interrupted":
		e.System = &msg.SystemEvent{
			Subtype: "task_notification", TaskID: item.AgentThreadID, TaskStatus: msg.TaskStatusCancelled,
		}
	default:
		log.Printf("[codex] subAgentActivity kind %q for thread %s is not one this build knows; no task frame sent", item.Kind, item.AgentThreadID)
		return msg.Event{}, false
	}
	return e, true
}

func (t *Translator) event(typ msg.EventType) msg.Event {
	return msg.Event{
		Type:             typ,
		Harness:          harness,
		BridgeSessionID:  t.bridgeID,
		HarnessSessionID: t.sessionID,
		ClientRequestID:  t.clientID,
		Timestamp:        time.Now(),
	}
}

// hookRunNotification is codex's hook/started and hook/completed payload. Both
// carry the same shape; the phase is what distinguishes them.
type hookRunNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Run      struct {
		ID        string `json:"id"`
		EventName string `json:"eventName"`
		Status    string `json:"status"`
		Entries   []struct {
			Kind string `json:"kind"`
			Text string `json:"text"`
		} `json:"entries"`
	} `json:"run"`
}

// hookEvent builds the canonical hook event from one codex hook notification.
//
// Event carries codex's own name for the lifecycle point ("preToolUse", not
// "PreToolUse"): the canonical contract asks for the harness's native names
// without rewriting, and mapping them to Claude Code's spelling would claim an
// equivalence the two harnesses have not agreed on.
//
// Decision is deliberately left empty. Codex reports a run *status* — running,
// completed, failed, blocked, stopped — which is not the same question as the
// allow/deny/modify decision the canonical field names. Only "blocked" carries
// over unambiguously, so that is the one value mapped; the rest stay empty
// rather than guessing an equivalence.
func hookEvent(t *Translator, params json.RawMessage, phase string) msg.Event {
	e := t.event(msg.EventHook)
	e.Raw = params

	var n hookRunNotification
	if err := json.Unmarshal(params, &n); err != nil {
		// A payload we cannot read is still worth reporting as a hook that ran;
		// Raw carries the original bytes for anyone who can decode it.
		e.Hook = &msg.HookEvent{Phase: phase}
		return e
	}

	hook := &msg.HookEvent{
		Event:  n.Run.EventName,
		Phase:  phase,
		HookID: n.Run.ID,
	}
	if n.Run.Status == "blocked" {
		hook.Decision = "deny"
	}
	switch phase {
	case "started":
		hook.Input = params
	case "completed":
		hook.Output = params
	}
	e.Hook = hook
	return e
}

func (t *Translator) finishTurn(threadID, turnID string) {
	t.mu.Lock()
	delete(t.text, threadID)
	delete(t.toolCalls, threadID)
	delete(t.usage, threadID)
	t.turnStarted = false
	t.finalAnswerIDs = make(map[string]struct{})
	t.startedTools = make(map[string]struct{})
	t.completedTools = make(map[string]struct{})
	t.toolNames = make(map[string]string)
	t.toolOutput = make(map[string]*strings.Builder)
	t.subagentActivities = make(map[string]struct{})
	t.mu.Unlock()
	if t.turnFinished != nil {
		t.turnFinished(turnID)
	}
}

// emitToolCallOnce accepts both Codex notification dialects. Current app-server
// versions report tool lifecycle through generic item/started and item/completed;
// older versions used item/<kind>/started and item/<kind>/completed. A version may
// emit both while rolling between them, so the item id is the dedup key.
func (t *Translator) emitToolCallOnce(threadID, itemID, name string, input json.RawMessage, raw json.RawMessage) {
	if itemID == "" {
		return
	}
	t.mu.Lock()
	if _, exists := t.startedTools[itemID]; exists {
		t.mu.Unlock()
		return
	}
	t.startedTools[itemID] = struct{}{}
	t.toolNames[itemID] = name
	t.toolCalls[threadID]++
	t.mu.Unlock()

	e := t.event(msg.EventToolCall)
	e.ToolCall = &msg.ToolCallEvent{ToolID: itemID, Name: name, Input: input, MessageID: itemID}
	e.Raw = raw
	t.emit(e)
}

func (t *Translator) emitToolResultOnce(itemID, name, output string, isError bool, raw json.RawMessage) {
	if itemID == "" {
		return
	}
	t.mu.Lock()
	if _, exists := t.completedTools[itemID]; exists {
		t.mu.Unlock()
		return
	}
	t.completedTools[itemID] = struct{}{}
	if callName := t.toolNames[itemID]; callName != "" {
		name = callName
	}
	t.mu.Unlock()

	e := t.event(msg.EventToolResult)
	e.ToolResult = &msg.ToolResultEvent{
		ToolID:    itemID,
		Name:      name,
		Output:    output,
		IsError:   isError,
		MessageID: itemID,
	}
	e.Raw = raw
	t.emit(e)
}

func (t *Translator) appendToolOutput(itemID, delta string) {
	if itemID == "" || delta == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.toolOutput[itemID] == nil {
		t.toolOutput[itemID] = &strings.Builder{}
	}
	t.toolOutput[itemID].WriteString(delta)
}

func (t *Translator) takeToolOutput(itemID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.toolOutput[itemID]
	delete(t.toolOutput, itemID)
	if b == nil {
		return ""
	}
	return b.String()
}

func marshalRaw(value any) json.RawMessage {
	b, _ := json.Marshal(value)
	return b
}

func rawText(value json.RawMessage) string {
	if len(value) == 0 || string(value) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(value, &text) == nil {
		return text
	}
	return string(value)
}

func itemToolCall(item CodexItem) (string, json.RawMessage, bool) {
	switch item.Type {
	case "commandExecution":
		return "command_execution", marshalRaw(struct {
			Command        string          `json:"command"`
			CWD            string          `json:"cwd,omitempty"`
			PluginID       *string         `json:"pluginId,omitempty"`
			ScriptPath     *string         `json:"scriptPath,omitempty"`
			Source         string          `json:"source,omitempty"`
			CommandActions json.RawMessage `json:"commandActions,omitempty"`
		}{
			Command: item.Command, CWD: item.CWD, PluginID: item.PluginID,
			ScriptPath: item.ScriptPath, Source: item.Source, CommandActions: item.CommandActions,
		}), true
	case "fileChange":
		return "file_change", marshalRaw(map[string]any{"changes": item.Changes}), true
	case "mcpToolCall":
		name := item.Tool
		if name == "" {
			name = "mcp_tool_call"
		}
		input := item.Arguments
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		return name, input, true
	case "dynamicToolCall":
		name := item.Tool
		if item.Namespace != nil && *item.Namespace != "" {
			name = *item.Namespace + "." + name
		}
		if name == "" {
			name = "dynamic_tool_call"
		}
		input := item.Arguments
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		return name, input, true
	case "collabAgentToolCall":
		name := item.Tool
		if name == "" {
			name = "collab_agent_tool_call"
		}
		return name, marshalRaw(struct {
			Prompt            *string  `json:"prompt,omitempty"`
			Model             *string  `json:"model,omitempty"`
			ReasoningEffort   *string  `json:"reasoningEffort,omitempty"`
			SenderThreadID    string   `json:"senderThreadId,omitempty"`
			ReceiverThreadIDs []string `json:"receiverThreadIds,omitempty"`
		}{
			Prompt: item.Prompt, Model: item.Model, ReasoningEffort: item.ReasoningEffort,
			SenderThreadID: item.SenderThreadID, ReceiverThreadIDs: item.ReceiverThreadIDs,
		}), true
	case "webSearch":
		return "web_search", marshalRaw(struct {
			Query  string          `json:"query,omitempty"`
			Action json.RawMessage `json:"action,omitempty"`
		}{Query: item.Query, Action: item.Action}), true
	case "imageView":
		return "image_view", marshalRaw(map[string]any{"path": item.Path}), true
	case "sleep":
		return "sleep", marshalRaw(map[string]any{"durationMs": item.DurationMS}), true
	case "imageGeneration":
		return "image_generation", json.RawMessage(`{}`), true
	default:
		return "", nil, false
	}
}

func itemToolResult(item CodexItem, streamedOutput string) (string, string, bool, bool) {
	switch item.Type {
	case "commandExecution":
		output := streamedOutput
		if item.AggregatedOutput != nil {
			output = *item.AggregatedOutput
		}
		failed := item.Status == "failed" || item.Status == "declined" || (item.ExitCode != nil && *item.ExitCode != 0)
		return "command_execution", output, failed, true
	case "fileChange":
		output := rawText(item.Changes)
		if output == "" {
			output = streamedOutput
		}
		return "file_change", output, item.Status == "failed" || item.Status == "declined", true
	case "mcpToolCall":
		name := item.Tool
		if name == "" {
			name = "mcp_tool_call"
		}
		output := rawText(item.Result)
		failed := item.Status == "failed" || len(item.Error) > 0 && string(item.Error) != "null"
		if failed && len(item.Error) > 0 {
			output = rawText(item.Error)
		}
		return name, output, failed, true
	case "dynamicToolCall":
		name := item.Tool
		if item.Namespace != nil && *item.Namespace != "" {
			name = *item.Namespace + "." + name
		}
		if name == "" {
			name = "dynamic_tool_call"
		}
		failed := item.Status == "failed" || item.Success != nil && !*item.Success
		return name, rawText(item.ContentItems), failed, true
	case "collabAgentToolCall":
		name := item.Tool
		if name == "" {
			name = "collab_agent_tool_call"
		}
		output := rawText(marshalRaw(map[string]any{
			"receiverThreadIds": item.ReceiverThreadIDs, "agentsStates": item.AgentsStates,
		}))
		return name, output, item.Status == "failed", true
	case "webSearch":
		return "web_search", rawText(item.Results), false, true
	case "imageView":
		return "image_view", item.Path, false, true
	case "sleep":
		return "sleep", rawText(marshalRaw(map[string]any{"durationMs": item.DurationMS})), false, true
	case "imageGeneration":
		output := rawText(item.Result)
		if item.SavedPath != nil {
			output = rawText(marshalRaw(map[string]any{"result": output, "savedPath": item.SavedPath}))
		}
		return "image_generation", output, item.Status == "failed", true
	default:
		return "", "", false, false
	}
}

// recordNewCall rejects a replay before it can reach either cost or usage.
func (t *Translator) recordNewCall(threadID string, call codexCallUsage, contextLimit, totalTokens int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.turnStarted || (totalTokens > 0 && totalTokens == t.lastTotalTokens) || (call.InputTokens == 0 && call.OutputTokens == 0) {
		return false
	}
	t.lastTotalTokens = totalTokens
	turn := t.usage[threadID]
	if turn == nil {
		turn = &msg.TokenUsage{}
		t.usage[threadID] = turn
	}
	addCallToTurnUsage(turn, call, contextLimit, t.autoCompactThresholdTokens[threadID])
	return true
}

func (t *Translator) getUsage(threadID string) msg.TokenUsage {
	t.mu.Lock()
	defer t.mu.Unlock()
	if u := t.usage[threadID]; u != nil {
		return *u
	}
	return msg.TokenUsage{}
}

func (t *Translator) accumulatedText(threadID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if b := t.text[threadID]; b != nil {
		return b.String()
	}
	return ""
}

func (t *Translator) toolCallCount(threadID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.toolCalls[threadID]
}

func (t *Translator) setModel(model string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.model = model
}

// setServiceTier records the speed of the turn about to start, "" for
// standard, for the calls it will make.
func (t *Translator) setServiceTier(serviceTier string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.serviceTier = serviceTier
}

func (t *Translator) currentServiceTier() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.serviceTier
}

func (t *Translator) currentModel() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.model
}

// RegisterHandlers wires up all Codex notification→event translations.
func (t *Translator) RegisterHandlers(srv *AppServer) {
	t.registerHandlers(srv.OnNotification, srv.activityClock)
}

func (t *Translator) registerHandlers(register func(string, NotificationHandler), activityClock *appServerActivityClock) {
	onNotification := t.onThisThread(register)

	// --- Thread lifecycle ---
	onNotification("thread/status/changed", func(_ string, params json.RawMessage) {
		var n ThreadStatusChangedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		e := t.event(msg.EventSystem)
		e.System = &msg.SystemEvent{Subtype: "thread_status", Message: n.Status.Type}
		e.Raw = params
		t.emit(e)
	})

	// --- Turn lifecycle ---
	onNotification("turn/started", func(_ string, params json.RawMessage) {
		var n TurnStartedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		t.mu.Lock()
		t.turnStarted = true
		t.mu.Unlock()
	})

	// Token usage is reported separately before turn/completed.
	onNotification("thread/tokenUsage/updated", func(_ string, params json.RawMessage) {
		var n TokenUsageNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		last := n.TokenUsage.Last
		if !t.recordNewCall(n.ThreadID, codexCallUsage{
			InputTokens:           last.InputTokens,
			CachedInputTokens:     last.CachedInputTokens,
			OutputTokens:          last.OutputTokens,
			ReasoningOutputTokens: last.ReasoningOutputTokens,
		}, n.TokenUsage.ModelContextWindow, n.TokenUsage.Total.TotalTokens) {
			return
		}
		// Publish the call before the next tool starts so a budget can stop the turn.
		event := t.event(msg.EventAPICall)
		event.APICall = &msg.APICallEvent{Model: t.currentModel(), InputTokens: last.InputTokens - last.CachedInputTokens,
			CacheReadTokens: last.CachedInputTokens, OutputTokens: last.OutputTokens, ServiceTier: t.currentServiceTier()}
		t.emit(event)
	})

	onNotification("turn/completed", func(_ string, params json.RawMessage) {
		var n TurnCompletedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		// Update model from turn completion if provided.
		if n.Model != "" {
			t.setModel(n.Model)
		}
		// A subagent's end is its parent's to report, by the subAgentActivity
		// item, and its text has been sent as it came.
		if t.isSubagent {
			t.finishTurn(n.ThreadID, n.Turn.ID)
			return
		}
		finalText := t.accumulatedText(n.ThreadID)
		usage := t.getUsage(n.ThreadID)
		toolCount := t.toolCallCount(n.ThreadID)

		// Emit result event with usage from thread/tokenUsage/updated.
		e := t.event(msg.EventResult)
		e.Result = &msg.ResultEvent{
			Text:       finalText,
			NumTurns:   1,
			APICalls:   toolCount + 1,
			Model:      t.currentModel(),
			DurationMS: int64(n.Turn.DurationMs),
			Usage:      usage,
		}
		e.Raw = params
		t.emit(e)

		// Turn-end state derived centrally from EventResult.
		t.finishTurn(n.ThreadID, n.Turn.ID)
	})

	onNotification("turn/failed", func(_ string, params json.RawMessage) {
		var n TurnFailedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		errMsg := "turn failed"
		if n.Turn.Error != nil {
			errMsg = n.Turn.Error.Message
		}
		e := t.event(msg.EventError)
		e.Error = &msg.ErrorEvent{Code: "TURN_FAILED", Message: errMsg}
		e.Raw = params
		t.emit(e)

		// SessionError derived centrally from EventError.
		t.finishTurn(n.ThreadID, n.Turn.ID)
	})

	// --- Generic item lifecycle (provides metadata for all item types) ---
	onNotification("item/started", func(_ string, params json.RawMessage) {
		var n ItemNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}

		if n.Item.Type == "sleep" && activityClock != nil {
			activityClock.beginSleep(n.Item)
		}

		// Track final_answer phase messages so we only accumulate their text.
		if n.Item.Type == "agentMessage" && n.Item.Phase == "final_answer" {
			t.mu.Lock()
			t.finalAnswerIDs[n.Item.ID] = struct{}{}
			t.mu.Unlock()
		}
		if name, input, ok := itemToolCall(n.Item); ok {
			t.emitToolCallOnce(n.ThreadID, n.Item.ID, name, input, params)
		}
		if e, ok := t.subagentActivityEvent(n.Item); ok {
			e.Raw = params
			t.emit(e)
			if e.System.Subtype == "task_started" {
				t.subagents.start(t, activityClock, n.Item)
			}
		}

		// Emit system event for item start (useful for debugging/observability).
		e := t.event(msg.EventSystem)
		e.System = &msg.SystemEvent{
			Subtype: "item_started",
			Message: n.Item.Type,
		}
		e.Raw = params
		t.emit(e)
	})

	onNotification("item/completed", func(_ string, params json.RawMessage) {
		var n ItemNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		if n.Item.Type == "sleep" && activityClock != nil {
			activityClock.endSleep(n.Item.ID)
		}
		// For agentMessage items, emit the full completed text as a system event.
		// This provides the complete message without cut-up streaming.
		if n.Item.Type == "agentMessage" && n.Item.Text != "" {
			e := t.event(msg.EventSystem)
			e.System = &msg.SystemEvent{
				Subtype: "agent_message_complete",
				Message: n.Item.Text,
			}
			e.Raw = params
			t.emit(e)
		}
		streamedOutput := t.takeToolOutput(n.Item.ID)
		if name, output, isError, ok := itemToolResult(n.Item, streamedOutput); ok {
			t.emitToolResultOnce(n.Item.ID, name, output, isError, params)
		}
		if e, ok := t.subagentActivityEvent(n.Item); ok {
			e.Raw = params
			t.emit(e)
			if e.System.Subtype == "task_started" {
				t.subagents.start(t, activityClock, n.Item)
			}
		}
	})

	// --- Agent message (text streaming) ---
	onNotification("item/agentMessage/delta", func(_ string, params json.RawMessage) {
		var n AgentMessageDeltaNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}

		// Only accumulate text from final_answer phase messages for the result.
		t.mu.Lock()
		_, isFinalAnswer := t.finalAnswerIDs[n.ItemID]
		if isFinalAnswer {
			if t.text[n.ThreadID] == nil {
				t.text[n.ThreadID] = &strings.Builder{}
			}
			t.text[n.ThreadID].WriteString(n.Delta)
		}
		t.mu.Unlock()

		e := t.event(msg.EventStream)
		e.Stream = &msg.HarnessStream{
			Delta: &msg.BlockDelta{
				Index: 0,
				Type:  msg.DeltaText,
				Text:  n.Delta,
			},
			MessageID: n.ItemID,
		}
		e.Raw = params
		t.emit(e)
	})

	onNotification("item/agentMessage/completed", func(_ string, params json.RawMessage) {
		// Full text already accumulated from deltas — no event needed.
	})

	// --- Reasoning / thinking ---
	onNotification("item/reasoning/textDelta", func(_ string, params json.RawMessage) {
		var n ReasoningTextDeltaNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		e := t.event(msg.EventThinking)
		e.Thinking = &msg.ThinkingEvent{Text: n.Delta}
		e.Raw = params
		t.emit(e)
	})

	onNotification("item/reasoning/summaryTextDelta", func(_ string, params json.RawMessage) {
		var n ReasoningSummaryTextDeltaNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		e := t.event(msg.EventThinking)
		e.Thinking = &msg.ThinkingEvent{Text: n.Delta, Subtype: "summary"}
		e.Raw = params
		t.emit(e)
	})

	// --- Command execution ---
	onNotification("item/commandExecution/started", func(_ string, params json.RawMessage) {
		var n CommandExecutionStartedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		input, _ := json.Marshal(map[string]string{"command": n.Command})
		t.emitToolCallOnce(n.ThreadID, n.ItemID, "command_execution", input, params)
	})

	onNotification("item/commandExecution/outputDelta", func(_ string, params json.RawMessage) {
		var n CommandExecutionOutputDeltaNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		// Command output is tool data, not assistant narration. Retain deltas
		// only as a compatibility fallback; item/completed supplies the
		// authoritative aggregatedOutput in current app-server versions.
		t.appendToolOutput(n.ItemID, n.Delta)
	})

	onNotification("item/commandExecution/completed", func(_ string, params json.RawMessage) {
		var n CommandExecutionCompletedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		output := n.Output
		streamedOutput := t.takeToolOutput(n.ItemID)
		if output == "" {
			output = streamedOutput
		}
		t.emitToolResultOnce(n.ItemID, "command_execution", output, n.ExitCode != 0, params)
	})

	// --- File changes ---
	onNotification("item/fileChange/started", func(_ string, params json.RawMessage) {
		var n FileChangeStartedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		input, _ := json.Marshal(map[string]string{"path": n.Path})
		t.emitToolCallOnce(n.ThreadID, n.ItemID, "file_change", input, params)
	})

	onNotification("item/fileChange/outputDelta", func(_ string, params json.RawMessage) {
		var n FileChangeOutputDeltaNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		t.appendToolOutput(n.ItemID, n.Delta)
	})

	onNotification("item/fileChange/completed", func(_ string, params json.RawMessage) {
		var n FileChangeCompletedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		output := t.takeToolOutput(n.ItemID)
		if output == "" {
			output = n.Path
		}
		t.emitToolResultOnce(n.ItemID, "file_change", output, false, params)
	})

	// --- MCP tool calls ---
	onNotification("item/mcpToolCall/started", func(_ string, params json.RawMessage) {
		var n MCPToolCallStartedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		t.emitToolCallOnce(n.ThreadID, n.ItemID, n.ToolName, json.RawMessage(n.Arguments), params)
	})

	onNotification("item/mcpToolCall/completed", func(_ string, params json.RawMessage) {
		var n MCPToolCallCompletedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		t.emitToolResultOnce(n.ItemID, "mcp_tool_call", n.Output, false, params)
	})

	// --- Collab tool calls ---
	onNotification("item/collabToolCall/started", func(_ string, params json.RawMessage) {
		var n CollabToolCallStartedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		t.emitToolCallOnce(n.ThreadID, n.ItemID, n.ToolName, json.RawMessage(n.Arguments), params)
	})

	onNotification("item/collabToolCall/completed", func(_ string, params json.RawMessage) {
		var n CollabToolCallCompletedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		t.emitToolResultOnce(n.ItemID, "collab_tool_call", n.Output, false, params)
	})

	// --- Web search ---
	onNotification("item/webSearch/started", func(_ string, params json.RawMessage) {
		var n WebSearchStartedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		input, _ := json.Marshal(map[string]string{"query": n.Query})
		t.emitToolCallOnce(n.ThreadID, n.ItemID, "web_search", input, params)
	})

	onNotification("item/webSearch/completed", func(_ string, params json.RawMessage) {
		var n WebSearchCompletedNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		t.emitToolResultOnce(n.ItemID, "web_search", "", false, params)
	})

	// --- Plan ---
	onNotification("item/plan/delta", func(_ string, params json.RawMessage) {
		var n PlanDeltaNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		e := t.event(msg.EventPlan)
		e.Plan = &msg.PlanEvent{Text: n.Delta}
		e.Raw = params
		t.emit(e)
	})

	// --- Item errors ---
	onNotification("item/error", func(_ string, params json.RawMessage) {
		var n ItemErrorNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		e := t.event(msg.EventError)
		e.Error = &msg.ErrorEvent{Code: "ITEM_ERROR", Message: n.Message}
		e.Raw = params
		t.emit(e)
	})

	// --- Top-level error ---
	onNotification("error", func(_ string, params json.RawMessage) {
		var n struct {
			Message string `json:"message"`
			Code    string `json:"code,omitempty"`
		}
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		code := n.Code
		if code == "" {
			code = "SERVER_ERROR"
		}
		e := t.event(msg.EventError)
		e.Error = &msg.ErrorEvent{Code: code, Message: n.Message}
		e.Raw = params
		t.emit(e)
	})

	// --- Hook lifecycle ---
	//
	// Codex reports these with a full run summary; emitting them as the
	// canonical hook event is what lets bridge-server treat a codex hook the
	// same way it treats a Claude Code one. Filing them as EventSystem with a
	// subtype string reached the client as opaque text, so nothing downstream
	// could tell which hook ran, against which tool, or whether it blocked.
	onNotification("hook/started", func(_ string, params json.RawMessage) {
		t.emit(hookEvent(t, params, "started"))
	})

	onNotification("hook/completed", func(_ string, params json.RawMessage) {
		t.emit(hookEvent(t, params, "completed"))
	})

	// --- Turn diff/plan updates ---
	onNotification("turn/diff/updated", func(_ string, params json.RawMessage) {
		e := t.event(msg.EventSystem)
		e.System = &msg.SystemEvent{Subtype: "turn_diff_updated"}
		e.Raw = params
		t.emit(e)
	})

	onNotification("turn/plan/updated", func(_ string, params json.RawMessage) {
		var n struct {
			Plan string `json:"plan,omitempty"`
		}
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		e := t.event(msg.EventPlan)
		e.Plan = &msg.PlanEvent{Text: n.Plan}
		e.Raw = params
		t.emit(e)
	})

	// --- Thread compaction completed ---
	onNotification("thread/compacted", func(_ string, params json.RawMessage) {
		e := t.event(msg.EventSystem)
		e.System = &msg.SystemEvent{Subtype: "thread_compacted"}
		e.Raw = params
		t.emit(e)
	})

	// --- Model rerouted ---
	onNotification("model/rerouted", func(_ string, params json.RawMessage) {
		var n struct {
			ToModel string `json:"toModel"`
		}
		if err := json.Unmarshal(params, &n); err != nil {
			return
		}
		if n.ToModel != "" {
			t.setModel(n.ToModel)
		}
		e := t.event(msg.EventSystem)
		e.System = &msg.SystemEvent{Subtype: "model_rerouted", Message: n.ToModel}
		e.Raw = params
		t.emit(e)
	})

	// --- Auto-approval review ---
	onNotification("item/autoApprovalReview/started", func(_ string, params json.RawMessage) {
		e := t.event(msg.EventSystem)
		e.System = &msg.SystemEvent{Subtype: "auto_approval_review_started"}
		e.Raw = params
		t.emit(e)
	})

	onNotification("item/autoApprovalReview/completed", func(_ string, params json.RawMessage) {
		e := t.event(msg.EventSystem)
		e.System = &msg.SystemEvent{Subtype: "auto_approval_review_completed"}
		e.Raw = params
		t.emit(e)
	})

	// --- MCP tool call progress ---
	onNotification("item/mcpToolCall/progress", func(_ string, params json.RawMessage) {
		e := t.event(msg.EventSystem)
		e.System = &msg.SystemEvent{Subtype: "mcp_tool_call_progress"}
		e.Raw = params
		t.emit(e)
	})

	// --- Reasoning summary part added ---
	onNotification("item/reasoning/summaryPartAdded", func(_ string, params json.RawMessage) {
		e := t.event(msg.EventSystem)
		e.System = &msg.SystemEvent{Subtype: "reasoning_summary_part_added"}
		e.Raw = params
		t.emit(e)
	})

	// --- Command execution terminal interaction ---
	onNotification("item/commandExecution/terminalInteraction", func(_ string, params json.RawMessage) {
		e := t.event(msg.EventSystem)
		e.System = &msg.SystemEvent{Subtype: "terminal_interaction"}
		e.Raw = params
		t.emit(e)
	})

}

// RegisterApprovalHandlers wires codex's WebSocket *ApprovalRequest events
// to the session's permission gate.
//
// Codex sends these when approval_policy = on-request and a call wants out of
// the sandbox (see applyCanonicalPermissionMode); the bridge's PreToolUse
// hook has already gated the call by then. Each request is posted to the
// gate, and the answer is given in the shape each method's schema requires:
// codex 0.170 to 0.172 refuse the old {"approved":bool} with "missing field
// decision" and reject the call even after a person approved it.
//
//   - item/commandExecution and item/fileChange: decision accept / decline
//   - execCommandApproval and applyPatchApproval (protocol v1): decision
//     approved / denied
//   - item/permissions: the permissions granted, all those asked for or none
//
// Fail-closed: an empty gate address denies every request.
func (t *Translator) RegisterApprovalHandlers(srv *AppServer) {
	srv.OnRequest("item/commandExecution/requestApproval", func(_ string, params json.RawMessage) (json.RawMessage, error) {
		var req CommandApprovalRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, err
		}
		approved, _ := t.gateApproval("unified_exec", map[string]any{
			"command": req.Command,
		}, req.ItemID, params)
		return json.Marshal(ApprovalDecisionResponse{Decision: acceptOrDecline(approved)})
	})

	srv.OnRequest("item/fileChange/requestApproval", func(_ string, params json.RawMessage) (json.RawMessage, error) {
		var req FileChangeApprovalRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, err
		}
		approved, _ := t.gateApproval("apply_patch", map[string]any{
			"path":  req.Path,
			"patch": req.Patch,
		}, req.ItemID, params)
		return json.Marshal(ApprovalDecisionResponse{Decision: acceptOrDecline(approved)})
	})

	srv.OnRequest("item/permissions/requestApproval", func(_ string, params json.RawMessage) (json.RawMessage, error) {
		var req PermissionsApprovalRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, err
		}
		approved, _ := t.gateApproval("request_permissions", map[string]any{
			"permissions": req.Permissions,
		}, req.ItemID, params)
		granted := json.RawMessage(`{}`)
		if approved && len(req.Permissions) > 0 && string(req.Permissions) != "null" {
			granted = req.Permissions
		}
		return json.Marshal(PermissionsApprovalResponse{Permissions: granted, Scope: "turn"})
	})

	srv.OnRequest("applyPatchApproval", func(_ string, params json.RawMessage) (json.RawMessage, error) {
		approved, _ := t.gateApproval("apply_patch", json.RawMessage(params), "", params)
		return json.Marshal(ApprovalDecisionResponse{Decision: approvedOrDenied(approved)})
	})

	srv.OnRequest("execCommandApproval", func(_ string, params json.RawMessage) (json.RawMessage, error) {
		var req struct {
			Command string `json:"command,omitempty"`
		}
		_ = json.Unmarshal(params, &req)
		approved, _ := t.gateApproval("unified_exec", map[string]any{
			"command": req.Command,
		}, "", params)
		return json.Marshal(ApprovalDecisionResponse{Decision: approvedOrDenied(approved)})
	})

	// Headless: reject user input and dynamic tool calls.
	srv.OnRequest("item/tool/requestUserInput", func(_ string, _ json.RawMessage) (json.RawMessage, error) {
		return nil, &RPCError{Code: -32000, Message: "headless mode: user input not available"}
	})

	srv.OnRequest("item/tool/call", func(_ string, _ json.RawMessage) (json.RawMessage, error) {
		return nil, &RPCError{Code: -32000, Message: "headless mode: dynamic tool calls not supported"}
	})

	srv.OnRequest("mcpServer/elicitation/request", func(_ string, _ json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(map[string]string{"action": "cancel"})
	})

	srv.OnRequest("account/chatgptAuthTokens/refresh", func(_ string, _ json.RawMessage) (json.RawMessage, error) {
		return nil, &RPCError{Code: -32000, Message: "bridge does not manage auth tokens"}
	})
}

// gateApproval is the shared body of every *ApprovalRequest handler:
// post the request to the session's permission gate (or deny it when there
// is no gate address), then emit an EventApproval so the canonical event
// stream records the decision.
//
// toolName is the codex-side tool name — passed straight through to
// permission-store, no remapping. tool_use_id correlates the approval
// with its parked-ask banner in the UI (Item-ID from codex's payload
// is the natural fit). rawParams is the original WebSocket payload
// preserved on event.Raw.
func (t *Translator) gateApproval(toolName string, toolInput any, toolUseID string, rawParams json.RawMessage) (bool, string) {
	// Snapshot the URL + bridgeID under the lock — they can change as the
	// session evolves (SetPermissionGateURL / SetSessionID), but each
	// approval should use a consistent snapshot.
	t.mu.Lock()
	gateURL := t.permissionGateURL
	bridgeID := t.bridgeID
	t.mu.Unlock()

	var approved bool
	var reason string
	if gateURL == "" {
		// Until 2026-11-25 this approved every request. The session start
		// now fails without a gate address, so this is not reached in a
		// running session; if it ever is, nothing runs unchecked.
		log.Printf("[approval] no permission gate address — denying %s", toolName)
		approved = false
		reason = "denied: no permission gate address (" + permissionGateURLEnvironmentVariable + " is empty)"
	} else {
		approved, reason = gateViaPrehook(context.Background(), gateURL, bridgeID, toolName, toolInput, toolUseID)
	}

	// Emit EventApproval so consumers (event log, UI, etc.) see the
	// canonical record of the decision. Status reflects what we actually
	// sent back to codex — "approved" when allowed, "denied" otherwise.
	e := t.event(msg.EventApproval)
	status := "approved"
	action := "approve"
	if !approved {
		status = "denied"
		action = "deny"
	}
	e.Approval = &msg.ApprovalEvent{
		Action:   action,
		Status:   status,
		ToolName: toolName,
		Detail:   reason,
	}
	e.Raw = rawParams
	t.emit(e)

	return approved, reason
}

// truncateAtRuneBoundaryWithEllipsis is truncateAtRuneBoundary with "..."
// appended when anything was dropped, so the result runs up to maxBytes+3
// bytes. The two names differ for that reason: a fleet grep for
// truncateAtRuneBoundary still finds this one, and nobody reading a call site
// has to guess whether the ellipsis is inside the budget.
//
// Both callers are prehook-proxy log lines — a decision reason and an HTTP
// error body. Neither is stored or re-read, which is why this cut outlived the
// one in discover.go, but a proxied tool's reason is model-written text and
// carries multi-byte runes as a matter of course.
func truncateAtRuneBoundaryWithEllipsis(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return truncateAtRuneBoundary(s, maxBytes) + "..."
}
