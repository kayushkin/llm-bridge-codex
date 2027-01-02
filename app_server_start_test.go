package main

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

var contextForHeldAppServer = context.Background()

// useFakeCodex makes the test binary answer as codex, and returns the folder it
// records its starts and requests in.
func useFakeCodex(t *testing.T, failingStarts int, failure string) string {
	t.Helper()
	folder := t.TempDir()
	t.Setenv(fakeCodexFolderVariable, folder)
	t.Setenv(fakeCodexFailingStartsVariable, strconv.Itoa(failingStarts))
	t.Setenv(fakeCodexFailureVariable, failure)
	return folder
}

func fakeCodexStarts(t *testing.T, folder string) (pids []int, addresses []string) {
	t.Helper()
	for _, line := range fakeCodexLines(t, folder, "starts") {
		pid, address, _ := strings.Cut(line, " ")
		number, err := strconv.Atoi(pid)
		if err != nil {
			t.Fatal(err)
		}
		pids, addresses = append(pids, number), append(addresses, address)
	}
	return pids, addresses
}

func waitForProcessToEnd(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if processHasEnded(pid) {
			return
		}
	}
	t.Fatalf("app-server pid %d is still running", pid)
}

// processHasEnded counts a process nobody has reaped yet as ended.
func processHasEnded(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	status, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	return err == nil && strings.Contains(string(status), ") Z ")
}

// The two slow starts measured on a busy disk took 21 and 119 seconds.
func TestTheStartLimitCoversTheSlowestStartMeasured(t *testing.T) {
	if limit := NewAppServer("codex", 0, "").startTimeout; limit < 2*119*time.Second {
		t.Fatalf("start limit %s, want at least twice the 119 seconds measured", limit)
	}
}

func TestStartWaitsForASlowAppServer(t *testing.T) {
	useFakeCodex(t, 0, "")
	t.Setenv(fakeCodexListenDelayVariable, "1s")
	server := NewAppServer(os.Args[0], 0, "")
	t.Cleanup(server.Kill)
	if err := server.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !server.Connected() {
		t.Fatal("started, and not connected")
	}
}

func TestStartFailsAtOnceWhenTheAppServerEnds(t *testing.T) {
	useFakeCodex(t, 1, "exit")
	server := NewAppServer(os.Args[0], 0, "")
	startedAt := time.Now()
	err := server.Start(t.Context())
	if err == nil || !strings.Contains(err.Error(), "ended before it was ready: exit status 3") {
		t.Fatalf("err = %v, want one saying how the app-server ended", err)
	}
	if took := time.Since(startedAt); took > 5*time.Second {
		t.Fatalf("took %s to notice that the app-server had ended", took)
	}
}

func TestAStartThatTimesOutStopsItsProcessAndTheNextTakesANewPort(t *testing.T) {
	folder := useFakeCodex(t, 1, "never listen")
	server := NewAppServer(os.Args[0], 0, "")
	t.Cleanup(server.Kill)
	server.startTimeout = 500 * time.Millisecond
	if err := server.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "not ready within 500ms") {
		t.Fatalf("err = %v, want one naming the limit", err)
	}
	pids, _ := fakeCodexStarts(t, folder)
	waitForProcessToEnd(t, pids[0])
	if server.Connected() {
		t.Fatal("connected after a failed start")
	}

	server.startTimeout = 10 * time.Second
	if err := server.Start(t.Context()); err != nil {
		t.Fatalf("second start: %v", err)
	}
	if _, addresses := fakeCodexStarts(t, folder); len(addresses) != 2 || addresses[0] == addresses[1] {
		t.Fatalf("addresses %v, want two different ones", addresses)
	}
}

func TestAStartEndsWhenItsContextDoes(t *testing.T) {
	folder := useFakeCodex(t, 1, "never listen")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := NewAppServer(os.Args[0], 0, "").Start(ctx); err != context.DeadlineExceeded {
		t.Fatalf("err = %v, want the context's own", err)
	}
	pids, _ := fakeCodexStarts(t, folder)
	waitForProcessToEnd(t, pids[0])
}

// fakeCodexBridge is an initialized session whose codex is the fake.
func fakeCodexBridge(t *testing.T) *Bridge {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	bridge := NewBridge(Config{CodexPath: os.Args[0], PermissionGateURL: "http://127.0.0.1:0/gate"}, nil)
	if err := bridge.Init(t.Context(), "br_test", "client", func(msg.Event) {}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bridge.Shutdown)
	return bridge
}

func fakeCodexRequests(t *testing.T, folder, method string) []fakeCodexRequest {
	t.Helper()
	var requests []fakeCodexRequest
	for _, line := range fakeCodexLines(t, folder, "requests") {
		var request fakeCodexRequest
		if err := json.Unmarshal([]byte(line), &request); err != nil {
			t.Fatal(err)
		}
		if request.Method == method {
			requests = append(requests, request)
		}
	}
	return requests
}

