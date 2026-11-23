# Codex CLI: protocol reference for an experimental agentd adapter

Research of 2026-11-23 for the owner decision of the same day (Codex, opencode and Hermes as EXPERIMENTAL adapters,
"working in theory only"). **Codex is not installed on this machine (`which codex` finds nothing, `~/.codex` does
not exist) and nothing here was run against a real Codex.** Every statement comes from the official documentation
or the official source code, read as a protocol reference only (no code copied).

Markers: **[D]** official docs, **[S]** official source code, **[I]** inferred from docs/source (not stated
outright), **[N]** not known. Nothing is **[V]** (verified by experiment).

## 0. Sources and versions

- Repository: **https://github.com/openai/codex** (Apache-2.0). Read at tag **`rust-v0.171.0`** (commit
  `ccf9be8cc458bd6b8336fe84d68d8893f2691a5e`, 2026-11-19), the latest stable release on 2026-11-23
  (`gh release list -R openai/codex`: `0.171.0 Latest`; `0.173.0-alpha.4` is a pre-release). The workspace
  `Cargo.toml` says `version = "0.0.0"`, so the tag is the only version anchor. Source references below are
  relative to `https://github.com/openai/codex/blob/rust-v0.171.0/codex-rs/` and written `path:line`.
- Docs (fetched 2026-11-23, they track the current release, which may be newer than 0.171.0):
  - App server: https://developers.openai.com/codex/app-server (markdown at `…/app-server.md`), cited as **[D-AS]**.
  - Non-interactive mode: https://developers.openai.com/codex/noninteractive, cited as **[D-NI]**.
  - CLI reference: https://developers.openai.com/codex/cli/reference, cited as **[D-CLI]**.
  - Daemon crate README: `app-server-daemon/README.md` (in the repo), cited as **[D-DMN]**.
- The protocol is versioned by the Codex binary: `codex app-server generate-json-schema --out DIR` /
  `generate-ts` emit the exact schema of the installed version **[D-AS "Message schema"]**. An adapter should
  record the version from `initialize` (§7.2) and treat unknown fields and methods as non-fatal.

## 1. Summary for agentd

Codex has **three surfaces** that matter, and the newest one changes the picture compared with Claude and pi:

1. **Rollout files** `~/.codex/sessions/YYYY/MM/DD/rollout-<ts>-<uuid>.jsonl`: an append-only JSONL log per thread
   (session). Good for Discover / Follow / History / Raw of any session, live or ended. They carry **no token
   deltas and no approval requests** (§3.4), so a follower sees whole messages and finished tool calls only.
2. **`codex app-server`**: JSON-RPC 2.0 (without the `"jsonrpc"` field) over stdio JSONL, WebSocket, or a Unix
   socket. Threads, turns, items, streamed deltas, server-to-client approval and question requests. This is the
   "hosted" path, equivalent to Claude's stream-json and pi's RPC mode, and richer than both.
3. **The shared app-server daemon** (Stable, **on by default** in 0.171.0 on Unix): a plain `codex` TUI does not
   run the agent in its own process; it auto-starts and connects to a background app-server at
   `~/.codex/app-server-control/app-server-control.sock` (§10). Any other client of that socket can
   `thread/resume` a thread the TUI has open and gets **the same live events and the same approval requests**,
   which are sent to every subscribed connection, and requests still pending are replayed to a connection that
   joins. **For TUI sessions on the daemon, agentd can do everything over JSON-RPC (prompt, approve, answer,
   interrupt) without tmux and without forking the session.** tmux remains the fallback only for TUIs started with
   `--no-daemon` (or that fell back to an embedded server).

Codex itself prevents two writers on one thread: each writer takes an exclusive `flock` on
`~/.codex/thread-writer-locks/<thread-id>.lock`, and a second process trying to resume gets the error
`thread <id> already has an active writer` (§6.2). That gives agentd both a liveness probe and a guarantee
that S8 (two processes on one transcript) cannot happen through Codex.

## 2. Files under `CODEX_HOME` (default `~/.codex`)

| Path | What | Source |
| --- | --- | --- |
| `sessions/YYYY/MM/DD/rollout-YYYY-MM-DDThh-mm-ss-<threadId>.jsonl` | live rollout per thread (§3) | [S] `rollout/src/lib.rs:88`, `rollout/src/recorder.rs:1711`, `rollout/src/rollout_file_name.rs:62` |
| `archived_sessions/…` | archived rollouts (`thread/archive`, `codex archive`) | [S] `rollout/src/lib.rs:89`; [D-AS "Archive a thread"] |
| `*.jsonl.zst` next to / instead of `*.jsonl` | zstd-compressed cold rollout (§3.5) | [S] `rollout/src/compression.rs:26` |
| `session_index.jsonl` | append-only thread names `{id, thread_name, updated_at}`, last entry wins | [S] `rollout/src/session_index.rs:23,27` |
| `thread-writer-locks/<threadId>.lock` | exclusive flock held by the process writing that thread | [S] `rollout/src/writer_lock.rs:20,46` |
| `app-server-control/app-server-control.sock` | shared daemon's Unix socket, mode 0600 (§10) | [S] `app-server-transport/src/transport/mod.rs:56-57,67`, `…/transport/unix_socket.rs:34` |
| `app-server-daemon/{settings.json,app-server.pid,daemon.lock,…}` | daemon state | [D-DMN "State"] |
| state SQLite DB (`state_*.sqlite`, name [N]) | metadata cache used by `thread/list` (`useStateDbOnly`) | [D-AS "List threads"]; not needed by agentd |
| `auth.json` | credentials: **never read or log** | [D-NI] ("Treat `~/.codex/auth.json` like a password") |

Thread ids are UUIDs (v7 for new threads) **[S]** `protocol/src/thread_id.rs:30`, so `provider.ValidID` accepts
them. The file name may carry a second id (`<threadId>_<rolloutId>.jsonl`) when the rollout id differs from the
thread id **[S]** `rollout/src/rollout_file_name.rs:62-72`; parse the thread id as the part before `_`.

## 3. Rollout file format

### 3.1 Line shape

One JSON object per line **[S]** `rollout/src/recorder.rs:2100` (`RolloutLineRef`), `history/src/rollout_payload.rs:39`:

```json
{"timestamp":"2026-11-23T10:15:02.123Z","ordinal":7,"type":"<kind>","payload":{...}}
```

