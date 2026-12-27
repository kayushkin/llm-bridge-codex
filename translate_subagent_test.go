package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

// The notifications below are the ones codex-cli 0.165.0 sent for one parent
// turn that spawned a subagent, waited for it and closed it, trimmed to the
// fields the translator reads. The child's own turn arrives on the same
// connection, naming the child's thread.
const (
	parentThread = "01a18959-3e41-72e1-89b1-7a8c7178f6b5"
	childThread  = "01a18959-5183-7253-9293-7dffbc98dfea"
)

func subagentActivity(id, kind string) json.RawMessage {
	return json.RawMessage(`{"threadId":"` + parentThread + `","turnId":"turn-parent","item":{"type":"subAgentActivity","id":"` + id +
		`","kind":"` + kind + `","agentThreadId":"` + childThread + `","agentPath":"/root/hello"}}`)
}

func TestSubagentActivityBecomesTaskFramesAndChildEventsNameTheirSubagent(t *testing.T) {
	var events []msg.Event
	translator := NewTranslator("br_test", "req_test", func(event msg.Event) {
		events = append(events, event)
	})
	translator.SetSessionID(parentThread)
	server := NewAppServer("", 0, "")
	translator.RegisterHandlers(server)
	send := func(method string, params json.RawMessage) { server.notifHandlers[method]("", params) }

	// Each subAgentActivity item comes twice, on item/started and on
	// item/completed.
	send("item/started", subagentActivity("call_spawn", "started"))
	send("item/completed", subagentActivity("call_spawn", "started"))
	send("turn/started", json.RawMessage(`{"threadId":"`+childThread+`","turn":{"id":"turn-child"}}`))
	send("item/completed", json.RawMessage(`{"threadId":"`+childThread+`","turnId":"turn-child","item":{"type":"agentMessage","id":"msg-child","text":"hello","phase":"final_answer"}}`))
	send("turn/completed", json.RawMessage(`{"threadId":"`+childThread+`","turn":{"id":"turn-child","status":"completed","durationMs":2281}}`))
	send("item/started", subagentActivity("subagent-completed-turn-child", "completed"))
	send("item/completed", subagentActivity("subagent-completed-turn-child", "completed"))
	send("item/started", subagentActivity("call_close", "interrupted"))
	send("item/completed", subagentActivity("call_close", "interrupted"))
	send("turn/completed", json.RawMessage(`{"threadId":"`+parentThread+`","turn":{"id":"turn-parent","status":"completed","durationMs":9000}}`))

	var tasks []*msg.SystemEvent
	results, childMessages := 0, 0
	for _, event := range events {
		if event.HarnessSessionID != parentThread {
			t.Errorf("event %s carries harness session %q, want the parent's %q", event.Type, event.HarnessSessionID, parentThread)
		}
		switch {
		case event.Type == msg.EventResult:
			results++
		case event.Type == msg.EventSystem && event.System.Subtype == "agent_message_complete":
			childMessages++
			if event.HarnessParentID != "call_spawn" {
				t.Errorf("the child's message names call %q, want call_spawn: without it the message is the parent's", event.HarnessParentID)
			}
		case event.Type == msg.EventSystem && (event.System.Subtype == "task_started" || event.System.Subtype == "task_notification"):
			tasks = append(tasks, event.System)
		}
	}
	if results != 1 {
		t.Errorf("got %d result events, want 1: the child's turn/completed must not end the parent's turn", results)
	}
	if childMessages != 1 {
		t.Errorf("got the child's message %d times, want once", childMessages)
	}
	if len(tasks) != 3 {
		t.Fatalf("got %d task frames, want 3 (started, completed, canceled): %+v", len(tasks), tasks)
	}
	started := tasks[0]
	if started.Subtype != "task_started" || started.TaskID != childThread || started.ToolUseID != "call_spawn" ||
		started.TaskType != msg.TaskTypeLocalAgent || started.SubagentHarnessSessionID != childThread ||
		started.Description != "/root/hello" {
		t.Errorf("task_started = %+v", started)
	}
	if started.SubagentSessionID != "" {
		t.Errorf("subagent_session_id = %q; only the server may set it", started.SubagentSessionID)
	}
	if tasks[1].Subtype != "task_notification" || tasks[1].TaskID != childThread || tasks[1].TaskStatus != msg.TaskStatusCompleted {
		t.Errorf("second task frame = %+v, want task_notification completed", tasks[1])
	}
	if tasks[2].TaskStatus != msg.TaskStatusCancelled {
		t.Errorf("third task frame = %+v, want task_notification canceled", tasks[2])
	}
}

