package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kayushkin/llm-bridge/msg"
)

// A turn of three model calls, as codex reported a real one (rollout
// 01a1844c, 2026-10-28): the wrapper used to send only the third call as the
// turn's usage, 27,438 input and 58 output, when the turn had used 80,991 and
// 252, and put the running total in ContextTokens.
var threeCalls = []codexCallUsage{
	{InputTokens: 26900, CachedInputTokens: 18688, OutputTokens: 120, ReasoningOutputTokens: 19},
	{InputTokens: 26653, CachedInputTokens: 18688, OutputTokens: 74},
	{InputTokens: 27438, CachedInputTokens: 26368, OutputTokens: 58},
}

func wantThreeCallTurn(t *testing.T, usage msg.TokenUsage) {
	t.Helper()
	want := msg.TokenUsage{
		InputTokens:     80991 - 63744,
		CacheReadTokens: 63744,
		OutputTokens:    252,
		ReasoningTokens: 19,
		TotalTokens:     80991 + 252,
		ContextTokens:   27438,
		ContextLimit:    258400,
	}
	if usage.InputTokens != want.InputTokens || usage.CacheReadTokens != want.CacheReadTokens ||
		usage.OutputTokens != want.OutputTokens || usage.ReasoningTokens != want.ReasoningTokens ||
		usage.TotalTokens != want.TotalTokens || usage.ContextTokens != want.ContextTokens || usage.ContextLimit != want.ContextLimit {
		t.Errorf("turn usage = %+v\nwant %+v", usage, want)
	}
}

func TestATurnsUsageFromTheAppServerIsEveryCallOfTheTurn(t *testing.T) {
	var calls []*msg.APICallEvent
	var results []*msg.ResultEvent
	translator := NewTranslator("br_test", "req_test", func(event msg.Event) {
		if event.Type == msg.EventAPICall {
			calls = append(calls, event.APICall)
		}
		if event.Type == msg.EventResult {
			results = append(results, event.Result)
		}
	})
	server := NewAppServer("", 0, "")
	translator.RegisterHandlers(server)

	send := func(call codexCallUsage) {
		params, _ := json.Marshal(map[string]any{
			"threadId": "thread-1", "turnId": "turn-1",
			"tokenUsage": map[string]any{
				"last": map[string]any{"inputTokens": call.InputTokens, "cachedInputTokens": call.CachedInputTokens,
					"outputTokens": call.OutputTokens, "reasoningOutputTokens": call.ReasoningOutputTokens},
				"modelContextWindow": 258400,
			},
		})
		server.notifHandlers["thread/tokenUsage/updated"]("", params)
	}
	startUsageTurn(server, "thread-1")
	for index, call := range threeCalls {
		send(call)
		if len(calls) != index+1 || calls[index].InputTokens != call.InputTokens-call.CachedInputTokens || calls[index].CacheReadTokens != call.CachedInputTokens || calls[index].OutputTokens != call.OutputTokens {
			t.Fatalf("live usage for call %d: %+v", index, calls)
		}
	}
	server.notifHandlers["turn/completed"]("", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`))
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	wantThreeCallTurn(t, results[0].Usage)

	// The next turn starts from nothing, not from this turn's sum.
	startUsageTurn(server, "thread-1")
	send(threeCalls[2])
	server.notifHandlers["turn/completed"]("", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-2","status":"completed"}}`))
	if len(results) != 2 || results[1].Usage.OutputTokens != 58 {
		t.Fatalf("second turn usage = %+v, want only its own call", results[len(results)-1].Usage)
	}
}

