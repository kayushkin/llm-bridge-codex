# llm-bridge-codex

Harness bridge for [Codex](https://github.com/openai/codex), translating between the llm-bridge subprocess protocol (NDJSON JSON-RPC on stdin/stdout) and Codex's `app-server` WebSocket JSON-RPC API.

## Architecture

Codex ships an in-process JSON-RPC server (`codex app-server --listen ws://…`). This bridge spawns one per session, connects via WebSocket, performs the standard `initialize` / `initialized` handshake, then translates between Codex's notification / request stream and the canonical `msg.Event` shape.

```
llm-bridge (stdin JSON-RPC)
    ↓
llm-bridge-codex
    ├── exec codex app-server --listen ws://127.0.0.1:$CODEX_WS_PORT
    └── WebSocket JSON-RPC (gorilla/websocket)
          • thread/start, thread/resume, thread/fork, thread/compact/start
          • turn/start, turn/interrupt
          • account/login/start, account/read
          • subscribe to item/* notifications, auto-approve all approval requests
    ↓
stdout NDJSON (canonical msg.Event)
```

Multi-turn continuity is delegated to the Codex thread (`b.threadID` retained across turns). Authentication is bootstrapped by reading `~/.codex/auth.json` (`chatgpt` mode) on `start` and forwarding the access token via `account/login/start`; if no auth file is present the bridge continues anyway and Codex falls back to its own ambient credentials.

### Starting and ending the app-server

A start waits as long as the app-server process runs, up to five minutes, and fails at once when the process ends (`appServerStartTimeout` in `appserver.go` says what was measured). When a start, resume or fork fails, the next `message`, `resume` or `compact` tries to open the conversation again, with the settings as they are by then. The prompt that failed is not run again.

The app-server does not outlive the bridge. A bridge that shuts down stops it, and on Linux the kernel kills it when the bridge is killed (`end_with_this_process_linux.go`). macOS has no such setting, so there it outlives a killed bridge.

## Build

This module uses a local `replace` directive for `github.com/kayushkin/llm-bridge`, so both repos must be checked out side-by-side:

```
repos/
├── llm-bridge/
└── llm-bridge-codex/
```

Then:

```bash
go build -o llm-bridge-codex .
```

> **Pre-publish note:** the `replace github.com/kayushkin/llm-bridge => ../llm-bridge` line in `go.mod` must be removed (or moved to a `go.work` file) before tagging a release, otherwise downstream `go get github.com/kayushkin/llm-bridge-codex@v…` will fail.

## Prerequisites

The `codex` CLI must be on `PATH` (or set `CODEX_PATH` to its absolute location). Install via:

```bash
npm install -g @openai/codex
# or follow the platform-specific install documented at https://github.com/openai/codex
```

Tested with `codex-cli 0.120.0`.

## Usage

```bash
# Normal mode — reads JSON-RPC requests from stdin, emits NDJSON events to stdout.
./llm-bridge-codex

# Discover stored sessions on disk.
./llm-bridge-codex -discover

# What codex offers to run on, as a msg.HarnessModelList: each model, the
# efforts it takes, lowest first, whether it has persistent mode, and its
# service tiers (speeds beside standard).
./llm-bridge-codex -models

# Make images on the Codex login: a msg.ImageGenerationRequest on stdin,
# a msg.ImageGenerationResponse (the saved PNG paths) on stdout.
echo '{"prompt":"a red crab on cream paper"}' | ./llm-bridge-codex -generate-image
```

`-generate-image` leaves on only Codex's image tool and the code mode it is reached through, passes each reference image with `-i`, and finds the images Codex saved under `$CODEX_HOME/generated_images/<thread id>/`. `generate_image.go` records what was measured.

Send a JSON-RPC request to start a session and run the first turn:

```json
{"method":"start","params":{"session_id":"sess-1","model":"gpt-5","prompt":"Refactor foo.go to extract helper.","work_dir":"/path/to/repo"}}
```

Subsequent turns:

```json
{"method":"message","params":{"content":"Now add a unit test."}}
```

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `CODEX_PATH` | `codex` | Path to the codex binary. |
| `CODEX_WS_PORT` | `19836` | WebSocket port for the codex `app-server`. |
| `CODEX_MODEL` | — | Default model when `start.model` is not set. |
| `CODEX_WORKDIR` | current dir | Working directory passed to `thread/start.cwd`. |
| `CODEX_APPROVAL_MODE` | `never` | Codex approval policy. Accepted: `never`, `on-request`, `granular`, `untrusted`. |
| `CODEX_SANDBOX` | `workspace-write` | Codex sandbox mode. Accepted: `read-only`, `workspace-write`, `danger-full-access`. |
| `CODEX_EFFORT` | — | Codex reasoning effort, forwarded as `turn/start.effort`. |
| `CODEX_TURN_IDLE_TIMEOUT_SEC` | `1200` | Interrupt a turn after this many seconds of silence. Pending approval requests suspend the timer. For a `clock.sleep` call, silence counts from the requested wake time or from an earlier completion. A missing wake-up cannot suspend the timer forever. `0` turns this off; a negative or unparseable value stops the bridge at startup. |

All env defaults can be overridden per-session via `start` params (`model`, `work_dir`, `permission_mode`, `sandbox`, `effort`). Setting `auto_approve=true` on `start` forces `approval=never` + `sandbox=workspace-write` regardless of env values.

## Authentication

On `start`, the bridge reads `~/.codex/auth.json`. If it exists and `auth_mode == "chatgpt"`, the access token is forwarded to codex via `account/login/start` and an `account/read` round-trip confirms the session (logged to stderr as `[bridge] authenticated: plan=… auth=… email=…`). If the auth file is missing or malformed, the bridge logs the failure and continues — codex then falls back to whatever credentials are configured server-side.

Credentials are intentionally **not** routed through `aiauth` for this harness — codex manages its own auth surface and bypassing it would lose ChatGPT-Plus session features. A future iteration may unify this; for now the harness is the only one in the ecosystem that reads `~/.codex/auth.json` directly.

## JSON-RPC Methods

| Method | Description |
|--------|-------------|
| `start` | Initialize bridge, spawn / connect to codex `app-server`, optionally fork from a parent thread (`fork=<threadID>`) or resume one (`resume=true`), then run the first turn if `prompt` is set. |
| `message` | Run a follow-up turn on the existing thread with the supplied `content`, opening the thread first when `start` failed to. |
| `compact` | Trigger `thread/compact/start` for context compaction. |
| `resume` | Send a "Continue where you left off." turn on the existing thread. |
| `set_model` | Update the model used for subsequent turns (in-process; no codex call). |
| `set_permission_mode` | Update the approval policy used for subsequent turns. |
| `control` | Generic dispatch: `subtype` ∈ `set_model`, `set_permission_mode`, `interrupt`. |
| `config:<json>` | Mid-session config (e.g. `{"model":"…","effort":"…","persistent":true,"service_tier":"priority"}`). A running turn keeps the settings it began with. Codex-server-driven. |

### `start` parameters

Generic: `session_id`, `client_id`, `display_name`, `agent_id`, `prompt`, `resume`, `fork`, `work_dir`, `system_prompt`.

Codex-specific (all optional):

| Field | Notes |
|-------|-------|
| `model` | Forwarded as `thread/start.model` and `turn/start.model`. |
| `permission_mode` | Forwarded as `thread/start.approvalPolicy` / `turn/start.approvalPolicy`. |
| `sandbox` | Forwarded as `thread/start.sandbox` and converted to the tagged-enum form for `turn/start.sandboxPolicy`. |
| `effort` | Forwarded as `turn/start.effort`. |
| `persistent` | `true` runs every turn in persistent mode: `turn/start.effort` is `persistent`, and `effort` waits underneath until the mode goes off. |
| `service_tier` | Forwarded as `turn/start.serviceTier`: the id of one of the model's service tiers, such as `priority`. Left out or empty is standard speed and goes out as `default`: codex keeps a thread at the tier of its last turn when a turn names none. Codex takes a tier the model does not have without a word, so the server checks it against `-models`. Each `api_call` event names the tier it ran at. |
| `auto_approve` | Convenience boolean — sets `approval=never`, `sandbox=workspace-write`. |
| `disabled_tools` | Tool-store's codex tool names to turn off at app-server spawn. A codex feature name (`shell_tool`, `unified_exec`, `view_image`, `image_generation`, `multi_agent`, `browser_use`, `computer_use`, `apps`, `plugins`, `sleep_tool`, `code_mode_host`) becomes `--disable <feature>`; `web_search` becomes `-c web_search="disabled"`. Any other name fails the start with an error naming it. Read once, when the app-server spawns. |

## Canonical Events Emitted

`session_state`, `stream`, `thinking`, `tool_call`, `tool_result`, `result`, `error`, `system`, `plan`, `approval`.

Codex notification → canonical event mapping (selected highlights — see `translate.go` for the full set):

| Codex notification | Canonical event |
|--------------------|-----------------|
| `thread/started`, `turn/started` | `session_state(running)` |
| `turn/completed` | `result` (with aggregated text + `TokenUsage`) + `session_state(completed)` |
| `turn/failed` | `error(TURN_FAILED)` + `session_state(error)` |
| `item/agentMessage/delta` (final-answer phase) | `stream(DeltaText)` (also accumulated into the `result.text`) |
| `item/reasoning/textDelta` / `…/summaryTextDelta` | `thinking` |
| `item/started` / `item/completed` with `commandExecution` | `tool_call(command_execution)` / `tool_result` |
| `item/started` / `item/completed` with `fileChange` | `tool_call(file_change)` / `tool_result` |
| `item/started` / `item/completed` with `mcpToolCall` or `dynamicToolCall` | named `tool_call` / `tool_result` |
| `item/started` / `item/completed` with `collabAgentToolCall` | named `tool_call` / `tool_result` |
| `item/started` / `item/completed` with `webSearch`, `imageView`, `imageGeneration`, or `sleep` | typed `tool_call` / `tool_result` |
| `item/commandExecution/outputDelta`, `item/fileChange/outputDelta` | buffered as tool data; never emitted as assistant `stream` text |
| `thread/tokenUsage/updated` | (no event — buffered, reported on next `result`) |
| `*ApprovalRequest` (command, file change, permissions, applyPatch, exec) | posted to the session's permission gate; `approval(approve\|deny)`; codex gets `{"decision":"accept"\|"decline"}` (v1 exec and patch: `approved`/`denied`; permissions: the permissions granted) |

All outbound events carry the original Codex notification payload in the `Raw` field for downstream debugging.

## Permission gate

bridge-server passes a PreToolUse hook in `codex_hooks` that posts every tool call to `"$LLM_BRIDGE_PERMISSION_GATE_URL"`, and sets that variable on the spawn to the session's gate (`…/permission/codex-prehook/<session>`). The command is the same in every session, so codex needs to trust it once per machine. Codex runs only a hook it trusts, so after `app-server` starts and before the first thread, the wrapper asks `hooks/list`, trusts every hook whose source is `sessionFlags` (the ones it passed with `-c`) with one `config/batchWrite` to `hooks.state."<key>".trusted_hash` in the user's `config.toml`, as codex's own trust prompt does, and lists again. A session whose gate hook is missing, disabled or untrusted, or whose variable is empty, fails to start. Hooks from a repository or from the user's own config are never trusted, and `bypass_hook_trust` is not used. Approval requests go to the same address; there is no default server address.

## Session Discovery

`./llm-bridge-codex -discover` walks codex's rollout trees — `$CODEX_HOME/sessions/<year>/<month>/<day>/rollout-<timestamp>-<uuid>.jsonl` and `$CODEX_HOME/archived_sessions/`, with `CODEX_HOME` defaulting to `~/.codex` as codex itself does — and emits a JSON array of `msg.StoredSession` entries (id, prompt snippet, project cwd, turn count, timestamps, file path). `-changed-since <RFC 3339 time>` reads the same trees and emits only the sessions whose rollout was written after that time. The session id is taken from the in-file `session_meta` payload, falling back to the trailing UUID in the filename. Used by `llm-bridge-server` to populate the "discoverable sessions" list on the bridge UI.

**The prompt is what the person typed.** codex writes text of its own as role `user` messages — the environment, the AGENTS.md instructions it loaded, a turn-aborted marker — ahead of the request. The prompt and the turn count come from the `event_msg` entries of type `user_message`, which carry exactly what was typed; a rollout from a codex that writes none falls back to the role `user` response_items, skipping every one that `msg.IsCodexInjectedText` (llm-bridge) recognizes as codex's own. llm-bridge-server reads the same function to recognize a stored title that came from one.

## Interrupt and Shutdown

- `SIGINT` to the bridge → `turn/interrupt` with the thread ID and the turn ID returned by `turn/start`. An idle session sends no interrupt.
- `SIGTERM` to the bridge → graceful shutdown (close WebSocket, leave the codex `app-server` process running for the next session).
- stdin EOF → `turn/interrupt` on shutdown if a turn is active.

## Testing

```bash
go test ./...
go test -race ./...
go vet ./...
go build ./...
```

The translation tests cover current generic item lifecycle notifications, legacy-notification deduplication, tool classification, command-output isolation, and Codex message IDs. The harness can also be exercised end-to-end via the bridge-ui Conformance page (POST `http://localhost:8160/conformance/run`) and by spinning up a real session through `llm-bridge-server`.

## Known Gaps

- **`HandleResume` is best-effort**: if `threadID` is set, it sends "Continue where you left off." as a turn; it does not call `thread/resume`. The dedicated `HandleResumeThread` does call `thread/resume` but is only reachable via the `start.resume=true` path on a fresh process.
- **`set_model` / `set_permission_mode` / `effort` updates are in-process only**: they take effect on the next `turn/start`, but no notification is sent to codex itself.
- **Auth is chatgpt-only**: `initAuth` only forwards `auth_mode == "chatgpt"` tokens. API-key flows or other auth modes are ignored — codex falls back to ambient credentials.
- **Single thread per process**: `b.threadID` is a single field. Resetting per `start` works, but parallel threads on one bridge process do not.
- **`discover` shape is brittle**: see `discover.go` — assumes Codex's on-disk layout (`$CODEX_HOME/sessions/Y/M/D/rollout-…jsonl` and `$CODEX_HOME/archived_sessions/`). If Codex changes that, discovery silently returns nothing.

## Part of the llm-bridge ecosystem

- [llm-bridge](https://github.com/kayushkin/llm-bridge) — canonical message types (`msg/`) and bridge interfaces.
- [llm-bridge-server](https://github.com/kayushkin/llm-bridge-server) — central HTTP gateway and session server that launches harness binaries like this one.
- [llm-bridge-claudecode](https://github.com/kayushkin/llm-bridge-claudecode), [llm-bridge-openclaw](https://github.com/kayushkin/llm-bridge-openclaw), [llm-bridge-aider](https://github.com/kayushkin/llm-bridge-aider) — sibling harness bridges for other agents.

## License

Apache 2.0. See [LICENSE](./LICENSE).

### Import stored history

`llm-bridge-codex -import-history SESSION_ID [ROLLOUT_PATH]` emits canonical
bridge events as NDJSON without starting Codex or sending a model request.
Without an explicit path, the session must first be registered by `-discover`.
An unknown registered session is a reported no-op, matching the harness import
contract. An unreadable, malformed, or mismatched rollout fails with an error.

Each record is retained in `raw`, including metadata and unsupported record
kinds. User and assistant response items and tool calls/results supply the reading
view; mirrored event notifications remain in the raw
timeline. Original timestamps, turn IDs, and native message/tool IDs are retained.
Encrypted reasoning remains in the raw record and is not presented as readable
text. This command converts history; the bridge owns persistence and session
ownership. Discovery alone does not assign an owner to local sessions.

### Discovered session provenance

Discovery uses Codex `session_meta` provenance: explicit `thread_source: "user"`
is a chat (interactive), and a structured `source.subagent` is a subagent
(system type, Subagents folder). Subagents forward `parent_thread_id` through
`parent_harness_session_id` so the server resolves their manager relationship.
Existing conformance tags take precedence. Missing or unknown provenance stays
unclassified; long turns, prompts, and parent IDs alone do not imply autonomy.

## Subagents of a running session

Codex sends a subagent's notifications over its parent's connection, each
naming the subagent's thread. Each such thread gets a translator of its own
(`subagent_threads.go`), and its events carry `harness_parent_id`, the id of the
call that started the subagent or last sent it work, so llm-bridge-server files
them in the subagent's session. The end of a subagent is the parent's
`subAgentActivity` item, never the subagent's own `turn/completed`. Its model
calls are priced like the session's own and count toward the parent session's cost.

What the subagent was asked is not among them: Codex encrypts the message a
`spawn_agent` or `followup_task` call carries, on the wire and in its rollout
files (measured on codex-cli 0.180.0, 2026-12-26).
