package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// appServerStartTimeout is how long a codex app-server that is still running may
// take to answer. One that ends fails its start at once, so only a slow start
// waits. Codex opens its databases before it listens: on a busy spinning disk
// that took 21 seconds on 2027-01-01 and 119 on 2026-12-28, where the median of
// 46 starts was 1.2. The limit was 15 seconds until then, and failed both.
const appServerStartTimeout = 5 * time.Minute

// appServerHandshakeTimeout is how long one connection may take to answer
// initialize before the start tries another.
const appServerHandshakeTimeout = 30 * time.Second

// AppServer manages the codex app-server process and WebSocket connection.
type AppServer struct {
	mu sync.Mutex

	process *appServerProcess
	client  *WSClient

	codexPath string
	// configuredPort is the port every start listens on, or 0 for a free one
	// picked at each start. port is the one the running app-server has.
	configuredPort int
	port           int
	workdir        string
	startTimeout   time.Duration

	// extraArgs is appended to the `codex app-server` command line at
	// Start. Used for per-session `-c key=value` config overrides
	// (e.g. sandbox_workspace_write.network_access=false). Set via
	// SetExtraArgs before Start; ignored on attach to an already-running
	// instance.
	extraArgs []string

	// activityClock is handed to every client connect makes; see
	// SetActivityClock.
	activityClock *appServerActivityClock

	notifHandlers map[string]NotificationHandler
	reqHandlers   map[string]RequestHandler
}

func NewAppServer(codexPath string, port int, workdir string) *AppServer {
	return &AppServer{
		codexPath:      codexPath,
		configuredPort: port,
		workdir:        workdir,
		startTimeout:   appServerStartTimeout,
		notifHandlers:  make(map[string]NotificationHandler),
		reqHandlers:    make(map[string]RequestHandler),
	}
}

func (a *AppServer) OnNotification(method string, h NotificationHandler) {
	a.notifHandlers[method] = h
}

// SetActivityClock sets the clock that hears about everything the app-server
// sends. Call before Start.
func (a *AppServer) SetActivityClock(clock *appServerActivityClock) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.activityClock = clock
}

// SetExtraArgs replaces the per-session extra args appended to
// `codex app-server` at Start. Call before Start; subsequent calls
// after Start has connected are no-ops at the process level (we don't
// respawn). Pass nil to clear.
func (a *AppServer) SetExtraArgs(args []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.extraArgs = args
}

func (a *AppServer) OnRequest(method string, h RequestHandler) {
	a.reqHandlers[method] = h
}

// Client returns a function that yields the current WebSocket client.
// This matches the Codex constructor pattern.
func (a *AppServer) Client() func() *WSClient {
	return func() *WSClient {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.client
	}
}

// Start spawns the app-server and connects via WebSocket. It waits as long as
// the process runs, up to startTimeout, and fails at once when it ends. A
// failed start leaves no process behind, so Start can be called again.
//
// Always spawns fresh — the prior "attach to existing instance on the same
// port" optimization was actively harmful once per-session `-c hooks=…`
// args landed: a new session would attach to a stale app-server that was
// spawned with a different session's hook URL, so the prehook never
// reached the right bridge_id and parked under the wrong session.
//
// With no configured port the bridge picks an ephemeral one (so concurrent
// codex sessions on the same host don't collide on a hardcoded port).
func (a *AppServer) Start(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.port = a.configuredPort
	if a.port == 0 {
		port, err := pickFreePort()
		if err != nil {
			return fmt.Errorf("pick free port: %w", err)
		}
		a.port = port
	}

	// Spawn the process.
	listenAddr := fmt.Sprintf("ws://127.0.0.1:%d", a.port)
	args := []string{"app-server", "--listen", listenAddr}
	args = append(args, a.extraArgs...)
	cmd := exec.Command(a.codexPath, args...)
	cmd.Dir = a.workdir
	cmd.Stdout = os.Stderr // Bridge stdout is reserved for NDJSON events
	cmd.Stderr = os.Stderr

	process, err := startAppServerProcess(cmd)
	if err != nil {
		return fmt.Errorf("spawn codex app-server: %w", err)
	}
	log.Printf("[appserver] spawned pid=%d on %s", process.process.Pid, listenAddr)

	spawnedAt := time.Now()
	if err := a.connectWhenReady(ctx, process); err != nil {
		process.stop(appServerStopGrace)
		return err
	}
	a.process = process
	log.Printf("[appserver] connected %s after startup", time.Since(spawnedAt).Round(100*time.Millisecond))
	return nil
}

// connectWhenReady tries to connect until process answers, process ends, or
// startTimeout passes.
func (a *AppServer) connectWhenReady(ctx context.Context, process *appServerProcess) error {
	startContext, cancel := context.WithTimeout(ctx, a.startTimeout)
	defer cancel()

	lastConnectError := errors.New("no connection tried yet")
	backoff := 100 * time.Millisecond
	for {
		select {
		case <-process.exited:
			return fmt.Errorf("codex app-server ended before it was ready: %s", process.exitDescription)
		case <-startContext.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("codex app-server is running but was not ready within %s: %w", a.startTimeout, lastConnectError)
		case <-time.After(backoff):
		}

		err := a.connect(startContext)
		if err == nil {
			return nil
		}
		lastConnectError = err

		if backoff < 2*time.Second {
			backoff *= 2
		}
	}
}

// Connected reports whether the app-server runs and its connection is open.
func (a *AppServer) Connected() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.process == nil || a.client == nil || a.process.hasExited() {
		return false
	}
	select {
	case <-a.client.Done():
		return false
	default:
		return true
	}
}

// Kill closes the connection and stops the app-server process.
func (a *AppServer) Kill() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.client != nil {
		a.client.Close()
		a.client = nil
	}
	if a.process != nil {
		a.process.stop(appServerStopGrace)
		a.process = nil
	}
}

func (a *AppServer) connect(ctx context.Context) error {
	u := url.URL{Scheme: "ws", Host: fmt.Sprintf("127.0.0.1:%d", a.port)}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, u.String(), nil)
	if err != nil {
		return err
	}

	client := NewWSClient(conn)
	client.activityClock = a.activityClock

	for method, h := range a.notifHandlers {
		client.OnNotification(method, h)
	}
	for method, h := range a.reqHandlers {
		client.OnRequest(method, h)
	}

	go client.ReadPump()

	// Two-step handshake: initialize + initialized.
	ctx, cancel := context.WithTimeout(ctx, appServerHandshakeTimeout)
	defer cancel()

	initParams := map[string]any{
		"clientInfo": map[string]any{
			"name":    "llm-bridge-codex",
			"version": "0.1.0",
		},
		"capabilities": map[string]any{
			"experimentalApi": true,
		},
	}
	if _, err := client.Call(ctx, "initialize", initParams); err != nil {
		client.Close()
		return fmt.Errorf("initialize handshake: %w", err)
	}
	if err := client.Notify("initialized", nil); err != nil {
		client.Close()
		return fmt.Errorf("initialized notification: %w", err)
	}

	a.client = client
	return nil
}

// pickFreePort opens a kernel-assigned TCP port on 127.0.0.1, captures
// the port number, then closes the listener so codex can bind it.
//
// There's a small race window between close and codex bind where another
// process could grab the port. In practice the kernel doesn't reassign
// recently-released ports immediately, and a failure here surfaces as a
// codex spawn error visible in logs (not silently wrong behavior). If
// it becomes a problem we can retry the pick a few times.
func pickFreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
