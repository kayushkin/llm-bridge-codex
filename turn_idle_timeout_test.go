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
)

// A turn that keeps codex busy past the idle limit must still end only when
// codex says it is done: the old fixed 30-minute cap ended such turns.
func TestBusyTurnOutlivesTheIdleTimeout(t *testing.T) {
	clock := newAppServerActivityClock(time.Now)
	turnDone := make(chan struct{}, 1)
	idleTimeout := 100 * time.Millisecond

	go func() {
		for range 20 { // 20 × 25 ms = 500 ms, five times the idle limit
			time.Sleep(25 * time.Millisecond)
			clock.recordActivity()
		}
		turnDone <- struct{}{}
	}()

	started := time.Now()
	if err := waitForTurnEnd(context.Background(), turnDone, clock, idleTimeout); err != nil {
		t.Fatalf("busy turn ended with %v", err)
	}
	if elapsed := time.Since(started); elapsed < 400*time.Millisecond {
		t.Fatalf("returned after %s, before codex finished", elapsed)
	}
}

func TestQuietTurnEndsWithAnIdleTimeoutError(t *testing.T) {
	clock := newAppServerActivityClock(time.Now)
	idleTimeout := 50 * time.Millisecond

	started := time.Now()
	err := waitForTurnEnd(context.Background(), make(chan struct{}), clock, idleTimeout)
	var idleErr *turnIdleTimeoutError
	if !errors.As(err, &idleErr) {
		t.Fatalf("got %v, want a turnIdleTimeoutError", err)
	}
	if elapsed := time.Since(started); elapsed < idleTimeout {
		t.Fatalf("timed out after %s, before the %s limit", elapsed, idleTimeout)
	}
	if !strings.Contains(err.Error(), turnIdleTimeoutEnvironmentVariable) {
		t.Fatalf("error %q does not name the setting that controls it", err)
	}
}

// Activity part-way through the wait pushes the deadline back from that
// moment, not from the start of the wait.
func TestActivityMovesTheIdleDeadline(t *testing.T) {
	clock := newAppServerActivityClock(time.Now)
	idleTimeout := 100 * time.Millisecond

	go func() {
		time.Sleep(80 * time.Millisecond)
		clock.recordActivity()
	}()

	started := time.Now()
	err := waitForTurnEnd(context.Background(), make(chan struct{}), clock, idleTimeout)
	var idleErr *turnIdleTimeoutError
	if !errors.As(err, &idleErr) {
		t.Fatalf("got %v, want a turnIdleTimeoutError", err)
	}
	if elapsed := time.Since(started); elapsed < 180*time.Millisecond {
		t.Fatalf("timed out after %s; activity at 80 ms should have held it to at least 180 ms", elapsed)
	}
}

