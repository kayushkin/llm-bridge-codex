package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
	"github.com/kayushkin/llm-bridge/ndjson"
)

// emitEvent writes a canonical msg.Event as NDJSON to stdout.
// This is the sole output channel — llm-bridge reads these events.
func emitEvent(mu *sync.Mutex, enc *json.Encoder, event msg.Event) {
	mu.Lock()
	defer mu.Unlock()
	if err := enc.Encode(event); err != nil {
		log.Printf("[emit] encode error: %v", err)
	}
}

// execCodexPTY replaces this process with the upstream `codex` CLI so the
// inherited pseudoterminal is wired straight through to its native TUI. The
// caller (llm-bridge-server.StartProcessPTY) already set the harness's auth
// path env (and inherited cwd); pty mode bypasses the AppServer/WebSocket
// path entirely so the user gets the unmodified `codex` experience.
func execCodexPTY() {
	cfg := loadConfig()
	bin, err := exec.LookPath(cfg.CodexPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "llm-bridge-codex pty: codex binary not found at %q: %v\n", cfg.CodexPath, err)
		os.Exit(127)
	}
	args := append([]string{bin}, ptyArguments(os.Getenv("LLMBRIDGE_PTY_MODEL"), os.Getenv("LLMBRIDGE_PTY_RESUME_ID"))...)
	if err := syscall.Exec(bin, args, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "llm-bridge-codex pty: exec %s: %v\n", bin, err)
		os.Exit(127)
	}
}

// ptyArguments are codex's arguments in pty mode: --no-daemon, the session's
// model, and `resume <thread id>` when the bridge session already has a
// conversation. Without the last two codex opened a blank conversation on its
// default model, so switching a session from the dash to the pty lost its
// history.
//
// --no-daemon keeps the thread inside this process. By default codex 0.163's
// screen hands the thread to a shared background app-server that outlives the
// screen and keeps the thread's writer lock, so after the bridge stopped the
// pty to switch back to events mode, the events-mode wrapper's own app-server
// was refused: "thread … already has an active writer".
func ptyArguments(model, resumeThreadID string) []string {
	args := []string{"--no-daemon"}
	if model != "" {
		args = append(args, "--model", model)
	}
	if resumeThreadID != "" {
		args = append(args, "resume", resumeThreadID)
	}
	return args
}