// Before SetSessionID names the session's thread, nothing is known to be
// another thread's, so nothing is dropped.
func TestNotificationsPassBeforeTheThreadIsKnown(t *testing.T) {
	var events []msg.Event
	translator := NewTranslator("br_test", "req_test", func(event msg.Event) {
		events = append(events, event)
	})
	server := NewAppServer("", 0, "")
	translator.RegisterHandlers(server)
	server.notifHandlers["thread/status/changed"]("", json.RawMessage(`{"threadId":"`+childThread+`","status":{"type":"idle"}}`))
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
}

// threadNotifications builds the notifications of one Codex thread.
type threadNotifications struct {
	send   func(method string, params json.RawMessage)
	thread string
}

func (n threadNotifications) startTurn() {
	n.send("turn/started", json.RawMessage(`{"threadId":"`+n.thread+`","turn":{"id":"turn-`+n.thread+`"}}`))
}

func (n threadNotifications) completeTurn() {
	n.send("turn/completed", json.RawMessage(`{"threadId":"`+n.thread+`","turn":{"id":"turn-`+n.thread+`","status":"completed"}}`))
}

func (n threadNotifications) call(total int) {
	n.send("thread/tokenUsage/updated", json.RawMessage(fmt.Sprintf(
		`{"threadId":%q,"tokenUsage":{"total":{"totalTokens":%d},"last":{"inputTokens":100,"cachedInputTokens":40,"outputTokens":10},"modelContextWindow":1000}}`, n.thread, total)))
}

func (n threadNotifications) say(itemID, text string) {
	n.send("item/agentMessage/delta", json.RawMessage(fmt.Sprintf(`{"threadId":%q,"itemId":%q,"delta":%q}`, n.thread, itemID, text)))
}

func (n threadNotifications) run(itemID, command string) {
	for _, method := range []string{"item/started", "item/completed"} {
		n.send(method, json.RawMessage(fmt.Sprintf(
			`{"threadId":%q,"item":{"type":"commandExecution","id":%q,"command":%q,"status":"completed","aggregatedOutput":"ok","exitCode":0}}`, n.thread, itemID, command)))
	}
}

func (n threadNotifications) subagent(itemID, kind, child, model string) {
	for _, method := range []string{"item/started", "item/completed"} {
		n.send(method, json.RawMessage(fmt.Sprintf(
			`{"threadId":%q,"item":{"type":"subAgentActivity","id":%q,"kind":%q,"agentThreadId":%q,"agentPath":"/root/a","model":%q}}`, n.thread, itemID, kind, child, model)))
	}
}

func newThreadRecorder() (agent func(thread string) threadNotifications, events *[]msg.Event) {
	events = &[]msg.Event{}
	translator := NewTranslator("br_test", "req_test", func(event msg.Event) { *events = append(*events, event) })
	translator.SetSessionID("parent")
	translator.setModel("model-parent")
	server := NewAppServer("", 0, "")
	translator.RegisterHandlers(server)
	send := func(method string, params json.RawMessage) { server.notifHandlers[method]("", params) }
	return func(thread string) threadNotifications { return threadNotifications{send, thread} }, events
}