// A session whose start or resume failed opens its conversation with the next
// message and runs that message, whichever step failed.
func TestAMessageAfterAFailedOpenTriesAgainAndRuns(t *testing.T) {
	for _, failure := range []string{"exit", "refuse thread", "crash on thread"} {
		for _, resume := range []bool{false, true} {
			name := failure + " on start"
			method := "thread/start"
			if resume {
				name = failure + " on resume"
				method = "thread/resume"
			}
			t.Run(name, func(t *testing.T) {
				folder := useFakeCodex(t, 1, failure)
				bridge := fakeCodexBridge(t)
				open := bridge.HandleStart
				if resume {
					open = bridge.HandleResumeThread
				}
				if err := open(t.Context(), StartParams{HarnessSessionID: "thread-before"}); err == nil {
					t.Fatal("the first open worked; the fake should have failed it")
				}
				if err := bridge.HandleMessage(t.Context(), "push the tree"); err != nil {
					t.Fatalf("message after the failed open: %v", err)
				}
				if bridge.threadID != "thread-opened" {
					t.Fatalf("thread = %q", bridge.threadID)
				}
				opened := fakeCodexRequests(t, folder, method)
				if len(opened) == 0 || (resume && !strings.Contains(string(opened[len(opened)-1].Params), "thread-before")) {
					t.Fatalf("%s requests: %+v", method, opened)
				}
				turns := fakeCodexRequests(t, folder, "turn/start")
				if len(turns) != 1 || !strings.Contains(string(turns[0].Params), "push the tree") {
					t.Fatalf("turns: %+v, want the one message", turns)
				}
			})
		}
	}
}

// What the person changed after the failure holds: the try again does not put
// back what the start request said.
func TestTryingAgainKeepsSettingsChangedSinceTheFailure(t *testing.T) {
	folder := useFakeCodex(t, 1, "exit")
	bridge := fakeCodexBridge(t)
	if err := bridge.HandleResumeThread(t.Context(), StartParams{HarnessSessionID: "thread-before", Model: "first-model", ApprovalMode: msg.PermissionModeBypass}); err == nil {
		t.Fatal("the first open worked; the fake should have failed it")
	}
	bridge.HandleSetPermissionMode(msg.PermissionModeAsk)
	bridge.HandleConfig(`{"model":"second-model"}`)
	if err := bridge.HandleMessage(t.Context(), "hello"); err != nil {
		t.Fatal(err)
	}
	turns := fakeCodexRequests(t, folder, "turn/start")
	if len(turns) != 1 {
		t.Fatalf("turns: %+v", turns)
	}
	var turn TurnStartParams
	if err := json.Unmarshal(turns[0].Params, &turn); err != nil {
		t.Fatal(err)
	}
	if turn.Model != "second-model" || turn.ApprovalPolicy != "on-request" {
		t.Fatalf("turn ran on model %q with approval %q, want the later settings", turn.Model, turn.ApprovalPolicy)
	}
}

// When it fails again, the message says why and that it did not run.
func TestAMessageSaysWhyTheConversationStillCannotOpen(t *testing.T) {
	useFakeCodex(t, 2, "exit")
	bridge := fakeCodexBridge(t)
	if err := bridge.HandleResumeThread(t.Context(), StartParams{HarnessSessionID: "thread-before"}); err == nil {
		t.Fatal("the first open worked; the fake should have failed it")
	}
	err := bridge.HandleMessage(t.Context(), "hello")
	if err == nil || !strings.Contains(err.Error(), "did not run") || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("err = %v, want one naming the failure", err)
	}
	if err := bridge.HandleMessage(t.Context(), "hello again"); err != nil {
		t.Fatalf("the third try: %v", err)
	}
}

// A message before any start request has nothing to open.
func TestAMessageWithNoStartRequestHasNoThread(t *testing.T) {
	err := (&Bridge{}).HandleMessage(t.Context(), "hello")
	if err == nil || err.Error() != "no active thread" {
		t.Fatalf("err = %v, want \"no active thread\"", err)
	}
}

func TestShutdownStopsTheAppServer(t *testing.T) {
	folder := useFakeCodex(t, 0, "")
	bridge := fakeCodexBridge(t)
	if err := bridge.HandleStart(t.Context(), StartParams{}); err != nil {
		t.Fatal(err)
	}
	bridge.Shutdown()
	pids, _ := fakeCodexStarts(t, folder)
	if !processHasEnded(pids[0]) {
		t.Fatalf("app-server pid %d outlived the shutdown", pids[0])
	}
}