func main() {
	// PTY mode hand-off. llm-bridge-server's StartProcessPTY launches us
	// inside a pseudoterminal with LLMBRIDGE_PTY_MODE=1; the contract is
	// that we exec into the upstream `codex` CLI so the pty fd connects
	// directly to its TUI. There's no AppServer connection here; the events
	// the dash shows come from the -pty-sidecar process the server starts
	// beside this one, which follows codex's rollout file.
	if os.Getenv("LLMBRIDGE_PTY_MODE") == "1" {
		execCodexPTY()
		return
	}

	// -oneshot: one stateless, schema-forced model call on the Codex login.
	// See oneshot.go.
	if len(os.Args) > 1 && os.Args[1] == "-oneshot" {
		os.Exit(runOneShot())
	}

	// -generate-image: make images on the Codex login. See generate_image.go.
	if len(os.Args) > 1 && os.Args[1] == "-generate-image" {
		os.Exit(runGenerateImage())
	}

	// -models: the models codex offers here and their efforts. See models.go.
	if len(os.Args) > 1 && os.Args[1] == "-models" {
		os.Exit(runModels(os.Stdout, os.Stderr))
	}

	if len(os.Args) > 1 && os.Args[1] == "-discover" {
		sessions, err := discoverSessions()
		if err != nil {
			fmt.Fprintf(os.Stderr, "discover: %v\n", err)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(sessions)
		os.Exit(0)
	}

	// The local durable history contains every raw rollout record. Keep its
	// lossless import contract while using upstream's live PTY reader below.
	if len(os.Args) > 1 && os.Args[1] == "-history-revision" {
		if err := runHistoryRevision(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "history-revision: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "-import-history" {
		if err := runHistoryImport(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "import-history: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "-changed-since" {
		os.Exit(runChangedSince(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "-pty-sidecar" {
		os.Exit(runPTYSidecar())
	}

	// All log output goes to stderr — stdout is reserved for NDJSON events.
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[llm-bridge-codex] ")

	cfg := loadConfig()

	log.Printf("starting: codex=%s port=%d workdir=%s model=%s approval=%s sandbox=%s effort=%s",
		cfg.CodexPath, cfg.CodexWSPort, cfg.CodexWorkdir, cfg.CodexModel, cfg.ApprovalMode, cfg.SandboxPolicy, cfg.Effort)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var emitMu sync.Mutex
	enc := json.NewEncoder(os.Stdout)

	emit := func(event msg.Event) {
		emitEvent(&emitMu, enc, event)
	}

	bridge := NewBridge(cfg, emit)

	// Handle SIGINT: interrupt current turn. Resulting state is
	// derived centrally — bridge-server tracks pause/abort calls
	// and flips SessionState accordingly.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		for sig := range sigCh {
			log.Printf("received %s", sig)
			if sig == syscall.SIGINT {
				if err := bridge.HandleInterrupt(ctx); err != nil {
					log.Printf("interrupt: %v", err)
				}
				continue
			}
			// SIGTERM: clean shutdown.
			cancel()
		}
	}()

	// Blocking stdin read loop — process one JSON-RPC request at a time.
	// ndjson.ReadLine carries no practical line cap and reports an oversized
	// line as its own error, so a single >1MB request (a pasted image, a large
	// tool result) no longer looks like a closed stdin and kills the session.
	reader := bufio.NewReader(os.Stdin)

	for {
		line, readErr := ndjson.ReadLine(reader, ndjson.MaxLineBytes)
		if errors.Is(readErr, ndjson.ErrLineTooLong) {
			log.Printf("dropping request line above %d bytes; session continues", ndjson.MaxLineBytes)
			continue
		}
		if len(line) == 0 {
			if readErr != nil {
				break // io.EOF or a read error with no trailing data
			}
			continue // blank line between requests
		}

		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params,omitempty"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			log.Printf("parse request: %v", err)
			continue
		}

		switch req.Method {
		case "start":
			var params StartParams
			if err := json.Unmarshal(req.Params, &params); err != nil {
				log.Printf("parse start params: %v", err)
				emitError(emit, "", "", "INVALID_PARAMS", err.Error())
				continue
			}

			// Prefer the new BridgeSessionID; fall back to legacy SessionID
			// for older bridge-server binaries.
			bsid := params.BridgeSessionID
			if bsid == "" {
				bsid = params.SessionID
			}
			if err := bridge.Init(ctx, bsid, params.ClientID, emit); err != nil {
				log.Printf("init: %v", err)
				emitError(emit, bsid, params.ClientID, "INIT_FAILED", err.Error())
				continue
			}

			if params.Resume {
				if err := bridge.HandleResumeThread(ctx, params); err != nil {
					log.Printf("resume: %v", err)
					emitError(emit, bridge.currentSessionID(), bridge.clientID, "RESUME_FAILED", err.Error())
				}
			} else {
				if err := bridge.HandleStart(ctx, params); err != nil {
					log.Printf("start: %v", err)
					emitError(emit, bridge.currentSessionID(), bridge.clientID, "START_FAILED", err.Error())
				}
			}

		case "message":
			var params MessageParams
			if err := json.Unmarshal(req.Params, &params); err != nil {
				log.Printf("parse message params: %v", err)
				emitError(emit, bridge.currentSessionID(), bridge.clientID, "INVALID_PARAMS", err.Error())
				continue
			}

			if err := bridge.HandleMessage(ctx, params.Content); err != nil {
				log.Printf("message: %v", err)
				emitError(emit, bridge.currentSessionID(), bridge.clientID, "MESSAGE_FAILED", err.Error())
			}

		case "compact":
			if err := bridge.HandleCompact(ctx); err != nil {
				log.Printf("compact: %v", err)
				emitError(emit, bridge.currentSessionID(), bridge.clientID, "COMPACT_FAILED", err.Error())
			}

		case "resume":
			if err := bridge.HandleResume(ctx); err != nil {
				log.Printf("resume: %v", err)
				emitError(emit, bridge.currentSessionID(), bridge.clientID, "RESUME_FAILED", err.Error())
			}

		case "set_model":
			var params SetModelParams
			if err := json.Unmarshal(req.Params, &params); err != nil {
				log.Printf("parse set_model params: %v", err)
				emitError(emit, bridge.currentSessionID(), bridge.clientID, "INVALID_PARAMS", err.Error())
				continue
			}
			bridge.HandleSetModel(params.Model)

		case "set_permission_mode":
			var params SetPermissionModeParams
			if err := json.Unmarshal(req.Params, &params); err != nil {
				log.Printf("parse set_permission_mode params: %v", err)
				emitError(emit, bridge.currentSessionID(), bridge.clientID, "INVALID_PARAMS", err.Error())
				continue
			}
			bridge.HandleSetPermissionMode(params.Mode)

		case "control":
			var params ControlParams
			if err := json.Unmarshal(req.Params, &params); err != nil {
				log.Printf("parse control params: %v", err)
				emitError(emit, bridge.currentSessionID(), bridge.clientID, "INVALID_PARAMS", err.Error())
				continue
			}
			if err := bridge.HandleControl(ctx, params); err != nil {
				log.Printf("control: %v", err)
				emitError(emit, bridge.currentSessionID(), bridge.clientID, "CONTROL_FAILED", err.Error())
			}

		default:
			// Handle config:<json> method (sent by llm-bridge-server for mid-session config).
			if strings.HasPrefix(req.Method, "config:") {
				configJSON := req.Method[len("config:"):]
				bridge.HandleConfig(configJSON)
			} else {
				log.Printf("unknown method: %s", req.Method)
			}
		}

		if readErr != nil {
			// A final unterminated line (a peer that died mid-write) is
			// processed above, then we stop. Only io.EOF is quiet; any
			// other reader error is worth logging.
			if !errors.Is(readErr, io.EOF) {
				log.Printf("stdin read error: %v", readErr)
			}
			break
		}
	}

	// stdin closed — llm-bridge killed us or crashed. Clean up.
	log.Printf("stdin closed, shutting down")
	bridge.Shutdown()
}

func emitError(emit func(msg.Event), sessionID, clientID, code, message string) {
	now := time.Now()
	// On init-failed paths sessionID may be the bridge id we received in
	// StartParams; mirror it onto both fields so bridge-server can route.
	emit(msg.Event{
		Type:             msg.EventError,
		Harness:          harness,
		BridgeSessionID:  sessionID,
		HarnessSessionID: sessionID,
		ClientRequestID:  clientID,
		Timestamp:        now,
		Error:            &msg.ErrorEvent{Code: code, Message: message},
	})
	// SessionError is derived centrally by llm-bridge-server from EventError.
}