// An approval can wait hours for a person. While one is open the turn is
// not idle, however long it takes; the quiet time counts from the answer.
func TestPendingRequestHoldsOffTheIdleTimeout(t *testing.T) {
	clock := newAppServerActivityClock(time.Now)
	idleTimeout := 50 * time.Millisecond
	clock.beginRequest()

	result := make(chan error, 1)
	started := time.Now()
	go func() {
		result <- waitForTurnEnd(context.Background(), make(chan struct{}), clock, idleTimeout)
	}()

	select {
	case err := <-result:
		t.Fatalf("turn ended with %v while a request was pending", err)
	case <-time.After(300 * time.Millisecond):
	}

	clock.endRequest()
	answeredAt := time.Now()
	select {
	case err := <-result:
		var idleErr *turnIdleTimeoutError
		if !errors.As(err, &idleErr) {
			t.Fatalf("got %v, want a turnIdleTimeoutError", err)
		}
		if quietAfterAnswer := time.Since(answeredAt); quietAfterAnswer < idleTimeout-10*time.Millisecond {
			t.Fatalf("timed out %s after the answer; quiet time must count from the answer", quietAfterAnswer)
		}
		if time.Since(started) < 300*time.Millisecond+idleTimeout-10*time.Millisecond {
			t.Fatalf("timed out too early")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("turn never timed out after the request was answered")
	}
}

func TestZeroIdleTimeoutWaitsForTheTurnToEnd(t *testing.T) {
	clock := newAppServerActivityClock(time.Now)
	turnDone := make(chan struct{}, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		turnDone <- struct{}{}
	}()
	if err := waitForTurnEnd(context.Background(), turnDone, clock, 0); err != nil {
		t.Fatalf("got %v, want nil", err)
	}
}

func TestCancelledContextEndsTheWait(t *testing.T) {
	clock := newAppServerActivityClock(time.Now)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitForTurnEnd(ctx, make(chan struct{}), clock, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

func TestTurnIdleTimeoutFromEnvironment(t *testing.T) {
	cases := []struct {
		value   string
		want    time.Duration
		wantErr bool
	}{
		{value: "", want: defaultTurnIdleTimeout},
		{value: "0", want: 0},
		{value: "90", want: 90 * time.Second},
		{value: "-1", wantErr: true},
		{value: "ten", wantErr: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.value, func(t *testing.T) {
			t.Setenv(turnIdleTimeoutEnvironmentVariable, testCase.value)
			got, err := turnIdleTimeoutFromEnvironment()
			if testCase.wantErr {
				if err == nil {
					t.Fatalf("got %s, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != testCase.want {
				t.Fatalf("got %s, want %s", got, testCase.want)
			}
		})
	}
}

// The client must feed the clock from the wire: every message counts as
// activity, and a server request counts as pending until its handler returns.
func TestWSClientFeedsTheActivityClock(t *testing.T) {
	serverConn := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		serverConn <- conn
	}))
	defer server.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	appServer := <-serverConn
	defer appServer.Close()

	start := time.Now()
	var fakeNow time.Time = start
	clock := newAppServerActivityClock(func() time.Time { return fakeNow })
	client := NewWSClient(conn)
	client.activityClock = clock

	notified := make(chan struct{}, 1)
	client.OnNotification("item/agentMessage/delta", func(string, json.RawMessage) { notified <- struct{}{} })
	releaseApproval := make(chan struct{})
	approvalStarted := make(chan struct{}, 1)
	client.OnRequest("item/commandExecution/requestApproval", func(string, json.RawMessage) (json.RawMessage, error) {
		approvalStarted <- struct{}{}
		<-releaseApproval
		return json.RawMessage(`{"decision":"accept"}`), nil
	})
	go client.ReadPump()
	defer client.Close()

	// The clock is read under its lock; the fake time is only written here,
	// between reads, so no read races with it.
	clock.mutex.Lock()
	fakeNow = start.Add(time.Hour)
	clock.mutex.Unlock()
	if quiet, _ := clock.quietDuration(); quiet != time.Hour {
		t.Fatalf("quiet %s before any message, want 1h", quiet)
	}

	if err := appServer.WriteJSON(map[string]any{"jsonrpc": "2.0", "method": "item/agentMessage/delta", "params": map[string]any{}}); err != nil {
		t.Fatalf("send notification: %v", err)
	}
	<-notified
	if quiet, pending := clock.quietDuration(); quiet != 0 || pending {
		t.Fatalf("after a notification: quiet %s pending %v, want 0 and false", quiet, pending)
	}

	if err := appServer.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "item/commandExecution/requestApproval", "params": map[string]any{}}); err != nil {
		t.Fatalf("send request: %v", err)
	}
	<-approvalStarted
	if _, pending := clock.quietDuration(); !pending {
		t.Fatal("request not counted as pending while its handler runs")
	}

	close(releaseApproval)
	var response map[string]any
	if err := appServer.ReadJSON(&response); err != nil {
		t.Fatalf("read response: %v", err)
	}
	// The response is written before the deferred endRequest runs; wait
	// for it briefly.
	deadline := time.Now().Add(time.Second)
	for {
		if _, pending := clock.quietDuration(); !pending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request still pending after its handler returned")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