func TestEachAgentsWorkNamesTheCallThatStartedIt(t *testing.T) {
	agent, events := newThreadRecorder()
	parent, child, inner := agent("parent"), agent("child"), agent("inner")

	parent.startTurn()
	parent.subagent("call_spawn", "started", "child", "model-child")
	child.startTurn()
	child.say("m1", "child speaks")
	child.run("exec-1", "echo one")
	child.call(110)
	child.subagent("call_inner", "started", "inner", "")
	inner.startTurn()
	inner.say("m2", "inner speaks")
	inner.call(110)
	inner.completeTurn()
	child.subagent("done_inner", "completed", "inner", "")
	child.completeTurn()
	parent.subagent("done_child", "completed", "child", "")
	parent.subagent("call_more", "interacted", "child", "")
	child.startTurn()
	child.say("m3", "child again")
	child.call(220)
	child.completeTurn()
	parent.say("m4", "parent speaks")
	parent.call(110)
	parent.completeTurn()

	var got []string
	for _, e := range *events {
		if e.BridgeSessionID != "br_test" || e.HarnessSessionID != "parent" {
			t.Errorf("%s carries sessions %q and %q, want br_test and parent", e.Type, e.BridgeSessionID, e.HarnessSessionID)
		}
		var what string
		switch {
		case e.Type == msg.EventStream:
			what = e.Stream.Delta.Text
		case e.Type == msg.EventToolCall:
			what = "ran " + e.ToolCall.ToolID
		case e.Type == msg.EventToolResult:
			what = "result " + e.ToolResult.ToolID
		case e.Type == msg.EventAPICall:
			what = "call of " + e.APICall.Model
		case e.Type == msg.EventResult:
			what = "turn over: " + e.Result.Model
		case e.Type == msg.EventSystem && e.System.TaskID != "":
			what = strings.TrimSpace(e.System.Subtype + " " + e.System.TaskID + " " + e.System.ParentTaskID)
		default:
			continue
		}
		got = append(got, e.HarnessParentID+": "+what)
	}
	want := []string{
		": task_started child",
		"call_spawn: child speaks",
		"call_spawn: ran exec-1",
		"call_spawn: result exec-1",
		"call_spawn: call of model-child",
		": task_started inner child",
		"call_inner: inner speaks",
		"call_inner: call of model-child",
		": task_notification inner",
		": task_notification child",
		": task_started child",
		"call_more: child again",
		"call_more: call of model-child",
		": parent speaks",
		": call of model-parent",
		": turn over: model-parent",
	}
	if !slices.Equal(got, want) {
		t.Errorf("events:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// Work whose subagent is not known has nowhere to go: as the session's own it
// would put another agent's words in the parent's mouth.
func TestThreadNoActivityItemNamedIsDropped(t *testing.T) {
	agent, events := newThreadRecorder()
	stranger := agent("stranger")
	stranger.startTurn()
	stranger.say("m1", "who am I")
	stranger.call(110)
	stranger.completeTurn()
	if len(*events) != 0 {
		t.Errorf("got %d events, want none", len(*events))
	}
}

// A parent that waits for a subagent sends nothing while the subagent sleeps,
// and the turn's quiet limit has to know why.
func TestSubagentSleepHoldsTheTurnOpen(t *testing.T) {
	now := time.Unix(1_000, 0)
	clock := newAppServerActivityClock(func() time.Time { return now })
	translator := NewTranslator("br_test", "req_test", func(msg.Event) {})
	translator.SetSessionID("parent")
	server := NewAppServer("", 0, "")
	server.SetActivityClock(clock)
	translator.RegisterHandlers(server)
	send := func(method string, params json.RawMessage) { server.notifHandlers[method]("", params) }
	threadNotifications{send, "parent"}.subagent("call_spawn", "started", "child", "")
	send("item/started", json.RawMessage(`{"threadId":"child","item":{"type":"sleep","id":"nap","durationMs":3600000}}`))
	if _, sleeping := clock.sleepDeadlines["nap"]; !sleeping {
		t.Error("the subagent's sleep is unknown to the turn's quiet limit")
	}
	send("item/completed", json.RawMessage(`{"threadId":"child","item":{"type":"sleep","id":"nap","durationMs":3600000}}`))
	if _, sleeping := clock.sleepDeadlines["nap"]; sleeping {
		t.Error("the subagent's sleep is still held after it ended")
	}
}
