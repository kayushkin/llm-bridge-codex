package main

import (
	"encoding/json"
	"log"

	"github.com/kayushkin/llm-bridge/msg"
)

// subagentThreads turns the notifications of a session's subagents into
// events, each naming the call that started its subagent
// (msg.Event.HarnessParentID), so llm-bridge-server stores them in the
// subagent's own session.
//
// Codex sends a spawned subagent's notifications over its parent's connection:
// measured on codex-cli 0.165.0 and 0.180.0, the child thread's turn/started,
// items, token usage, thread/status/changed and turn/completed all arrive
// there, each with the child's threadId. Each child thread therefore gets a
// Translator of its own, with its own turn, text and usage. One translator for
// both read the child's answer as the parent's text and the child's
// turn/completed as the end of the parent's turn; and dropping the child's
// notifications, as this did until 2026-12-26, left its session with nothing
// but its state, and its model calls out of the parent's cost.
//
// What is missing is what the subagent was asked. Codex encrypts the message a
// spawn_agent or followup_task call carries, in the rollout files as well, and
// no notification holds it.
//
// Notifications arrive one at a time, on the connection's read loop, so there
// is no lock.
type subagentThreads struct {
	byThreadID map[string]*subagentThread
	// unannounced holds the threads whose notifications were dropped because
	// no subAgentActivity item had named them, so each is logged once.
	unannounced map[string]bool
}

type subagentThread struct {
	translator *Translator
	handlers   map[string]NotificationHandler
	// toolUseID is the item id of the latest call that started the subagent
	// or sent it more work, the id its task_started was announced under.
	toolUseID string
}

func newSubagentThreads() *subagentThreads {
	return &subagentThreads{byThreadID: map[string]*subagentThread{}, unannounced: map[string]bool{}}
}

// start notes that the agent t translates for started the subagent item names,
// or sent it more work.
func (s *subagentThreads) start(t *Translator, clock *appServerActivityClock, item CodexItem) {
	thread := s.byThreadID[item.AgentThreadID]
	if thread == nil {
		thread = &subagentThread{handlers: map[string]NotificationHandler{}}
		thread.translator = t.forSubagentThread(item.AgentThreadID, func(event msg.Event) {
			// An event of a subagent this one started names that one already.
			// A task frame is about such a subagent, and belongs on the stream
			// of the session whose process runs them all.
			isTaskFrame := event.System != nil && event.System.TaskID != ""
			if event.HarnessParentID == "" && !isTaskFrame {
				event.HarnessParentID = thread.toolUseID
			}
			t.emit(event)
		})
		thread.translator.registerHandlers(func(method string, handler NotificationHandler) {
			thread.handlers[method] = handler
		}, clock)
		s.byThreadID[item.AgentThreadID] = thread
	}
	thread.toolUseID = item.ID
	if item.Model != nil && *item.Model != "" {
		thread.translator.setModel(*item.Model)
	}
}

// notify hands a notification to the subagent whose thread it names.
func (s *subagentThreads) notify(threadID, method string, params json.RawMessage) {
	thread := s.byThreadID[threadID]
	if thread == nil {
		if !s.unannounced[threadID] {
			s.unannounced[threadID] = true
			log.Printf("[codex] %s names thread %s, which is neither this session's nor a subagent it was told of; its notifications are dropped", method, threadID)
		}
		return
	}
	if handler := thread.handlers[method]; handler != nil {
		handler(method, params)
	}
}

// forSubagentThread returns a translator for a subagent that the agent t
// translates for started. Its events carry the parent's harness session id, as
// a Claude Code subagent's do: the server takes the session's id from them.
func (t *Translator) forSubagentThread(threadID string, emit func(msg.Event)) *Translator {
	t.mu.Lock()
	defer t.mu.Unlock()
	child := NewTranslator(t.sessionID, "", emit)
	child.bridgeID = t.bridgeID
	child.threadID = threadID
	child.isSubagent = true
	child.model = t.model
	child.serviceTier = t.serviceTier
	child.subagents = t.subagents
	return child
}