func TestATurnsUsageFromARolloutIsEveryCallOfTheTurn(t *testing.T) {
	var rollout strings.Builder
	rollout.WriteString(`{"timestamp":"2026-10-28T21:15:53.000Z","type":"session_meta","payload":{"id":"01a1844c-0000-7000-8000-000000000000","cwd":"/tmp","timestamp":"2026-10-28T21:15:53.000Z"}}` + "\n")
	rollout.WriteString(`{"timestamp":"2026-10-28T21:15:53.100Z","type":"event_msg","payload":{"type":"user_message","message":"read the task","images":[]}}` + "\n")
	for _, call := range threeCalls {
		line, _ := json.Marshal(map[string]any{
			"timestamp": "2026-10-28T21:15:54.000Z", "type": "event_msg",
			"payload": map[string]any{"type": "token_count", "info": map[string]any{
				"last_token_usage": map[string]any{"input_tokens": call.InputTokens, "cached_input_tokens": call.CachedInputTokens,
					"output_tokens": call.OutputTokens, "reasoning_output_tokens": call.ReasoningOutputTokens},
				"total_token_usage":    map[string]any{"total_tokens": 81243},
				"model_context_window": 258400,
			}},
		})
		rollout.Write(line)
		rollout.WriteString("\n")
	}
	rollout.WriteString(`{"timestamp":"2026-10-28T21:15:57.000Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1","last_agent_message":"done","duration_ms":4000}}` + "\n")

	var result *msg.ResultEvent
	for _, event := range readAll(t, rollout.String()) {
		if event.Type == msg.EventResult {
			result = event.Result
		}
	}
	if result == nil {
		t.Fatal("no result event")
	}
	wantThreeCallTurn(t, result.Usage)
}

