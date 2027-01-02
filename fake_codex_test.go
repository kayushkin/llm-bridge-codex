package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The test binary stands in for codex: started as `<test binary> app-server …`
// with fakeCodexFolderVariable set, it runs the fake app-server below.
const (
	// fakeCodexFolderVariable is where the fake writes what happened to it:
	// starts (one pid and port a line) and requests (one fakeCodexRequest a line).
	fakeCodexFolderVariable = "FAKE_CODEX_FOLDER"
	// fakeCodexFailingStartsVariable is how many of the first starts fail.
	fakeCodexFailingStartsVariable = "FAKE_CODEX_FAILING_STARTS"
	// fakeCodexFailureVariable is how they fail: "exit", "never listen", or
	// "refuse thread", which answers everything but thread/start and
	// thread/resume, or "crash on thread", which ends on those two.
	fakeCodexFailureVariable = "FAKE_CODEX_FAILURE"
	// fakeCodexListenDelayVariable is how long a start takes to listen.
	fakeCodexListenDelayVariable = "FAKE_CODEX_LISTEN_DELAY"
	// holdAppServerVariable turns the test binary into a wrapper that starts an
	// app-server and waits to be killed.
	holdAppServerVariable = "FAKE_CODEX_HOLD_APP_SERVER"
)

type fakeCodexRequest struct {
	Start  int             `json:"start"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func TestMain(m *testing.M) {
	if os.Getenv(fakeCodexFolderVariable) != "" {
		if len(os.Args) > 1 && os.Args[1] == "app-server" {
			runFakeCodex()
			os.Exit(0)
		}
		if os.Getenv(holdAppServerVariable) != "" {
			if err := NewAppServer(os.Args[0], 0, "").Start(contextForHeldAppServer); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			time.Sleep(time.Minute)
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func appendFakeCodexLine(file, line string) {
	f, err := os.OpenFile(filepath.Join(os.Getenv(fakeCodexFolderVariable), file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		panic(err)
	}
}

func fakeCodexLines(t *testing.T, folder, file string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(folder, file))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func runFakeCodex() {
	var address string
	for i, argument := range os.Args {
		if argument == "--listen" {
			address = strings.TrimPrefix(os.Args[i+1], "ws://")
		}
	}
	appendFakeCodexLine("starts", fmt.Sprintf("%d %s", os.Getpid(), address))
	starts, err := os.ReadFile(filepath.Join(os.Getenv(fakeCodexFolderVariable), "starts"))
	if err != nil {
		panic(err)
	}
	start := strings.Count(string(starts), "\n")
	failingStarts, _ := strconv.Atoi(os.Getenv(fakeCodexFailingStartsVariable))
	failure := ""
	if start <= failingStarts {
		failure = os.Getenv(fakeCodexFailureVariable)
	}
	switch failure {
	case "exit":
		os.Exit(3)
	case "never listen":
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	if delay, err := time.ParseDuration(os.Getenv(fakeCodexListenDelayVariable)); err == nil {
		time.Sleep(delay)
	}

	refusals := 0
	panic(http.ListenAndServe(address, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer connection.Close()
		for {
			var request RPCRequest
			if err := connection.ReadJSON(&request); err != nil {
				return
			}
			line, _ := json.Marshal(fakeCodexRequest{Start: start, Method: request.Method, Params: request.Params})
			appendFakeCodexLine("requests", string(line))
			if request.ID == 0 {
				continue
			}
			answer := RPCResponse{JSONRPC: "2.0", ID: request.ID, Result: json.RawMessage(`{}`)}
			switch request.Method {
			case "hooks/list":
				hooks := HooksListResult{}
				hooks.Data = append(hooks.Data, struct {
					Cwd    string         `json:"cwd"`
					Hooks  []HookMetadata `json:"hooks"`
					Errors []struct {
						Message string `json:"message"`
						Path    string `json:"path"`
					} `json:"errors"`
					Warnings []string `json:"warnings"`
				}{Hooks: []HookMetadata{{
					Key: "gate", Source: hookSourceSessionFlags, EventName: "preToolUse",
					Command: "curl " + permissionGateHookCommandMarker, Enabled: true, TrustStatus: "trusted",
				}}})
				answer.Result, _ = json.Marshal(hooks)
			case "thread/start", "thread/resume":
				if failure == "crash on thread" {
					os.Exit(4)
				}
				if failure == "refuse thread" && refusals == 0 {
					refusals++
					answer.Result = nil
					answer.Error = &RPCError{Code: -32600, Message: "the fake refuses the first thread"}
					break
				}
				answer.Result = json.RawMessage(`{"model":"fake-model","thread":{"id":"thread-opened"}}`)
			case "turn/start":
				answer.Result = json.RawMessage(`{"turn":{"id":"turn-1"}}`)
			}
			if err := connection.WriteJSON(answer); err != nil {
				return
			}
			if request.Method == "turn/start" {
				completed := RPCRequest{JSONRPC: "2.0", Method: "turn/completed", Params: json.RawMessage(`{"threadId":"thread-opened","turn":{"id":"turn-1","status":"completed"}}`)}
				if err := connection.WriteJSON(completed); err != nil {
					return
				}
			}
		}
	})))
}