- `timestamp`: UTC, millisecond precision, `Z` suffix (format string in `recorder.rs` `write_rollout_item`).
- `ordinal`: optional, present in paginated history.
- `type` (snake_case): `session_meta`, `response_item`, `event_msg`, `turn_context`, `compacted`,
  `token_usage_record`, `world_state`, `retained_context`, `security_risk_score`, `dynamic_tools_updated`,
  `inter_agent_communication`, `inter_agent_communication_metadata`, `realtime_item`
  **[S]** `history/src/lib.rs:311`, `history/src/rollout_payload.rs:39-69`. Unknown types must be skipped.

### 3.2 `session_meta` (first line; later copies can appear from fork history)

`payload` = `SessionMeta` flattened plus optional `git` **[S]** `protocol/src/protocol.rs:3520,3640`. Useful fields:
`id` (thread id), `session_id` (root thread id; equals `id` for a root; absent in old files, then = `id`),
`forked_from_id?`, `parent_thread_id?` (sub-agents), `timestamp` (creation), `cwd`, `originator`, `cli_version`,
`source` (lowercase: `cli`, `vscode`, `exec`, `mcp`, `{"subagent":…}`, …; **[S]** `protocol/src/protocol.rs:3221`), `agent_nickname?`, `agent_role?`, `model_provider`,
`history_mode` (`legacy` default, or `paginated`), `git {commit_hash, branch, repository_url}`.

```json
{"timestamp":"2026-11-23T10:15:00.001Z","type":"session_meta","payload":{"id":"019abc…","session_id":"019abc…",
 "timestamp":"2026-11-23T10:15:00.000Z","cwd":"/home/u/proj","originator":"codex_cli_rs","cli_version":"0.171.0",
 "source":"cli","model_provider":"openai","history_mode":"paginated","git":{"branch":"main"}}}
```

(Example assembled from the struct, not copied from a real file. The `originator` value is [N].)

### 3.3 Two history modes

`history_mode` decides which `event_msg` lines are written **[S]** `rollout/src/policy.rs:128-160,232-282`:

- **legacy**: `event_msg` with `type` `user_message` `{message, images?, …}`, `agent_message` `{message, phase?}`,
  `agent_reasoning` `{text}`, `patch_apply_end`, `mcp_tool_call_end`, `web_search_end`, `context_compacted`,
  `entered_review_mode`/`exited_review_mode`, plus `item_completed` only for function-call output, plan and a few
  others.
- **paginated** (default for new persistent threads per [D-AS "Start or resume a thread"]): `event_msg`
  `item_completed` `{thread_id, turn_id, item, started_at_ms?, completed_at_ms}` for every finished item; `item`
  is a `TurnItem` tagged with PascalCase `type` (`UserMessage`, `AgentMessage`, `Reasoning`,
  `CommandExecution`, `FileChange`, `McpToolCall`, `WebSearch`, `Plan`, …) **[S]** `protocol/src/items.rs:60`.
  `AgentMessage.content` is `[{"type":"Text","text":"…"}]`; `UserMessage.content` is `UserInput[]`
  (`{"type":"text","text":"…"}`) **[S]** `protocol/src/items.rs:95,144,179`, `protocol/src/user_input.rs:17`.
  Large command output is truncated in the middle before writing.
- **both modes**: `event_msg` `task_started` `{turn_id, started_at?, model_context_window, …}`, `task_complete`
  `{turn_id, last_agent_message, error?, duration_ms?, …}`, `turn_aborted` `{turn_id?, reason:
  interrupted|replaced|review_ended|budget_limited, …}`, `token_count` `{info:{total_token_usage,
  last_token_usage, model_context_window}, rate_limits}`, `thread_goal_updated`, `thread_rolled_back`
  **[S]** `protocol/src/protocol.rs:1616-1627` (renames `task_started`/`task_complete`, aliases
  `turn_started`/`turn_complete`), `:2474,2504,2677,4688,4715`.
- **both modes**: `response_item` lines with the raw Responses-API items **[S]** `rollout/src/policy.rs:81`:
  `message {role, content:[{type:"input_text"|"output_text", text}], phase?}`, `reasoning`, `function_call
  {name, arguments (JSON string), call_id}`, `function_call_output {call_id, output}` (output is a string or a
  content-item array), `custom_tool_call {call_id, name, input}`, `custom_tool_call_output {call_id, output}`,
  `local_shell_call`, `web_search_call`, … **[S]** `protocol/src/models.rs:1140,954,2438`. User-role
  `message` items also carry injected context (AGENTS.md, environment), so take user text from the `event_msg`
  lines, not from `response_item` **[I]**.

### 3.4 Not persisted (transient)

Approval requests (`exec_approval_request`, `apply_patch_approval_request`, `request_permissions`,
`request_user_input`, elicitations), all deltas, `item_started`, `exec_command_begin/end`, `error`, `warning`,
`stream_error`, `plan_update`, `session_configured`, `shutdown_complete` **[S]** `rollout/src/policy.rs:162-227`.
Consequence: from the file alone agentd can show `user_prompt`, whole assistant text, finished tools, turn
start/end and usage, but **not** `permission_request`, `user_question` or `text_delta`. Those need the app-server
(§7, §10).

### 3.5 Compression

Cold rollouts can be rewritten as `.jsonl.zst` (zstd) by a background pass: only files older than 7 days
(`MIN_ROLLOUT_AGE`), under writer and maintenance locks **[S]** `rollout/src/compression.rs:46,371`. Controlled by
feature `local_thread_store_compression`, stage *UnderDevelopment*, **default off** **[S]**
`features/src/lib.rs:1496-1500`; experimental `rollout/compress` RPC triggers one pass [D-DMN in
`app-server/README.md` "Local rollout compression"]. Go's standard library has no zstd: a stdlib-only reader
must skip `.zst` files or read those threads through `thread/turns/list` (§7.4).

## 4. Discover (id, title, cwd, timestamp)

Two ways, both read-only:

**A. Files (no Codex process needed).** Walk `~/.codex/sessions/` newest first (directory names are dates, file
names start with a sortable timestamp). For each file read the head the way Codex does **[S]**
`rollout/src/list.rs:987-1127`: up to 10 lines (`HEAD_RECORD_LIMIT`), extended to 210 (`+ USER_EVENT_SCAN_LIMIT`)
until a preview is found:

- `id`, `cwd`, `timestamp` (created), `source`, `parent_thread_id` from the first `session_meta`.
- Preview = first `event_msg` `user_message.message` (legacy) or `item_completed` with `item.type ==
  "UserMessage"` (paginated), or a `thread_goal_updated` objective **[S]** `rollout/src/list.rs:1179-1194`. Strip
  everything up to and including `## My request for Codex:` then trim **[S]** `protocol/src/protocol.rs:153,156`.
  Images only → `[Image]` **[S]** `protocol/src/protocol.rs:2994`.
- Title = newest `thread_name` for the id in `session_index.jsonl` (scan from the end) **[S]**
  `rollout/src/session_index.rs` (append-only, "most recent entry wins"), else the preview. `thread/list` exposes
  the same pair as `name` and `preview` **[D-AS "List threads"]**.
- `Updated` = file mtime (Codex itself: resuming does not touch mtime; starting a turn does **[D-AS "Start or
  resume a thread"]**).
- Default listing in Codex shows only interactive sources (`cli`, `vscode`) **[D-AS "List threads" `sourceKinds`]**;
  agentd should hide `exec`, `subAgent*` and guardian-review threads by default too **[I]**.

**B. `thread/list` over app-server** (§7.4): `{data:[Thread], nextCursor}` with `id, name, preview, cwd,
createdAt, updatedAt, path, source, status, …`; filters `cwd`, `limit`, `sortKey:"updated_at"`, `archived`,
`sourceKinds`, `searchTerm`. Via the daemon this also returns the live `status` (§6.1). Needs a Codex process.

Lookup by id: walk the tree for `*-<id>.jsonl` (or `*-<id>_*.jsonl`); Codex does the same, plus a state-DB lookup
**[S]** `rollout/src/list.rs:1570-1603`. `codex resume`/`codex queue` also accept an exact thread name
**[S]** `cli/src/main.rs:364-368`.

## 5. Follow: rollout → agentd events

Tail the file by byte offset; one line = one record. Mapping **[I]** from §3:

| Rollout record | agentd message |
| --- | --- |
| `event_msg task_started` | `status {state:"busy"}` |
| `event_msg user_message` / `item_completed UserMessage` | `user_prompt {text}` (preview rules of §4 for the prefix) |
| `event_msg agent_message` / `item_completed AgentMessage` | `status text_start`, one `text_delta` with the whole text, `status text_end` (no real deltas on disk) |
| `event_msg agent_reasoning` / `item_completed Reasoning` | `status think_start` / `think_end` (text optional) |
| `response_item function_call` / `custom_tool_call` / `local_shell_call` | `tool_start {name, toolId: call_id}` |
| `response_item function_call_output` / `custom_tool_call_output` | `tool_end {name, toolId: call_id, summary, detail:{input, output}}` (pair by `call_id`) |
| `item_completed CommandExecution`/`FileChange`/`McpToolCall` (paginated) | richer `tool_end` detail (command, exit code, diff); dedupe with the `response_item` pair **[N]** which id links them |
| `event_msg token_count` | keep last usage for `result` |
| `event_msg task_complete` | `result {durationMs, inputTokens, outputTokens, …}` then `status idle`; `error` set → `error` first |
| `event_msg turn_aborted` | `result` (interrupted) then `status idle` |
| `compacted`, `turn_context`, `world_state`, … | ignore (`Raw` only) |

`History(limit)`: user and assistant text entries from the same records. `Raw(limit)`: last lines as parsed JSON.
Sub-agent threads are separate rollouts with `parent_thread_id` (and `collabToolCall`/`subAgentActivity` items in
the parent) **[S]** `protocol/src/protocol.rs:3520`; mapping them to agentd's S11 agents is possible but out of
scope here.

## 6. Liveness (terminal / hosted / ended) and status

### 6.1 Via the daemon (preferred when the socket exists)

`thread/read {threadId}` or `thread/list` return `thread.status` **[S]**
`app-server-protocol/src/protocol/v2/thread.rs:1786-1804`:

```json
{"type":"notLoaded"} | {"type":"idle"} | {"type":"systemError"} |
{"type":"active","activeFlags":["waitingOnApproval"|"waitingOnUserInput"]}
```

`thread/loaded/list` → `{data:[threadId…]}` **[D-AS]**. Loaded in the daemon ⇒ a live process owns it. Status
mapping **[I]**: `active` → `busy`, `active` + any flag → `awaiting`, `idle` → `idle`, `notLoaded` → not live in
the daemon. A loaded thread is unloaded 60 s after its last subscriber leaves (`thread_unload_delay_secs`), with
`thread/status/changed {status:notLoaded}` and `thread/closed` **[D-AS "Unsubscribe"]**. So "loaded" can outlive
the TUI by about a minute; agentd's own subscription also keeps a thread loaded.

### 6.2 Writer lock (works for embedded TUIs and other app-servers too)

Every writer (new thread or resume) takes `~/.codex/thread-writer-locks/<threadId>.lock` with Rust
`File::try_lock` **[S]** `thread-store/src/local/live_writer.rs:68,92`, `rollout/src/writer_lock.rs:46-90`, which is
`flock(LOCK_EX|LOCK_NB)` on Unix (https://doc.rust-lang.org/std/fs/struct.File.html, "Platform-specific
behavior"). A second writer gets `WouldBlock` → `ThreadStoreError::Conflict` "thread <id> already has an active
writer" **[S]** `thread-store/src/local/mod.rs:380-394`. The file may stay behind after the writer exits (stale
files are removed later) **[S]** `rollout/src/writer_lock.rs` (Drop / `remove_stale_thread_locks`).

How agentd should probe **[I]**: **do not take the lock** (even `LOCK_SH|LOCK_NB` for an instant could make a
starting Codex fail with the conflict above). Instead stat the lock file and look its inode up in `/proc/locks`
(`FLOCK  ADVISORY  WRITE <pid> <maj>:<min>:<inode>`), which also yields the owner PID. Lock held ⇒ live; held by
the daemon PID (`app-server-daemon/app-server.pid`) ⇒ daemon-hosted; held by agentd's own child ⇒ `hosted`; held
by another PID ⇒ `terminal`; no lock ⇒ `ended`. The writer lock belongs to the thread store of recent releases;
which release brought it is not known here (the source read is a shallow clone of rust-v0.171.0) **[N]**, and an
older Codex writes without it, so "no lock" alone does not prove that nobody writes the thread **[I]**.

### 6.3 Processes

- Daemon: `<CODEX_HOME>/packages/app-server-daemon/current/bin/codex app-server --managed-daemon …`, pid in
  `app-server-daemon/app-server.pid` (JSON `{pid, processStartTime, …}`) **[D-DMN]**,
  **[S]** `app-server-daemon/src/backend/pid.rs:49`, `…/pid_start.rs:134`.
- TUI: `codex`, `codex resume <id|name>`, `codex fork …`. A new session has no id in its arguments, so the
  command line alone cannot name the session **[I]**. With the daemon the TUI process holds no writer lock (the
  daemon does) **[I]**.
- Mapping to agentd: daemon-hosted thread with a TUI attached = `terminal` in today's vocabulary, but drivable
  over JSON-RPC, not only by tmux. Whether to add a Drive method for that is an owner decision (§13).

## 7. `codex app-server` (JSON-RPC)

### 7.1 Transport and framing

- `codex app-server` (= `--listen stdio://`): newline-delimited JSON on stdin/stdout **[D-AS "Protocol"]**.
- `--listen unix://` (default socket) or `unix://PATH`: **WebSocket over a Unix socket** (HTTP Upgrade), one
  JSON-RPC message per text frame **[D-AS]**. `--listen ws://IP:PORT` is "experimental and unsupported".
- Messages omit `"jsonrpc":"2.0"`. Requests `{id, method, params}`, responses `{id, result}` or `{id, error:{code,
  message, data?}}`, notifications `{method, params}` **[D-AS "Message schema"]**. The server also sends
  **requests** to the client (approvals, questions) with integer ids from its own counter **[S]**
  `app-server/src/outgoing_message.rs:425`; the client answers `{id, result}`.
- Errors: `-32600` + `data.reason:"serverShuttingDown"`; `-32600` + `data.type:"modelProviderMismatch"` on resume
  with another provider; `-32001` "Server overloaded; retry later." on WebSocket backpressure **[D-AS]**.

### 7.2 Handshake

```json
→ {"method":"initialize","id":0,"params":{"clientInfo":{"name":"agentd","title":"agentd","version":"0.x"},
     "capabilities":{"experimentalApi":true}}}
← {"id":0,"result":{"userAgent":"<originator>/0.171.0 …","codexHome":"/home/u/.codex","platformFamily":"unix","platformOs":"linux"}}
→ {"method":"initialized"}
```

One `initialize` per connection; before it every request fails `Not initialized` **[D-AS "Initialization"]**.
Response fields **[S]** `app-server-protocol/src/protocol/v1.rs:78`. Version = text after the first `/` up to
whitespace **[S]** `app-server-daemon/src/client.rs:174`. `capabilities.optOutNotificationMethods` suppresses
named notifications. `experimentalApi:true` is needed for experimental fields such as `availableDecisions`
(§9) and `thread/queue/add` **[D-AS "Experimental API opt-in"]**, **[S]**
`app-server-protocol/src/protocol/v2/item.rs:1691` (`#[experimental(...)]` attributes).

### 7.3 Start, resume, fork

```json
→ {"method":"thread/start","id":1,"params":{"cwd":"/home/u/proj","model":"…","approvalPolicy":"on-request",
     "sandbox":"workspace-write","serviceName":"agentd"}}
← {"id":1,"result":{"thread":{"id":"019abc…","sessionId":"019abc…","preview":"","ephemeral":false,
     "modelProvider":"openai","createdAt":1763892900, "path":"/home/u/.codex/sessions/…","cwd":"/home/u/proj",
     "status":{"type":"idle"}, "turns":[]}, "instructionSources":[…]}}
← {"method":"thread/started","params":{"thread":{…}}}
```

- `thread/start` params include `model, modelProvider, cwd, approvalPolicy, approvalsReviewer, sandbox |
  permissions, config, baseInstructions, developerInstructions, ephemeral, …` **[S]**
  `app-server-protocol/src/protocol/v2/thread.rs:65`. `approvalPolicy`: `"untrusted" | "on-request"`
  (`"on-failure"` alias) `| "never"` or a granular object **[S]** `protocol/src/protocol.rs:1198`. `sandbox`:
  `read-only | workspace-write | danger-full-access` **[D-CLI]**. Starting subscribes the connection to the
  thread's events **[D-AS "API overview"]**.
- `thread/resume {threadId, excludeTurns?:true, model?, cwd?, approvalPolicy?, sandbox?, …}` **[S]**
  `…/v2/thread.rs:368`; returns `thread` (+ `turnsBackwardsCursor`, `itemsBackwardsCursor`). On a thread already
  running in the same server it "sends the thread's history to the client and atomically subscribes for new
  updates" **[S]** `app-server/src/thread_state.rs:68`, `app-server/src/request_processors/thread_processor.rs:4787`.
  On a thread written by another process it fails with the writer-lock conflict (§6.2) **[I]** from
  `thread-store/src/local/live_writer.rs:86-92`.
- `thread/fork {threadId, lastTurnId?, beforeTurnId?, ephemeral?, model?, cwd?, approvalPolicy?,
  approvalsReviewer?, sandbox?, permissions?, config?, …}` → new thread id, `forkedFromId` set, emits
  `thread/started` **[D-AS]**, **[S]** `…/v2/thread.rs:558-624` (`ThreadForkParams`, rust-v0.171.0: the same
  overrides as resume; an earlier reading of this section listed only the first four and was wrong). What is not
  sent is inherited (the parent's or `config.toml`'s settings) **[I]**. Maps to agentd `Fork`.
- `approvalsReviewer`: `"user"` (default) or `"auto_review"` (alias `guardian_subagent`: a reviewer sub-agent decides
  approval requests instead of the client) **[S]** `…/v2/shared.rs:275-290`; on start, resume, fork and `turn/start`.
- `thread/unsubscribe {threadId}` → `{status:"unsubscribed"|"notSubscribed"|"notLoaded"}` **[D-AS]**.
- `thread/name/set` sets the title (emits `thread/name/updated`) **[D-AS]**.

### 7.4 Read without resuming

`thread/read {threadId, includeTurns?}`, `thread/turns/list {threadId, cursor?, sortDirection?, itemsView?}`,
`thread/items/list {threadId, turnId?, cursor?}`, `thread/list` (§4 B) **[D-AS "Threads"]**,
**[S]** `…/v2/thread.rs:1451,1637`. These read the store without taking the writer lock **[I]**.

### 7.5 Turns

```json
→ {"method":"turn/start","id":2,"params":{"threadId":"019abc…","input":[{"type":"text","text":"Run tests"}]}}
← {"id":2,"result":{"turn":{"id":"turn_456","status":"inProgress","items":[],"error":null}}}
→ {"method":"turn/steer","id":3,"params":{"threadId":"019abc…","expectedTurnId":"turn_456",
     "input":[{"type":"text","text":"focus on the failing test"}]}}
← {"id":3,"result":{"turnId":"turn_456"}}
→ {"method":"turn/interrupt","id":4,"params":{"threadId":"019abc…","turnId":"turn_456"}}
← {"id":4,"result":{}}            … later turn/completed with turn.status "interrupted"
```

**[D-AS "Turns"]**, **[S]** `…/v2/turn.rs:368` (`TurnInterruptParams {threadId, turnId}`, both required: agentd
must remember the active turn id from `turn/started`). `turn/start` per-turn overrides (`model`, `cwd`,
`approvalPolicy`, `approvalsReviewer`, `sandboxPolicy`, `effort`) stick for later turns. `sandboxPolicy` is a tagged
object `{"type":"workspaceWrite"|"readOnly"|"dangerFullAccess"|"externalSandbox", …}` **[S]**
`…/v2/permissions.rs:541-571` (not the kebab-case `sandbox` string of `thread/start`). `turn/steer` fails without an active turn and
does not emit `turn/started`. A prompt while busy → `turn/steer`, otherwise `turn/start` **[I]**.
`thread/queue/add {threadId, input, clientUserMessageId}` (experimental) queues a message, which is what
`codex queue` uses **[S]** `app-server-protocol/src/protocol/common.rs:666`, `…/v2/thread.rs:963`,
`tui/src/session_queue_commands.rs:31`.

### 7.6 Notifications

Full list **[S]** `app-server-protocol/src/protocol/common.rs:2079-2160`. Those agentd needs:

| Notification | params | agentd message **[I]** |
| --- | --- | --- |
| `turn/started` | `{threadId, turn}` | `status busy` (remember `turn.id`) |
| `item/started` | `{threadId, turnId, startedAtMs, item}` | `tool_start {name, toolId:item.id}` for `commandExecution`, `fileChange`, `mcpToolCall`, `dynamicToolCall`, `webSearch`, `collabToolCall`; `text_start`/`think_start` for `agentMessage`/`reasoning`; `user_prompt` for `userMessage` |
| `item/agentMessage/delta` | `{threadId, turnId, itemId, delta}` | `text_delta {text: delta}` |
| `item/reasoning/summaryTextDelta`, `item/reasoning/textDelta` | `{…, delta, summaryIndex?}` | ignore or think text |
| `item/commandExecution/outputDelta` | `{threadId, turnId, itemId, delta}` | buffer for `tool_end.detail.output` |
| `item/completed` | `{threadId, turnId, item}` (authoritative) | `tool_end` (`commandExecution {command, cwd, status, aggregatedOutput, exitCode, durationMs}`, `fileChange {changes:[{path,kind,diff}], status}`); `text_end` for `agentMessage` |
| `turn/plan/updated` | `{turnId, explanation?, plan:[{step,status}]}` | `task_progress {completed,total,current}` |
| `thread/tokenUsage/updated` | `{threadId, turnId, tokenUsage:{total, last, modelContextWindow}}` | usage for `result` |
| `turn/completed` | `{threadId, turn}`; `turn.status` `completed|interrupted|failed`, `turn.error {message, codexErrorInfo?, additionalDetails?}` | `result` (+ `error` when failed), `status idle` |
| `error` | `{error, willRetry, threadId, turnId}` | `error` only when `willRetry` is false (else a `notification`) |
| `thread/status/changed` | `{threadId, status}` | busy/idle/awaiting (§6.1) |
| `serverRequest/resolved` | `{threadId, requestId}` | `permission_result` / `question_answer` (expired when agentd did not answer) |
| `thread/closed` | `{threadId}` | liveness → ended/not loaded |

Item shapes **[D-AS "Items"]**, **[S]** `…/v2/item.rs:258` (`ThreadItem` = tagged payload, `type` camelCase, plus
`startedAtMs?`, `completedAtMs?`), `:319` (variants), `:1575` (delta). `commandExecution.command` is a display
string here (the rollout `TurnItem` has an argv array) **[S]** `…/v2/item.rs` `CommandExecution`,
`protocol/src/items.rs:275`.

## 8. `codex exec --json` (non-interactive)

`codex exec --json "<prompt>"` prints JSONL **[D-NI]**, **[S]** `exec/src/exec_events.rs:11-36`:

```jsonl
{"type":"thread.started","thread_id":"0199a213-81c0-7800-8aa1-bbab2a035a53"}
{"type":"turn.started"}
{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"bash -lc ls","status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_3","type":"agent_message","text":"…"}}
{"type":"turn.completed","usage":{"input_tokens":24763,"cached_input_tokens":24448,"output_tokens":122}}
```

Item types `agent_message`, `reasoning`, `command_execution`, `file_change`, `mcp_tool_call`, `collab_tool_call`,
`web_search`, `todo_list`, `error`; also `turn.failed {error:{message}}` and `error`. Resume:
`codex exec resume <SESSION_ID|--last> "<prompt>"` **[D-NI]**, fork: `codex exec fork <SESSION_ID> [PROMPT]`
**[D-CLI]**, **[S]** `exec/src/cli.rs:197-201`. `--ephemeral` writes no rollout.

Not suitable for hosting **[I]**: no text deltas, no approval round trip (one process per prompt, nothing to answer
on), no interrupt other than killing the process. Use the app-server.

## 9. Approvals and questions round trip

### 9.1 Command execution

Order **[D-AS "Command execution approvals"]**: `item/started` (`commandExecution`, pending) →
server request `item/commandExecution/requestApproval` → client response → `serverRequest/resolved` →
`item/completed` (`status: completed|failed|declined`).

```json
← {"id":7,"method":"item/commandExecution/requestApproval","params":{"threadId":"019abc…","turnId":"turn_456",
     "itemId":"call_abc","startedAtMs":1763892905123,"reason":"needs network","command":"npm test",
     "cwd":"/home/u/proj","commandActions":[…],"proposedExecpolicyAmendment":["npm","test"],
     "availableDecisions":["accept","acceptForSession",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["npm","test"]}},"decline","cancel"]}}
→ {"id":7,"result":{"decision":"accept"}}
← {"method":"serverRequest/resolved","params":{"threadId":"019abc…","requestId":7}}
```

Params **[S]** `…/v2/item.rs:1691` (`kind` `command` default | `humanCommand` | `writeStdin`, `approvalId?`,
`networkApprovalContext?`, `availableDecisions` experimental). Decisions **[S]** `…/v2/item.rs:70`: `accept`,
`acceptForSession`, `{acceptWithExecpolicyAmendment:{execpolicy_amendment:[argv…]}}` (amendment is a bare string
array **[S]** `protocol/src/approvals.rs:42`), `{applyNetworkPolicyAmendment:{network_policy_amendment:…}}`,
`decline`, `cancel`. `decline`: "User denied the command. The agent will continue the turn."; `cancel`: "User
denied the command. The turn will also be immediately interrupted." **[S]** `…/v2/item.rs:70-89` (doc comments); the TUI labels them "No, and
tell Codex what to do differently" and "No, continue without running it" **[S]**
`tui/src/bottom_pane/approval_overlay.rs:947-956`.

### 9.2 File change

`item/fileChange/requestApproval {threadId, turnId, itemId, startedAtMs, reason?, grantRoot?}` → `{decision:
"accept"|"acceptForSession"|"decline"|"cancel"}` **[S]** `…/v2/item.rs:119,1774`. The diff is in the preceding
`item/started` `fileChange.changes` **[D-AS "File change approvals"]**.

### 9.3 Other server requests

- `item/permissions/requestApproval` (built-in `request_permissions` tool): answer with the granted subset of
  `permissions` and `scope:"turn"|"session"` **[D-AS "Permission requests"]**.
- `mcpServer/elicitation/request`: `{action:"accept", content}` or `{action:"decline"|"cancel", content:null}`
  **[D-AS]**.
- `item/tool/requestUserInput` (experimental) = agentd `user_question` **[S]** `…/v2/item.rs:1867-1950`:

```json
← {"id":9,"method":"item/tool/requestUserInput","params":{"threadId":"…","turnId":"…","itemId":"…",
     "questions":[{"id":"drink","header":"Beverage","question":"Tea or coffee?","isOther":true,"isSecret":false,
                   "options":[{"label":"Tea","description":"…"},{"label":"Coffee","description":"…"}]}],
     "isBlocking":true,"autoResolutionMs":null}}
→ {"id":9,"result":{"answers":{"drink":{"answers":["Coffee"]}}}}
```

  1-3 questions, `isOther` allows free text **[D-AS "API overview"]**. agentd's `Question` has no id: key answers by
  question text and translate to `id` **[I]**. App (connector) tool approvals also arrive as
  `requestUserInput` with Accept/Decline/Cancel options **[D-AS "MCP tool-call approvals"]**.

### 9.4 Mapping to agentd **[I]**

- `permission_request {toolName: "Bash"|"Edit"|…, description: reason or header, detail: command or diff,
  toolUseId: itemId, options: one per available decision}`. Keep `itemId → (JSON-RPC request id, connection)`.
- `Permission(decision)`: `allowed → accept`, `always → acceptForSession`, `denied → decline` (owner may prefer
  `cancel`, §13).
- `permission_result` on `serverRequest/resolved` (also when another client, e.g. the TUI, answered first, or the
  request was cleared by turn end/interrupt **[D-AS "tool/requestUserInput"]**); `expired` when agentd did not
  answer.
- Fan-out: ordinary approval requests go to every connection subscribed to the thread **[S]**
  `app-server/src/outgoing_message.rs:428-560`; only `humanCommand` requests are restricted to connections that
  declared the human-approval capability. A connection that subscribes later gets pending requests again
  (`replay_requests_to_connection_for_thread`) **[S]** `app-server/src/outgoing_message.rs:565`,
  `app-server/src/request_processors/thread_lifecycle.rs:1330`. Which answer wins when two clients reply is [N]
  (presumably the first, then `serverRequest/resolved`).
- With `approvalsReviewer` set to auto review, a model reviewer answers instead of the user
  (`item/autoApprovalReview/*` notifications) **[S]** `common.rs` notification list; agentd should show those as
  `notification` **[I]**.

## 10. The shared daemon: driving TUI sessions without tmux

- `daemon_auto_start` is **Stable, enabled by default** **[S]** `features/src/lib.rs:1157-1161`. On Unix the TUI
  auto-starts and attaches to the local daemon unless `--no-daemon`, `--oss`, `--profile`, command-line config
  overrides, `CODEX_EXEC_SERVER_URL` or an explicit `--remote` apply; if the daemon cannot initialize the
  connection the TUI falls back to an embedded server **[S]** `tui/src/startup_orchestration.rs:572`,
  `tui/src/daemon_startup.rs:55-120`, `tui/src/lib.rs:1018-1058`; **[D-DMN]** (first section).
- Socket: `~/.codex/app-server-control/app-server-control.sock`, permissions 0600, no other authentication
  **[S]** `app-server-transport/src/transport/mod.rs:56-73`, `…/unix_socket.rs:34`. Clients connect with
  WebSocket URL `ws://localhost/` over the Unix stream **[S]** `app-server-daemon/src/client.rs:63-72`. The path
  **`/daemon/shutdown` shuts the daemon down** (managed daemons) and must never be requested **[S]**
  `…/unix_socket.rs:197`. zstd frame compression is only used if the client sends the
  `x-codex-app-server-compression` header, so a client that omits it gets plain frames **[S]**
  `…/unix_socket.rs:203-213`.
- Go stdlib has no WebSocket client. An adapter needs a small RFC 6455 client (handshake, masked client frames,
  text/ping/pong/close, fragmentation); no new dependency, but some code **[I]**.
- Flow for a TUI session **[I]** from §7 and §9: connect, `initialize`, `thread/resume {threadId, excludeTurns:
  true}` (joins the running thread, gets pending approvals replayed), then `turn/start`/`turn/steer`,
  `turn/interrupt`, answer approvals and questions; `thread/unsubscribe` when nobody watches. The TUI sees agentd's
  turns as its own live updates (same server) **[I]**.
- `codex queue --thread <id> --message "…" [--resume]` is the official CLI form of "send to an existing session";
  requires the daemon ("Queuing must discover the shared server") **[D-CLI "codex queue"]**, **[S]**
  `tui/src/session_queue_commands.rs:39-55`.
- Caveats: the daemon runs with the environment it was started with **[D-DMN]**; a managed daemon may auto-update
  its own binary and restart, interrupting work **[D-DMN "Commands"]**. agentd should never start, stop or
  update the daemon itself (owner decision, §13).

## 11. TUI in tmux (fallback for `--no-daemon` / embedded TUIs)

All **[S]**, none tested:

- Interrupt: **Esc** (`tui.keymap.chat.interrupt_turn`, default `Esc`) **[S]** `tui/src/keymap.rs:1928`.
- Busy marker: status line `Working (<elapsed> • esc to interrupt)` **[S]**
  `tui/src/status_indicator_widget.rs:102,260,490`. Idle marker [N].
- Approval overlay: header "Would you like to run the following command?" / "Would you like to make the following
  edits?" / "Do you want to approve network access to …?"; numbered options with key hints, "Press enter to
  confirm or esc to cancel" **[S]** `tui/src/bottom_pane/approval_overlay.rs:278,303`, snapshot
  `tui/src/bottom_pane/snapshots/…approval_overlay__tests__network_exec_prompt.snap`. Default keys **[S]**
  `tui/src/keymap.rs:2215-2220`: `y` accept, `a` accept for session, `p` accept with prefix rule, `d` decline
  ("No, continue without running it"), `Esc`/`n` cancel ("No, and tell Codex what to do differently"), `c`
  cancel request. Keys are user-remappable in `config.toml` (`tui.keymap.*`), so tmux driving must assume
  defaults.
- Prompt: type text, then Enter. **Paste-burst heuristic**: characters arriving < 8 ms apart are treated as a paste
  and an Enter within 120 ms of the burst becomes a newline instead of submit **[S]**
  `tui/src/bottom_pane/paste_burst.rs:1-60,160-171`. So `send-keys -l '<text>'`, wait well over 120 ms (e.g.
  300 ms), then `send-keys Enter` **[I]**. Bracketed paste (`tmux paste-buffer -p`) should avoid the heuristic
  **[I]**.
- `codex resume <id>` in a new directory may show a trust or cwd prompt (`tui.resume_cwd`) **[D-CLI "codex
  fork"]**; exact keys [N].

## 12. Info

`account/read {}` → `{account: {type:"chatgpt", email, planType, workspaceName?} | {type:"apiKey"} | …,
requiresOpenaiAuth}` **[S]** `app-server-protocol/src/protocol/common.rs:1612`, `…/v2/account.rs:22,587`.
Version from `initialize.userAgent` (§7.2), model from `config/read` or `thread.model` **[D-AS]**. Without a
Codex process: none of these (do not read `auth.json`).

## 13. Adapter sketch and decisions for the owner

| Adapter method | Plan **[I]** |
| --- | --- |
| `Discover`, `Lookup` | Files (§4 A), stdlib only; liveness from `/proc/locks` + daemon pid (§6.2), refined by daemon `thread/list` when the socket answers |
| `Follow`, `History`, `Raw` | Tail rollout (§5); when agentd holds an app-server subscription, publish its live events through `Sink` instead (deltas, approvals) |
| `Prompt` new / ended | Host: `thread/start` or `thread/resume` + `turn/start` on agentd's app-server (see decision 1) |
| `Prompt` live in daemon | `thread/resume` on the daemon socket + `turn/start`/`turn/steer` |
| `Prompt` live, embedded TUI | tmux only (§11); `ErrSessionLive` otherwise |
| `Interrupt` | `turn/interrupt {threadId, turnId}`; tmux `Esc` for embedded TUIs |
| `Permission`, `Question` | §9 over JSON-RPC; tmux keys only as fallback |
| `Fork` | `thread/fork` |
| `Info` | §12 |

Decisions needed:

1. **Where agentd hosts sessions.** (a) Its own `codex app-server` child over stdio: isolated, fully owned, no
   WebSocket code; a TUI that later runs `codex resume <id>` on the daemon hits the writer-lock conflict while
   agentd holds it. (b) The shared daemon: sessions are shared with the user's TUIs and the desktop app, one
   writer, but needs the WebSocket client and depends on a process agentd does not own (auto-updates, its own
   environment). (c) Daemon when it is already running, stdio otherwise.
2. **New Drive method.** A TUI session on the daemon is "terminal" but drivable like a hosted one. Add e.g.
   `Drive.Prompt = "daemon"` (or report it as hosted with a flag), and decide how `Hostable`/S8 treat it (driving
   through the daemon does not create a second process).
3. **`denied` → `decline` or `cancel`** (continue without the command vs. stop the turn).
4. **zstd rollouts**: skip them (feature is off by default) or read them through `thread/turns/list`.
5. **Sub-agent threads** (`parent_thread_id`): hide, or map onto S11 agents later.

## Unknown / unverified

Nothing in this document was run; all of it is [D]/[S]/[I]. Specifically unknown or worth checking first when
Codex is available:

1. Whether 0.171.0's default TUI really runs on the daemon on Linux in practice (feature default is Stable/on, but
   any config override or the fallback leaves it embedded) and whether the TUI process holds no writer lock then.
2. Exact `originator` value and `userAgent` format; exact JSON of the `subagent` and `internal` `source` variants.
3. Whether `history_mode` in practice is `paginated` for TUI threads in 0.171.0 (docs say new persistent threads
   default to paginated; serde default is `legacy`). The follower must handle both.
4. Which id links a paginated `item_completed CommandExecution` to its `response_item function_call` (`call_id` vs
   item `id`), and the tool names used in `function_call.name` (`shell`, `exec_command`, `apply_patch`, …).
5. What `encrypted_function_args` on `function_call` means for readable arguments (may hide tool input).
6. Who wins when the TUI and agentd both answer one approval; whether `serverRequest/resolved` reaches all
   subscribers.
7. Whether `item/tool/requestUserInput` needs `experimentalApi` and in which modes the model can ask questions at
   all (probably plan/collaboration modes only).
8. Whether resuming a daemon-loaded thread with `thread/resume` changes any of its settings (model, approval
   policy) when agentd passes none; agentd should pass none.
9. `/proc/locks` probing of the writer lock (inode match, PID shown for flock locks inherited across fork).
10. TUI idle marker, trust-dialog keys for `codex resume` in a new directory, bracketed-paste behaviour under tmux.
11. Which Codex release brought the writer lock, and whether the process fallback for a TUI without one (§6.2) sees
    the right threads; whether `thread/fork` with `sandbox`, `approvalPolicy` and `approvalsReviewer` really
    overrides the parent's settings, and the per-turn `sandboxPolicy` sticks, as `ThreadForkParams` and
    `TurnStartParams` suggest.
11. State DB file name and whether rollouts can be missing while the DB lists a thread (remote thread stores).
12. Docs describe the current release (they mention newer models); fields added after 0.171.0 may appear, and
    some 0.171.0 fields may already be renamed upstream (main at `9e3479e`, 2026-11-23, was not compared in full).

## Implementation (agentd `internal/codex`, 2026-11-23)

**Experimental, untested against the real tool.** Written from this document only; Codex was not installed and was
not installed for it. Tests run against fixtures written from §3 (`testdata/codex/`, "from docs, not captured") and
a fake app-server (`internal/testutil/fakecodex`) that implements §7 and §9 as described here, so they show that
agentd and this reading of the protocol agree, not that Codex does.

| Part | What agentd does | Section |
| --- | --- | --- |
| Activation | Registered only when `codex` (`--codex-bin`) is on PATH or `CODEX_HOME` (`--codex-home`, `$CODEX_HOME`, `~/.codex`) exists; otherwise `codex` stays a planned name (501, as before). Hosting also needs the executable: without it `/prompt` answers 501 "Codex is not installed here". Every session and `/info` carry `experimental: true`. | |
| Discover / Lookup | Walks `sessions/YYYY/MM/DD/rollout-*.jsonl` (`.jsonl.zst` skipped, decision 4 provisional), newest mtime first. Head scan: first `session_meta` (id, cwd, `cli_version`, `history_mode`, `source`, `parent_thread_id`), preview from the first user record of the file's history mode, IDE prefix stripped. Title: last `session_index.jsonl` name, else the preview. Hidden from lists (still found by id): `source` `exec` or an object, or a `parent_thread_id` (decision 5 provisional: hide sub-agents). Lookup globs `*-<id>.jsonl` and `*-<id>_*.jsonl`. | §2-§4 |
| Follow / History / Raw | Tail by offset. The history mode picks the prompt and answer records (legacy `user_message`/`agent_message`, paginated `item_completed` `UserMessage`/`AgentMessage`), so nothing shows twice; tools always come from `response_item` calls paired with their outputs by `call_id` (`item_completed CommandExecution` is ignored: its link to the call is unknown, Unknown 4). Shell argv becomes a command line; `apply_patch` shows the first file. Turn: `task_started` → busy, `task_complete` → result (text `last_agent_message`, `duration_ms`, tokens = difference of cumulative `total_token_usage`), `turn_aborted` → "Interrupted by user". A turn still open when no writer holds the thread is closed. | §3, §5 |
| Liveness | `thread-writer-locks/<id>.lock` looked up by inode in `/proc/locks` (never locked by agentd). Held by agentd's child (or a descendant) → hosted; by the daemon pid of `app-server-daemon/app-server.pid` → terminal, watch only; by another process → terminal; not held → ended; `/proc/locks` unreadable → unknown (force needed). Without the daemon, a `codex` TUI process that holds no lock and is no ancestor of a holder (an older Codex, §6.2) still counts: the thread it names (`codex resume <id>`) is terminal; with no id, the threads of its directory are attributed as for Claude (`procscan.Attribute`): the one surely its own is terminal, the others it may write are unknown (force needed). A busy status comes from an open turn in the tail; `awaiting` cannot be seen (approvals are not persisted). | §6.2, §6.3 |
| Hosting | Own `codex app-server` child per thread over stdio (decision 1, option a, provisional), `CODEX_HOME` passed on, own process group. `initialize` (clientInfo agentd, `experimentalApi:true`) + `initialized`, then `thread/start {cwd, approvalPolicy:"on-request", sandbox:"workspace-write", serviceName:"agentd", model?}` / `thread/resume {threadId, cwd, approvalPolicy, sandbox, excludeTurns:true}` / `thread/fork {threadId, cwd}`, each with `approvalPolicy:"on-request"`, `approvalsReviewer:"user"`, `sandbox:"workspace-write"` (a fork would otherwise keep the parent's or `config.toml`'s sandbox; danger-full-access never asks); each `turn/start` repeats `approvalPolicy`, `approvalsReviewer` and `sandboxPolicy {type:"workspaceWrite"}`. A resume refused with "already has an active writer" is 409 `session_live`. One turn at a time, later prompts queued; `turn/interrupt {threadId, turnId}` drops the queue; idle timeout closes stdin (SIGTERM 10 s later if it is still running). | §7 |
| Events | `item/started` → `tool_start` (`shell`, `apply_patch`, `mcp__<server>__<tool>`, dynamic tool name, `web_search`) or `text_start`/`think_start`; `item/agentMessage/delta` → `text_delta`; `item/completed` → `tool_end` (output, exit code, diffs, MCP result) or `text_end`/`think_end`; `turn/plan/updated` → `task_progress`; `thread/tokenUsage/updated` `last` summed per turn; `turn/completed` → `result` (+ `error` when failed); `error` → `error`, or a "Retrying" notification when `willRetry`. | §7.6 |
| Approvals | Through the approval broker, denied after `--approval-timeout` (S8). Command and file-change requests: allow → `accept`, allowAlways → `acceptForSession` (offered when `availableDecisions` has it, or lists nothing), deny and timeout → `decline` (decision 3 provisional: the turn goes on). `toolUseId` = `itemId`. `requestUserInput` → `user_question`, answers sent back by question id as `{answers:{<id>:{answers:[…]}}}` (`{answers:{}}` on timeout). `item/permissions/requestApproval` → a permission granting all or nothing (`scope` turn or session; shape [I]). MCP elicitations are declined with a notification; any other server request gets JSON-RPC error -32601. `serverRequest/resolved` or the turn's end closes a pending card (`expired`). | §9 |
| Terminal driving | tmux only, for a TUI process that holds the lock itself or names the thread on its command line (`codex resume <id>`), and only between turns (an approval dialog, invisible in the rollout, can be open only during one, and its keys `y`/`a`/`p`/`d`/`n` would answer it). Text as `send-keys -l`, then Enter after 300 ms (paste-burst rule); multi-line as a bracketed paste. Interrupt: Esc. A daemon thread without a known TUI pane answers 409 explaining that daemon driving is not decided; `force` never hosts a live thread (S8). | §10, §11 |

Not implemented, on purpose: a WebSocket client for the shared daemon (decision 1/2), `codex exec --json` (§8),
reading `.jsonl.zst`, sub-agent threads as S11 agents, `account/read` for `/info` (there is no account until agentd
hosts a session; `/info` gives the model and version of the newest rollout). All items of "Unknown / unverified"
above still apply; the first ones to check with a real Codex are 1, 3, 4, 7 and 9.