func TestAutoCompactThresholdUsesOnlyAnExplicitTotalContextOverride(t *testing.T) {
	for name, testCase := range map[string]struct {
		response string
		want     int
	}{
		"total":             {response: `{"config":{"modelAutoCompactTokenLimit":180000,"modelAutoCompactTokenLimitScope":"total"}}`, want: 180000},
		"body after prefix": {response: `{"config":{"modelAutoCompactTokenLimit":180000,"modelAutoCompactTokenLimitScope":"body_after_prefix"}}`},
		"no override":       {response: `{"config":{"modelAutoCompactTokenLimit":null,"modelAutoCompactTokenLimitScope":"total"}}`},
		"unknown scope":     {response: `{"config":{"modelAutoCompactTokenLimit":180000,"modelAutoCompactTokenLimitScope":"future_scope"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			config := ConfigReadResult{}
			if err := json.Unmarshal([]byte(testCase.response), &config); err != nil {
				t.Fatalf("unmarshal config/read response: %v", err)
			}
			if got := config.autoCompactThresholdTokens(); got != testCase.want {
				t.Fatalf("autoCompactThresholdTokens() = %d, want %d", got, testCase.want)
			}
		})
	}
}

func TestTranslatorAddsAnExplicitAutoCompactThresholdToEveryTurn(t *testing.T) {
	var results []*msg.ResultEvent
	translator := NewTranslator("br_test", "req_test", func(event msg.Event) {
		if event.Type == msg.EventResult {
			results = append(results, event.Result)
		}
	})
	translator.SetSessionID("thread-1")
	translator.SetAutoCompactThresholdTokens("thread-1", 180000)
	server := NewAppServer("", 0, "")
	translator.RegisterHandlers(server)

	usage := json.RawMessage(`{"threadId":"thread-1","turnId":"turn-1","tokenUsage":{"last":{"inputTokens":120,"cachedInputTokens":20,"outputTokens":4},"modelContextWindow":258400}}`)
	startUsageTurn(server, "thread-1")
	server.notifHandlers["thread/tokenUsage/updated"]("", usage)
	server.notifHandlers["turn/completed"]("", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`))
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	if got := results[0].Usage.AutoCompactThresholdTokens; got != 180000 {
		t.Fatalf("AutoCompactThresholdTokens = %d, want 180000", got)
	}

	usage = json.RawMessage(`{"threadId":"thread-1","turnId":"turn-2","tokenUsage":{"last":{"inputTokens":80,"outputTokens":3},"modelContextWindow":258400}}`)
	startUsageTurn(server, "thread-1")
	server.notifHandlers["thread/tokenUsage/updated"]("", usage)
	server.notifHandlers["turn/completed"]("", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-2","status":"completed"}}`))
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
	if got := results[1].Usage.AutoCompactThresholdTokens; got != 180000 {
		t.Fatalf("second turn AutoCompactThresholdTokens = %d, want 180000", got)
	}
}

func TestCallAndResultUseTheThreadModelAndFollowReroutes(t *testing.T) {
	var opened ThreadOpenResult
	if err := json.Unmarshal([]byte(`{"thread":{"id":"parent","modelProvider":"provider"},"model":"first"}`), &opened); err != nil {
		t.Fatal(err)
	}
	var models []string
	translator := NewTranslator("br_test", "req_test", func(event msg.Event) {
		if event.APICall != nil {
			models = append(models, event.APICall.Model)
		}
		if event.Result != nil {
			models = append(models, event.Result.Model)
		}
	})
	server := NewAppServer("", 0, "")
	translator.RegisterHandlers(server)
	translator.SetSessionID(opened.GetThreadID())
	translator.setModel(opened.Model)
	if handler := server.notifHandlers["thread/started"]; handler != nil {
		handler("", json.RawMessage(`{"thread":{"id":"parent","modelProvider":"provider"}}`))
	}
	startUsageTurn(server, "parent")
	sendUsage := func() {
		server.notifHandlers["thread/tokenUsage/updated"]("", json.RawMessage(`{"threadId":"parent","tokenUsage":{"last":{"inputTokens":10}}}`))
	}
	sendUsage()
	server.notifHandlers["model/rerouted"]("", json.RawMessage(`{"threadId":"parent","fromModel":"first","toModel":"second"}`))
	server.notifHandlers["model/rerouted"]("", json.RawMessage(`{"threadId":"child","toModel":"other"}`))
	sendUsage()
	server.notifHandlers["turn/completed"]("", json.RawMessage(`{"threadId":"parent","turn":{"id":"turn"}}`))
	if strings.Join(models, ",") != "first,second,second" {
		t.Fatalf("call and result models = %v", models)
	}
}

func startUsageTurn(server *AppServer, threadID string) {
	server.notifHandlers["turn/started"]("", json.RawMessage(`{"threadId":"`+threadID+`","turn":{"id":"turn"}}`))
}

func TestResumingAndRepeatedNotificationsDoNotBillTheSameCallAgain(t *testing.T) {
	calls := 0
	var usage msg.TokenUsage
	translator := NewTranslator("br_test", "request", func(event msg.Event) {
		if event.APICall != nil {
			calls++
		}
		if event.Result != nil {
			usage = event.Result.Usage
		}
	})
	server := NewAppServer("", 0, "")
	translator.RegisterHandlers(server)
	sendUsage := server.notifHandlers["thread/tokenUsage/updated"]
	sendUsage("", json.RawMessage(`{"threadId":"thread","tokenUsage":{"total":{"totalTokens":100},"last":{"inputTokens":100}}}`))
	translator.SetSessionID("thread")
	startUsageTurn(server, "thread")
	next := json.RawMessage(`{"threadId":"thread","tokenUsage":{"total":{"totalTokens":108},"last":{"inputTokens":6,"outputTokens":2}}}`)
	sendUsage("", next)
	sendUsage("", next)
	sendUsage("", json.RawMessage(`{"threadId":"thread","tokenUsage":{"total":{"totalTokens":116},"last":{"inputTokens":6,"outputTokens":2}}}`))
	server.notifHandlers["turn/completed"]("", json.RawMessage(`{"threadId":"thread","turn":{"id":"turn"}}`))
	if calls != 2 || usage.TotalTokens != 16 {
		t.Fatalf("got %d calls and %d tokens", calls, usage.TotalTokens)
	}
}
