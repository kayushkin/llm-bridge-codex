package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kayushkin/llm-bridge/msg"
)

// Use the same WebSocket and notification handlers as a live session.
func startTestTurn(t *testing.T, idleTimeout time.Duration) (*Bridge, *websocket.Conn, <-chan error) {
	t.Helper()
	bridge, peer, finished, _ := startTestTurnWith(t, Config{TurnIdleTimeout: idleTimeout})
	return bridge, peer, finished
}

// startTestTurnWith starts a turn on a bridge with this config, and answers
// what turn/start carried.
func startTestTurnWith(t *testing.T, cfg Config) (*Bridge, *websocket.Conn, <-chan error, TurnStartParams) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	bridge := NewBridge(cfg, nil)
	if err := bridge.Init(t.Context(), "br_test", "request", func(msg.Event) {}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bridge.state.Close() })
	bridge.threadID = "parent"
	bridge.trans.SetSessionID(bridge.threadID)
	connections := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		connections <- conn
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	peer := <-connections
	t.Cleanup(func() { peer.Close() })
	if err := peer.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	client := NewWSClient(conn)
	client.activityClock = bridge.activityClock
	for method, handler := range bridge.app.notifHandlers {
		client.OnNotification(method, handler)
	}
	bridge.codex = NewCodex(func() *WSClient { return client })
	go client.ReadPump()
	t.Cleanup(func() { client.Close(); <-client.done })
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	t.Cleanup(cancel)
	finished := make(chan error, 1)
	go func() { finished <- bridge.startTurn(ctx, "test") }()
	var request RPCRequest
	if err := peer.ReadJSON(&request); err != nil || request.Method != "turn/start" {
		t.Fatalf("start: %+v, %v", request, err)
	}
	if err := peer.WriteJSON(RPCResponse{ID: request.ID, Result: json.RawMessage(`{"turn":{"id":"turn-1","status":"inProgress","items":[]}}`)}); err != nil {
		t.Fatal(err)
	}
	var started TurnStartParams
	if err := json.Unmarshal(request.Params, &started); err != nil {
		t.Fatal(err)
	}
	return bridge, peer, finished, started
}

func notifyTestTurn(t *testing.T, peer *websocket.Conn, method, params string) {
	t.Helper()
	if err := peer.WriteJSON(RPCRequest{Method: method, Params: json.RawMessage(params)}); err != nil {
		t.Fatal(err)
	}
}

func TestSleepOutlivesWatchdog(t *testing.T) {
	_, peer, finished := startTestTurn(t, 100*time.Millisecond)
	notifyTestTurn(t, peer, "turn/started", `{"threadId":"parent","turn":{"id":"turn-1"}}`)
	notifyTestTurn(t, peer, "item/started", `{"threadId":"parent","turnId":"turn-1","item":{"type":"sleep","id":"wait","durationMs":2510000}}`)
	time.Sleep(300 * time.Millisecond)
	notifyTestTurn(t, peer, "item/completed", `{"threadId":"parent","turnId":"turn-1","item":{"type":"sleep","id":"wait","durationMs":300}}`)
	notifyTestTurn(t, peer, "turn/completed", `{"threadId":"parent","turn":{"id":"turn-1","status":"completed"}}`)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func answerTestInterrupt(t *testing.T, peer *websocket.Conn) {
	t.Helper()
	var request RPCRequest
	if err := peer.ReadJSON(&request); err != nil {
		t.Fatal(err)
	}
	var target TurnInterruptParams
	if err := json.Unmarshal(request.Params, &target); err != nil {
		t.Fatal(err)
	}
	if request.Method != "turn/interrupt" || target.ThreadID != "parent" || target.TurnID != "turn-1" {
		t.Fatalf("wrong interrupt: %s %s", request.Method, request.Params)
	}
	if err := peer.WriteJSON(RPCResponse{ID: request.ID, Result: json.RawMessage("{}")}); err != nil {
		t.Fatal(err)
	}
}

func TestSilentTurnInterruptIncludesTurnID(t *testing.T) {
	_, peer, finished := startTestTurn(t, 100*time.Millisecond)
	answerTestInterrupt(t, peer)
	var timeout *turnIdleTimeoutError
	if err := <-finished; !errors.As(err, &timeout) || !strings.Contains(err.Error(), "interrupted the turn") {
		t.Fatalf("timeout: %v", err)
	}
}

func TestSleepDeadlineBoundsQuietTime(t *testing.T) {
	now := time.Unix(0, 0)
	clock := newAppServerActivityClock(func() time.Time { return now })
	server := NewAppServer("", 0, "")
	server.SetActivityClock(clock)
	translator := NewTranslator("br_test", "request", func(msg.Event) {})
	translator.SetSessionID("parent")
	translator.RegisterHandlers(server)
	sleep := json.RawMessage(`{"threadId":"parent","turnId":"turn-1","item":{"type":"sleep","id":"wait","durationMs":2510000}}`)
	checkQuiet := func(want time.Duration) {
		t.Helper()
		if quiet, _ := clock.quietDuration(); quiet != want {
			t.Fatalf("quiet time %s, want %s", quiet, want)
		}
	}
	server.notifHandlers["item/started"]("", sleep)
	now = now.Add(20 * time.Minute)
	checkQuiet(0)
	// A repeated start must not move the original deadline.
	server.notifHandlers["item/started"]("", sleep)
	now = now.Add(22 * time.Minute)
	checkQuiet(10 * time.Second)
	now = now.Add(20 * time.Minute)
	checkQuiet(20*time.Minute + 10*time.Second)

	// User input can wake the tool before the planned deadline.
	clock.beginTurn()
	server.notifHandlers["item/started"]("", sleep)
	now = now.Add(time.Minute)
	server.notifHandlers["item/completed"]("", sleep)
	now = now.Add(5 * time.Minute)
	checkQuiet(5 * time.Minute)

	// An interrupted sleep must not protect the next turn or another thread.
	server.notifHandlers["item/started"]("", sleep)
	clock.beginTurn()
	server.notifHandlers["item/started"]("", json.RawMessage(`{"threadId":"child","turnId":"other","item":{"type":"sleep","id":"child-wait","durationMs":2510000}}`))
	now = now.Add(20 * time.Minute)
	checkQuiet(20 * time.Minute)
}

func TestManualInterruptTargetsTheParentTurn(t *testing.T) {
	bridge, peer, finished := startTestTurn(t, 0)
	deadline := time.Now().Add(2 * time.Second)
	for bridge.activeTurn.Load() == nil {
		if time.Now().After(deadline) {
			t.Fatal("turn/start did not publish the active turn")
		}
		time.Sleep(time.Millisecond)
	}
	notifyTestTurn(t, peer, "turn/completed", `{"threadId":"child","turn":{"id":"child-turn","status":"completed"}}`)
	notifyTestTurn(t, peer, "item/started", `{"threadId":"parent","turnId":"turn-1","item":{"type":"sleep","id":"wait","durationMs":2510000}}`)
	result := make(chan error, 1)
	go func() { result <- bridge.HandleInterrupt(t.Context()) }()
	answerTestInterrupt(t, peer)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	notifyTestTurn(t, peer, "turn/completed", `{"threadId":"parent","turn":{"id":"turn-1","status":"interrupted"}}`)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if bridge.activeTurn.Load() != nil {
		t.Fatal("completed turn still available for interrupt")
	}
}
