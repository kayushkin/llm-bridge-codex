package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// accountReadAppServer answers account/read with result, or with an RPC
// error when result is empty, and records every method it was asked.
func accountReadAppServer(t *testing.T, result string, methods *[]string) *Codex {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var request struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if err := conn.ReadJSON(&request); err != nil {
				return
			}
			*methods = append(*methods, request.Method)
			answer := map[string]any{"jsonrpc": "2.0", "id": request.ID}
			if request.Method == "account/read" && result != "" {
				answer["result"] = json.RawMessage(result)
			} else {
				answer["error"] = map[string]any{"code": -32601, "message": "not answered by this fake"}
			}
			if err := conn.WriteJSON(answer); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial fake app-server: %v", err)
	}
	client := NewWSClient(conn)
	go client.ReadPump()
	t.Cleanup(func() { client.Close() })
	return NewCodex(func() *WSClient { return client })
}

func TestASignedInCodexStartsWithoutTheBridgeLoggingItIn(t *testing.T) {
	var methods []string
	b := &Bridge{codex: accountReadAppServer(t, `{"account":{"type":"chatgpt","email":null,"planType":"prolite"},"requiresOpenaiAuth":true}`, &methods)}
	if err := b.requireCodexSignedIn(context.Background()); err != nil {
		t.Fatalf("signed-in codex refused: %v", err)
	}
	if len(methods) != 1 || methods[0] != "account/read" {
		t.Fatalf("asked codex %v; want only account/read, never a login", methods)
	}
}

func TestASignedOutCodexRefusesTheSession(t *testing.T) {
	var methods []string
	b := &Bridge{codex: accountReadAppServer(t, `{"account":null,"requiresOpenaiAuth":true}`, &methods)}
	err := b.requireCodexSignedIn(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Fatalf("got %v; want a refusal saying codex is not signed in", err)
	}
}

func TestAProviderThatNeedsNoOpenAILoginStarts(t *testing.T) {
	var methods []string
	b := &Bridge{codex: accountReadAppServer(t, `{"account":null,"requiresOpenaiAuth":false}`, &methods)}
	if err := b.requireCodexSignedIn(context.Background()); err != nil {
		t.Fatalf("got %v; want a start, since the provider needs no OpenAI login", err)
	}
}

func TestAnUnansweredAccountReadRefusesTheSession(t *testing.T) {
	var methods []string
	b := &Bridge{codex: accountReadAppServer(t, "", &methods)}
	if err := b.requireCodexSignedIn(context.Background()); err == nil {
		t.Fatal("a failed account/read let the session start")
	}
}
