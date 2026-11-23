# Hermes Agent: protocol reference for an agentd adapter

Research of 2026-11-23 for the experimental `hermes` adapter (owner decision 2026-11-23: "working in theory
only"). **Hermes is not installed on this machine and nothing was run.** Every fact comes from the official
documentation or the official source, read as a protocol reference only (no code copied). Markers:
**[D]** official docs, **[S]** official source code, **[N]** inference or not verified. There is no **[V]**:
nothing here was observed on the wire.

## 0. Which project, which version

- "Hermes Agent" is **NousResearch/hermes-agent**, "The agent that grows with you", MIT licence
  (`LICENSE`: "Copyright (c) 2025 Nous Research") [S]. Repo: <https://github.com/NousResearch/hermes-agent>.
  Docs: <https://hermes-agent.nousresearch.com/docs/> (sources under `website/docs/` in the repo) [D].
- It is a Python CLI (`hermes` = `hermes_cli.main:main`, `hermes-acp` = `acp_adapter.entry:main`,
  `pyproject.toml` L593-596), plus an Ink TUI (`hermes --tui`), a Desktop app and messaging bots, all served
  by one per-profile **gateway** daemon [S, D].
- Latest release **v0.23.3** (2026-11-20, tag commit `2861fe37`) [`gh release list`]. Everything below was read
  at **`main` @ `0f602c5f`** (2026-11-22), two days later. Source links below use that commit:
  `SRC = https://github.com/NousResearch/hermes-agent/blob/0f602c5f6f18615632535251d62a2db74ce93b69`.
  The docs pages are the same files rendered at `https://hermes-agent.nousresearch.com/docs/<path>`.
- The protocol moves fast: the docs mention "this release ... the next release will refuse it" changes
  (`programmatic-integration.md` L129) and a 1.3 MB generated OpenRPC contract [S]. Expect drift.

## 1. Architecture facts that decide the adapter design

1. **The gateway owns every local session.** "The profile's gateway is the **only writer of canonical
   sessions**: `hermes chat`, the TUI, Desktop (local), the API server, ACP, cron, Bot Chat and Kanban workers
   are clients that admit input to its session authority over `/api/ws`" [D: `developer-guide/session-storage.md`
   L7-12]. The classic CLI "no longer runs the agent inside your terminal process. It discovers or starts the
   profile's gateway (`hermes gateway ensure`), creates or resumes the session there, and attaches over the
   gateway's local WebSocket" [D: `user-guide/cli.md` L175-176].
2. **Several viewers can share one live session.** "Within one authenticated gateway, resuming or activating
   a live session attaches another event subscriber rather than replacing the previous connection. Streaming
   and terminal events go to all attached clients; disconnecting one client does not end a session another
   client is viewing" [D: `developer-guide/programmatic-integration.md` L113]. So driving a terminal session
   from agentd is **not a fork** (unlike Claude `--resume`): there is one writer, the gateway.
3. **Gateway lifetime.** A client that finds no gateway starts an unmanaged one "with the idle exit: it stops
   itself once no client, adapter or job needs it" [D: `developer-guide/gateway-internals.md` L598-600]. So
   while a terminal `hermes` runs, a gateway runs; no gateway means no live local session [N: inference from
   these two statements]. The same process also "serves ... your messaging platforms" [D: `user-guide/tui.md`
   L298]: starting a gateway may start the owner's Telegram/Discord/... adapters [N].
4. **Storage is SQLite**, `$HERMES_HOME/state.db` (default `~/.hermes/state.db`; named profiles
   `~/.hermes/profiles/<name>/state.db`), WAL mode; "This replaces the earlier per-session JSONL file approach"
   [D: `session-storage.md` L3-5, L16-30, L125, L640-647]. Schema version 31, documented as "Abridged" with many
   undocumented columns [D: L177, L252, L334]. **Go's stdlib cannot read SQLite** (needs a dependency or the
   `sqlite3` CLI): owner decision, see §8.
5. **No `--mode rpc`**: "Hermes does not have a `--mode rpc` flag. The three protocols above already cover the
   use cases" [D: `programmatic-integration.md` L297-299].

## 2. The machine interfaces

Three protocols drive the same `AIAgent` core [D: `programmatic-integration.md` L11-17]:

| Protocol | Transport | Covers | Fit for agentd |
|---|---|---|---|
| **Gateway** `hermes-gateway-v1` | JSON-RPC 2.0 over a loopback WebSocket `ws://127.0.0.1:<port>/api/ws` (or stdio via `tui_gateway/entry.py`, a separate runtime [N]) | every session of the profile: list (live + stored), transcript paging/polling, attach, prompt, interrupt, approvals, clarify | **all needs**, including terminal sessions; needs a WebSocket client |
| **ACP** (`hermes acp`) | JSON-RPC 2.0, newline-delimited, over the child's stdio | sessions agentd opens: new, load (attach), resume, fork, list (ACP sessions only), prompt, cancel, permissions, clarify | hosting without WebSocket code; cannot discover CLI/TUI sessions |
| **API server** | HTTP + SSE (`/v1/runs`, `/v1/chat/completions`, ...) on 127.0.0.1:8642 | its own API sessions only; needs `API_SERVER_ENABLED=true` and `API_SERVER_KEY` | rejected: not the terminal sessions, needs owner config |

API server facts: endpoints and run statuses [D: `programmatic-integration.md` L184-249]; enablement
[D: `user-guide/features/api-server.md` L24-25, L39]. Not covered further.

There is also `hermes chat -q "<prompt>" --format stream-json` (one-shot JSONL: `system/init`, `text`,
`tool_use`, `tool_result`, `result`) [D: `reference/cli-commands.md` L167-210]. It is finite (answers and
exits), has no approval channel (`approvals.single_query_mode` default `deny` [D: `user-guide/security.md`
L40, L51]), so it is not a hosting path for agentd.

## 3. Gateway protocol (`hermes-gateway-v1`)

### 3.1 Connecting (attach)

Two ways to get the URL and a ticket [D: `gateway-internals.md` L479-655]:

**a. CLI**: `hermes gateway attach --json` (no flag: discover only, never start; `--start`: ensure a gateway;
`--recover`: start only when not ready; `--timeout S`, default 60). Success, exit 0, one JSON line [D: L584-618]:
```json
{"state":"ready","reason_code":null,"detail":null,"endpoint":{"profile_id":"…","instance_id":"…","capabilities":["…"],"code_sha":"…"},
 "client_code_sha":"…","url":"ws://127.0.0.1:<port>/api/ws","protocol":"hermes-gateway-v1",
 "protocols":["hermes-gateway-v1","hermes-gateway-ticket.<ticket>"],"ticket":"<ticket>","start_context":{"windows_service_session":false}}
```
No gateway: JSON with `message` ("gateway <state>: <reason>") and no `url`/`ticket`, same text on stderr,
non-zero exit (`ensure` codes: 0 ready, 2 invalid invocation, 3 incompatible, 4 authorization/profile mismatch,
5 deadline, 6 draining/update, 7 inaccessible/start failure) [D: L458-466, L646-655]. Each run spawns Python
(slow) [N].

**b. Control socket** (no Python spawn, stdlib `net` is enough): Unix socket `<home>/gateway.sock`, or the
path in `<home>/gateway.sock.path` (0600 regular file, target ends in
`hermes-gw-<sha256(canonical home)[:16]>/control.sock`, in a 0700 dir). Ownership/mode checks are part of the
contract; a refused connection means "try the next candidate" (for a named profile: the root home) [D:
L534-556]. One connection = one request line + one reply line (64 KiB / 512 KiB caps) [D: L486-519]:
```json
→ {"protocol":1,"id":1,"verb":"resolve-profile","params":{"home":"/home/user/.hermes"}}
← {"ok":true,"protocol":1,"id":1,"result":{"resolve_protocol":1,"state":"ready","attachable":true,"control":"self","endpoint":{…,"ws_url":"ws://127.0.0.1:…/api/ws","ws_protocol":"hermes-gateway-v1","ticket_protocol_prefix":"hermes-gateway-ticket."},…}}
→ {"protocol":1,"id":2,"verb":"session-ticket","params":{"profile_id":"<endpoint.profile_id>","instance_id":"<endpoint.instance_id>","purpose":"interactive","restart_wait":"refuse"}}
← {"ok":true,"protocol":1,"id":2,"result":{"ticket":"…","expires_in_seconds":30,"profile_id":"…","instance_id":"…","runtime_protocol":1}}
```
Errors are `{"ok":false,…,"error":"PermissionError: stale runtime instance"}` etc. (table at L522-532) [D].
The reply field list of `session-ticket` beyond the four checked fields is [N].

**Dial**: WebSocket to `url` with subprotocols `[ws_protocol, prefix + ticket]`, from loopback, **no `Origin`
header**, then check the server selected `hermes-gateway-v1` [D: L513-519, L612-616; S:
`hermes_cli/gateway_client.py` L384-387]. Tickets: 256-bit, single-use, 30 s, bound to profile and gateway
instance; mint a new one per connection and reconnect; **never log the ticket, the subprotocol list or the
CLI's stdout** [D: L558-570, L620-628]. Peer check is `SO_PEERCRED` same uid [D: L558-562].

Frames: requests `{"jsonrpc":"2.0","id":<int>,"method":"…","params":{…}}`, responses by `id`, events are
notifications with method `event` [S: `hermes_cli/gateway_client.py` L226-245, L200-212;
`gateway/session_events.py` L79-81]. Heartbeat: `gateway.ping` is answered by the socket itself
[D: `programmatic-integration.md` L86]; `ping({})` → `{pong:true}` [D: `gateway-local-sessions.md` L237].
The Python client accepts frames up to 8 MiB ("a `session.resume` answer carries the whole history")
[S: `gateway_client.py` L330-337].

First call: `runtime.describe({})` → `{instance_id, profile_id, authority_epoch, capabilities[],
session_create:{sources[], parameters[]}}` [S: OpenRPC `RuntimeDescribeResult`]. Capabilities offered at this
commit: `durable-admission-v1, event-replay-v1, local-cli-create-v1, acp-editor-policy-v1, acp-session-mcp-v1,
clarify-batch-v1, plugin-rpc-v1, session-client-v1, session-transcript-v1, session-list-picker-v1,
session-list-cursor-v1` [S: `gateway/session_controls.py` L584-586]. Feature-detect on these.

Shapes below come from the generated contract `apps/shared/src/gateway-contract.openrpc.json` ("Generated from
tui_gateway/contracts by scripts/gen_gateway_contracts.py") [S]; most methods have a legacy and a canonical
schema, the canonical one (served on `/api/ws`) is given. Which methods the shared gateway serves is listed in
`programmatic-integration.md` L95-103 [D] (`session.status`, `session.title`, `session.branch`, `session.close`
answer `-32601` there).

### 3.2 Discovery: `session.list`

Params (`CanonicalListParams`, no extra keys): `scope` `"live"` (default) | `"stored"`, `limit` 1-200,
`workspace`, `picker`, `include_hidden`, `query` + `cursor` (stored only), `title` [S; limit/keys checked in
`gateway/session_controls.py` L599-611]. Result `{sessions:[Row], scope, next_cursor?}`; Row
(`CanonicalSessionListRow`): required `session_id, id, title, source, started_at, message_count, running`;
optional `model, resolved_id, root_title, preview, last_reply, cwd, git_branch, workspace, last_active_at,
pinned` (the last group only with `picker:true`) [S, D: `gateway-local-sessions.md` L144-174].
```json
→ {"jsonrpc":"2.0","id":3,"method":"session.list","params":{"scope":"stored","limit":50,"picker":true}}
← {"jsonrpc":"2.0","id":3,"result":{"scope":"stored","next_cursor":"…","sessions":[
   {"session_id":"20261123_101502_a1b2c3","id":"20261123_101502_a1b2c3","title":"Fix login bug","source":"cli",
    "started_at":1763892902.4,"message_count":12,"running":false,"cwd":"/home/user/project",
    "preview":"the login form…","last_reply":"Done: …","last_active_at":1763893100.1,"pinned":false}]}}
```
(values illustrative). `stored` = resumable history, excludes hidden/archived/internal and foreign-owned rows,
"never adopts a session merely by listing it"; pages may repeat a row, key by `session_id`; `next_cursor:null`
at the end; 200 rows cap per call [D: L144-174]. `live` = sessions held by the authority; it skips internal
sources (kanban, `tool`, `oneshot`), and sessions "closed by its last viewer and idle"; `running` is
`execution_state == "running"`; not paged [S: `session_controls.py` L638-656]. `session.list` neither
subscribes nor starts an agent [D: `programmatic-integration.md` L111].

Timestamps are Unix epoch float seconds [D: `session-storage.md` L289]. Titles are unique among non-null
titles [D: L224-225].

### 3.3 Session ids

`YYYYMMDD_HHMMSS_<hex>`: 6 hex for CLI/TUI/agent/branches, 8 for gateway keys, 12 for imports
[S: `session_rules/session_ids.py` L17, L49-60]. Other minted shapes: `cron_<job>_<ts>`, `bg_…`, `room_<32hex>`,
`api_<ts>_<8hex>`, `api-<16hex>`, `run_<32hex>`, and UUIDv4 for older ACP sessions (L21-39). All pass agentd's
`provider.ValidID` except cron ids with a `.` in the job id [N: by reading `ValidID`]. A session's *logical*
id survives compression; the physical transcript row may rotate (`parent_session_id` lineage); clients
"continue resuming the creation ID" [D: `gateway-local-sessions.md` L19-23, L261-264; `session-storage.md`
L543-546].

### 3.4 Following: `session.transcript` (read, no attach)

Params (`StoredTranscriptParams`): `session_id` (required), `subagent_id`, `cursor`, `limit` (1-500, default
100), `order` `"oldest"` (default) | `"latest"`, `inline_images` [S]. Result `{session_id, rows, next_cursor,
reset}` (+ `subagent_id, available, running, child_session_id` for a child) [S].
**Polling contract** [D: `gateway-local-sessions.md` L175-224]: with `order:"oldest"`, `next_cursor` is never
null; read until a page is empty, keep that cursor and pass it again later for new rows. `reset:true` means the
rows the cursor covered changed (compaction, rotation, rewind): replace what you hold. Pages ≤ 2 MiB; an
oversized row keeps the head of its text and `truncated:true`. `order:"latest"` pages backwards (for History).
It runs on a concurrent read lane and subscribes nobody.

Row (`StoredTranscriptRow`, extra keys allowed): required `role, row_kind` (`"message"`|`"compaction"`);
`text, tool_call_id, timestamp, row_id, display_kind, display_metadata, name, context, args, labels, reasoning,
compacted_messages, truncated` [S]. Display projection rules [S: `tui_gateway/session_history.py` L297-368]:
roles `user|assistant|tool|system`; a tool row is `{role:"tool", name, context (80-char preview), args,
tool_call_id, timestamp}` and carries **no output** except for `write_file, patch, skill_manage, clarify`
(`content`); hidden scaffolding rows are dropped; a `/steer` shows the user's words.
```json
{"rows":[
 {"row_kind":"message","role":"user","text":"run the tests","timestamp":1763892902.5,"row_id":101},
 {"row_kind":"message","role":"tool","name":"terminal","context":"pytest -q","args":{"command":"pytest -q"},"tool_call_id":"call_1","timestamp":1763892910.0},
 {"row_kind":"message","role":"assistant","text":"2 passed.","timestamp":1763892915.2,"row_id":104}],
 "next_cursor":"…","reset":false}
```
(illustrative). Polling gives whole rows, not tokens; that matches agentd's Claude transcript follower.

### 3.5 Attaching for live events: `session.resume`

Params (`CanonicalResumeParams`): `session_id`, `omit_messages`, `defer_history`, `display_projection`,
`workspace`, `source`, `editor`, `cols`, … [S]. Result `CanonicalSnapshot`: `session_id, stored_session_id,
messages[], message_count, running, authority_epoch, replay_epoch, last_sequence, subscription_id, revision,
execution_generation, pending[] (admissions), prompts[] (open approvals/clarify), info{…}, todo_state?,
open_requests?` [S]. Resuming a stored session **adopts** it into the authority ("Explicit resume performs
adoption") [D: `gateway-local-sessions.md` L148]; on a live one it adds a subscriber (§1.2).
`session.detach({session_id, subscription_id, end_reason?})` drops the subscription; "the last viewer leaving an
idle local session ends its row with that reason" [S: OpenRPC summary].

Event frame [S: `gateway/session_events.py` L75-90; `gateway/session_authority.py` L1236-1238]:
```json
{"jsonrpc":"2.0","method":"event","params":{"type":"tool.start","session_id":"20261123_101502_a1b2c3",
 "payload":{"tool_id":"call_1","name":"terminal","args":{"command":"pytest -q"},"context":"pytest -q"},
 "replay_epoch":"<hex>","seq":42,"authority_epoch":7,"execution_generation":3,"admission_id":"<id>"}}
```
Drop frames with `seq <= last_sequence` in the same `replay_epoch` (as the ACP bridge does [S:
`acp_adapter/gateway_server.py` L942-963]). `session.replay_gap` `{replay_epoch, latest_seq}` means this
subscription lost frames: `session.resume` again [S: `session_events.py` L93-100; `gateway_server.py`
L1029-1040]; `session.events.since` replays after a watermark [D: `programmatic-integration.md` L154].

Payloads used (OpenRPC `x-notifications`) [S]:

| Event | Payload |
|---|---|
| `message.start` | `{display_kind?, display_text?, text?, turn_id?}`; `{}` for an ordinary typed prompt (only automation turns carry a card) [S: `gateway/session_automation.py` L394-406] |
| `message.delta` | `{text (null = segment boundary), rendered?, turn_id?, segment?, offset?}` |
| `message.interim` | mid-loop commentary; `already_streamed` says if deltas already showed it [S: `gateway_server.py` L1001-1011] |
| `message.complete` | `{text?, usage?, status: complete\|error\|interrupted, error?, failure_reason?, partial?, reasoning?, …}` (turn end) |
| `tool.start` | `{tool_id, name, args?, args_text?, context?, preview?, labels?}` |
| `tool.complete` | `{tool_id, name, args?, duration_s?, result?, summary?, result_text?, inline_diff?, todos?}` |
| `todo.updated` | `{todos[], revision}` (full snapshot) |
| `reasoning.delta` | reasoning stream (shape not extracted [N]) |
| `approval.request` / `clarify.request` | the pending prompt (§3.7) |
| `approval.settled` / `clarify.settled` | `{prompt_id, execution_generation, …}`: answered anywhere or timed out [S: `gateway_server.py` L986-990] |
| `session.info` | live settings; carries `pending` admissions (queued/started prompts with `text`) and `title` [S: `gateway_server.py` L1078-1084] |
| `session.usage` | usage dict (`input, output, total, cost_usd, context_used, …` per `Usage`) |
| `status.update` | `{kind, text}` transient status line |
| `error` | `{message}` session-level failure outside a turn |

### 3.6 Hosting and driving

- **Create**: `session.create({request_id, source, cwd?, model?, title?, yolo?, client?, …})` → a snapshot with
  `session_id` [D: `gateway-local-sessions.md` L12-27, L107-138]. `source`: `cli` (default), `tui`, `gui`,
  `acp`, `tool`, `oneshot`; `tool` and `oneshot` are hidden from human pickers (L109-113). `cwd` must be an
  existing absolute directory; launch fields are frozen at creation (L122-128). `client:{name:"agentd",
  version}` is attribution only, sent only if `runtime.describe` lists `client` in
  `session_create.parameters` (L29-44). Reusing `request_id` is an idempotent retry (L24-27).
- **Prompt**: `prompt.submit({session_id, text, submission_id?, input_id?, queued?, …})` → an admission receipt
  `{admission_id, ref, sequence, status: queued|started|unknown|terminal, outcome, authority_epoch,
  execution_generation}` [S: `CanonicalSubmitParams`, `AdmissionStatus`]. "The accepted receipt is durable
  admission, not inference completion" [D: `gateway-local-sessions.md` L46-50]. While a turn runs, an ordinary
  submit is steered, redirected or queued per `display.busy_input_mode` [D: `programmatic-integration.md`
  L133]. Never send the rewind fields (`truncate_before_*`, `confirm_truncate`): they rewrite history (L119-135).
- **Interrupt**: `session.interrupt({session_id, execution_generation})` (generation from the snapshot or the
  latest event; `stale_generation` if it moved on) [S: `CanonicalControlParams`; `gateway_server.py`
  L422-446]. `prompt.cancel({session_id, admission_id})` cancels one queued admission [S].
- **Steer**: `session.steer` (Pi `steer`) [D: `programmatic-integration.md` L164-176].
- **Fork**: `session.branch` is refused (`-32601`) on the shared gateway [D: L99]; the ACP bridge forks through a
  `session.mutate` "branch" mutation and gets `branched_session_id` [S: `gateway_server.py` L459-478]; the
  mutation's wire shape was not extracted [N].
- **Unknown admissions**: an input that was `started` when the gateway died becomes `unknown`, is never
  replayed, and blocks later inputs until resolved (`prompt.resolve_unknown`, or `/discard <admission_id>`)
  [D: `session-storage.md` L143-147; `cli.md` L178-181].

### 3.7 Approvals and questions

Dangerous-command policy `approvals.mode` = `smart` (default: an auxiliary LLM auto-approves low risk,
auto-denies high risk, asks when unsure) | `manual` | `off`; `timeout` default **300 s, then deny**
(fail-closed); `--yolo`, `/yolo`, `HERMES_YOLO_MODE=1` bypass prompts [D: `user-guide/security.md` L28-102,
L196-207]. Choices: once / session / always (permanent allowlist in `config.yaml`) / deny [D: L264-282].

Pending prompt (`CanonicalPendingPrompt`, in `approval.request`/`clarify.request` events and in a snapshot's
`prompts`) [S: OpenRPC; `gateway/session_pending_controls.py` L18-51]:
```json
{"kind":"approval","prompt_id":"…","execution_generation":3,"command":"rm -rf build",
 "description":"recursive delete","choices":["once","deny","session","always"],"timeout_s":300}
{"kind":"clarify","prompt_id":"…","execution_generation":3,"question":"Which database?",
 "choices":["Postgres (Recommended)","SQLite"],"multi_select":false}
```
`choices` for approvals is `once, deny` plus `session` and `always` unless disallowed (smart-denied or
re-ask gates); an edit approval (`edit` object) offers only `once, deny` [S: L22-35]. Commands are redacted
server-side [S: L28-29].

Answer (`CanonicalApprovalParams`, `ClarifyRespondParams`) → `{status:"resolved"|"already_resolved",
prompt_id}` [S]:
```json
{"jsonrpc":"2.0","id":9,"method":"approval.respond","params":{"session_id":"…","execution_generation":3,"prompt_id":"…","choice":"once"}}
{"jsonrpc":"2.0","id":10,"method":"clarify.respond","params":{"session_id":"…","execution_generation":3,"prompt_id":"…","answer":"SQLite"}}
```
The first response wins; `*.settled` retires it for every viewer; detaching does not cancel it; a new viewer
can answer after reconnecting [D: `gateway-local-sessions.md` L46-50; `gateway-internals.md` L202-222].
Clarify: up to 4 choices plus an implicit "Other" free text, up to 5 questions per tool call, the first choice
may carry the suffix ` (Recommended)`, empty answer = skipped, a multi-select answer is a **JSON array string**
(`"[\"a\",\"b\"]"`) [S: `tools/clarify_tool.py` L8-49; `acp_adapter/elicitation.py` L42-53]. A batch of
questions may arrive as separate prompts with `clarify.lock` [N: `clarify-batch-v1` not traced].
Server→client JSON-RPC requests (`approval`, `clarify`, `sudo`, `secret`, …, gated by
`client.capabilities {server_requests:true}`) are the older `tui_gateway` path [D:
`programmatic-integration.md` L141-154]; the ACP bridge uses the events above and never calls
`client.capabilities` [S: grep of `acp_adapter/`]. Sudo/secret prompts stay native, unanswerable remotely
[S: `session_pending_controls.py` L1-4].

## 4. ACP (`hermes acp`)

- Needs the `[acp]` extra (`agent-client-protocol==0.9.0`) [S: `pyproject.toml` L450]. `hermes acp --check`
  verifies it, `--setup` runs provider setup, `--version` [D: `programmatic-integration.md` L29-33;
  S: `acp_adapter/entry.py` L94-104]. Stdout is JSON-RPC only, logs on stderr [D: `acp-internals.md` L33].
  ACP stdio framing: newline-delimited, no embedded newlines; the client launches the agent
  [D: <https://agentclientprotocol.com/protocol/transports>].
- **It is a gateway viewer**: `HermesACPAgent()` returns `GatewayACPAgent`, which dials the gateway with
  `connect_gateway()` (ensuring, i.e. possibly starting, an idle-exit gateway) [S: `acp_adapter/server.py`
  L284-288; `gateway_server.py` L155-177; `hermes_cli/gateway_client.py` L357-361].
- `initialize` → `agentCapabilities {loadSession:true, promptCapabilities{image:true},
  sessionCapabilities{fork, list, resume}}`, `agentInfo {name:"hermes-agent", version}`, `authMethods`
  (always includes terminal setup `hermes-setup`) [S: `gateway_server.py` L140-150; D: `acp-internals.md`
  L176]. Protocol version 1 [D: <https://agentclientprotocol.com/protocol/initialization>].
- Methods on the wire: `session/new`, `session/load`, `session/resume`, `session/fork`, `session/list`,
  `session/prompt`, `session/cancel` (notification), `session/set_model`, `session/set_mode`,
  `session/set_config_option`; agent→client `session/update` and `session/request_permission`
  [S: method names in `tests/acp_adapter/`, `tests/fakes/providers/fake_acp_agent.py`].
- `session/new {cwd, mcpServers}` → gateway `session.create(source:"acp", editor:{edit_approval_policy:"ask"})`
  [S: L271-294]. `session/load|resume {sessionId, cwd}` → gateway `session.resume`, replays history as
  `session/update` before answering, then raises cards for prompts already pending [S: L348-396].
  **If `cwd` differs from the session's cwd, the bridge moves the session's workspace** (a `workspace`
  mutation) [S: L360-361, L397-408]: always pass the session's own cwd.
- `session/list` lists **only ACP-source sessions** (`SessionQuery(sources=("acp",))`), 50 per page
  [S: `acp_adapter/catalog.py` L15-28; `gateway_server.py` L645-654]. CLI/TUI sessions are invisible here.
- `session/prompt` → `prompt.submit`, waits for that admission's `message.complete`; `stopReason` `end_turn`,
  or `cancelled`; a failed turn is a JSON-RPC error `admitted_turn_failed` [S: L656-739].
  `session/cancel` → `prompt.cancel` / `session.interrupt` of **its own** admission only ("another surface's
  running turn is not ours to interrupt") [S: L422-457].
- Events projected to `session/update`: `message.delta` → `agent_message_chunk`; `tool.start` /
  `tool.complete` → `tool_call` / `tool_call_update`; `reasoning.delta` → thought chunks; `todo.updated` →
  plan; title → `session_info_update`; usage → `usage_update` [S: L973-1027, L1124-1139; D: `acp-internals.md`
  L83-97]. Projection applies to every event of a held session, so a load of a session another viewer drives
  would also stream that viewer's turns [N].
- Approvals: `session/request_permission` with options `allow_once` (→ once), `allow_session` (kind
  `allow_always`, → session), `allow_always` (→ always), `deny` (kind `reject_once`), `deny_always` (kind
  `reject_always`, → deny); only choices the prompt offers are listed [S: `acp_adapter/permissions.py` L17-51;
  `gateway_server.py` L1191-1222]. The tool call in the card: `toolCallId:"perm-check-<n>"`, `kind:"execute"`,
  `rawInput:{command, description}` [S: L54-65]. A `cancelled` outcome is **not** a denial (the prompt stays
  answerable elsewhere) [S: L1209-1213]. Clarify: options `choice-<i>` (name = choice text) plus `skip`;
  toolCallId `clarify-<prompt_id>`, `rawInput:{question, choices}`; free text only via form elicitation
  (`elicitation/create`) when the client advertises it [S: `acp_adapter/elicitation.py` L13-14, L55-72;
  `gateway_server.py` L1160-1189].
- ACP request/response shapes (spec): permission response
  `{"outcome":{"outcome":"selected","optionId":"allow_once"}}` or `{"outcome":{"outcome":"cancelled"}}`;
  `stopReason` ∈ `end_turn, max_tokens, max_turn_requests, refusal, cancelled`; tool status
  `pending, in_progress, completed, cancelled` (Hermes also uses `failed` [D: `acp-internals.md` L93-97])
  [D: <https://agentclientprotocol.com/protocol/tool-calls>, <https://agentclientprotocol.com/protocol/prompt-turn>].

## 5. Terminal driving (tmux)

Needed only if agentd does not speak the gateway protocol. Classic CLI (prompt_toolkit), from source:
- Prompt: type text, `Enter` sends; `Alt+Enter`/`Ctrl+J` newline [D: `user-guide/cli.md` L264-268]. Use
  `send-keys -l '<text>'` then `send-keys Enter` [N: as for Claude].
- Interrupt: `Ctrl+C` on an empty prompt (first press clears a draft; double press within 2 s exits)
  [D: L274; S: `hermes_cli/cli_tui_mixin.py` L1917]. tmux: `send-keys C-c` [N]. Typing while busy redirects
  the turn by default (`busy_input_mode: interrupt`) [D: L460-485].
- Approval panel "⚠️  Dangerous Command", hint "↑/↓ to select, Enter to confirm"; digit keys `1`..`9`,`0`
  select choice 1..10 **at once**; choice order `once, session, always, deny` (`once, deny` when restricted;
  `view` appended for commands > 70 chars) [S: `cli_tui_mixin.py` L1274-1279, L2032-2034;
  `cli_modal_mixin.py` L1115-1128; `locales/en.yaml` L2232, L2280].
- Clarify panel: ↑/↓, digits select item, `Space` toggles in multi-select, `Tab`/`Shift+Tab` move between
  batch questions [S: `cli_tui_mixin.py` L1972-1995].
- Busy markers (English): composer placeholder `msg=interrupt · /queue · /bg · /steer · Ctrl+C cancel`
  (classic layout) or `type to redirect this turn · Tab queues it for after` (modern layout); modern status
  line right side `enter interrupt · tab queue · ctrl+c stop` [S: `locales/en.yaml` L1848-1850, L2302;
  D: `cli.md` L207]. Idle marker not identified [N]. Strings are localised (`locales/*.yaml`).
- Exit: `Ctrl+D` on an empty prompt leaves a running turn to finish in the gateway [D: `cli.md` L278].
- Ink TUI (`hermes --tui`): approvals are modal panels, numbers select; queue is the default busy mode
  [D: `user-guide/tui.md` L58, L115-118]. Key details not traced [N].
- Mapping a tmux pane to a session id: `hermes --resume <id>` puts the id in argv; a fresh `hermes` does not
  (no `--session-id` flag in `reference/cli-commands.md` L23-39) [D]. The gateway's live list is the better map.

## 6. Mapping onto agentd

| agentd need | Gateway path (recommended) | ACP path |
|---|---|---|
| discover (id, title, cwd, timestamp) | `session.list` `stored` + `live`, `picker:true`: `session_id`, `title` (fallback `preview`), `cwd`, `last_active_at` (fallback `started_at`) | `session/list`: ACP sessions only (`sessionId, cwd, title, updatedAt`) |
| liveness | in agentd's own subscriptions → `hosted`; in `live` list otherwise → `terminal` (any other viewer: CLI, TUI, Desktop, a bot chat); else `ended`; no gateway → all `ended` | only for sessions agentd loaded |
| status | `running` → busy; open `prompts` / `approval.request` without `*.settled` → awaiting; else idle | from `session/prompt` in flight and pending permission requests |
| follow | `session.transcript` oldest-cursor poll (no attach); or `session.resume` + events for live text | `session/load` replay + `session/update` |
| user_prompt | transcript `role:"user"` row; live: `session.info.pending` row turning `started` (`text`) | `user_message_chunk` on replay; live typed prompts of other viewers not projected [N] |
| text_delta | transcript `role:"assistant"` `text`; live `message.delta.text` | `agent_message_chunk` |
| tool_start / tool_end | `tool` rows (name, context, args, tool_call_id; no output); live `tool.start` / `tool.complete` (`summary`, `result_text`, `duration_s`) | `tool_call` / `tool_call_update` |
| task_progress | `todo.updated` `{todos, revision}` (todo item shape [N]) | `plan` |
| permission_request / result | `approval.request` → `toolName:"terminal"`, detail = `command`, options from `choices`; `approval.respond`; `approval.settled` → permission_result (who answered [N]) | `session/request_permission` / response |
| user_question / question_answer | `clarify.request` → one question; `clarify.respond` (multi-select: JSON array string) | permission card with `choice-<i>` options |
| result | `message.complete` (`status`, `usage`, `text`, `error`) | `session/prompt` response `stopReason`, `usage` |
| error | `error {message}`; `message.complete.status:"error"` | JSON-RPC error |
| host: start | `session.create` + `session.resume` + `prompt.submit` | `session/new` + `session/prompt` |
| resume | `session.resume` of a stored id (adopts it) | `session/load` |
| fork | `session.mutate` branch [N shape] | `session/fork` |
| interrupt | `session.interrupt {execution_generation}` (any viewer's turn [N: authorisation]) | `session/cancel` (own admission only) |
| prompt into a terminal session | `prompt.submit` on the shared live session (arrives as the user's words; busy-input policy applies) | `session/load` it, then `session/prompt` [N] |

Event mapping notes: the approval `prompt_id` is the natural `toolUseId` for agentd's
`/permission-response`; `execution_generation` must be kept with it. agentd's hosted approval timeout
(30 min) cannot exceed Hermes' `approvals.timeout` (300 s default, then deny).

## 7. Unknown / unverified

1. Nothing was run: no frame, ticket or event here was observed. All shapes are from docs and the generated
   contract at `main@0f602c5f`; v0.23.3 may differ.
2. Whether an interactive ticket from the control socket may `session.resume`, `prompt.submit`,
   `session.interrupt` and `approval.respond` on a session a terminal CLI created (docs say verified operators
   of the profile may attach [D: `gateway-local-sessions.md` L52-60]; not traced for every method).
3. Whether `prompt.submit`/`approval.respond` require this connection to be subscribed (`session.resume`)
   first (the ACP bridge always resumes first; the clarify docs say the viewer must be subscribed).
4. Whether a gateway started by agentd (`attach --start`, or `hermes acp`) starts the owner's messaging
   adapters, and whether such a gateway then never idle-exits.
5. `session.mutate` (branch) wire shape; `reasoning.delta`, `todo` item, `Usage` field meanings; the full
   `session-ticket` reply.
6. How `live` treats a session whose only viewer is a terminal CLI that exited mid-turn (`Ctrl+D` leaves the
   turn running: listed as live and running until it ends? [N]).
7. ACP `session/load` of a CLI-created session: authorisation, and whether the other viewer's turns and typed
   prompts reach the ACP client as `session/update`.
8. Ink TUI keys and both UIs' idle marker; locale-dependent strings.
9. Which events identify who answered an approval (`approval.settled` payload beyond `prompt_id`,
   `execution_generation`).
10. Multiple profiles: one gateway per profile home (or a multiplexer for the root); agentd would see only the
    profile it resolves (default `~/.hermes`, or `HERMES_HOME`) [D: `session-storage.md` L16-41].
11. ACP methods `session/list|resume|fork` are "unstable" ACP (`use_unstable_protocol=True` [S:
    `acp_adapter/entry.py` L213]); their spec pages give no examples.

## 8. Options for the owner (decisions needed)

| | A. Gateway WebSocket | B. ACP subprocess | C. SQLite read + tmux |
|---|---|---|---|
| Sees CLI/TUI sessions | yes (list, transcript, live) | no (ACP sessions only) | yes, read-only |
| Drives terminal sessions | yes, as a shared viewer (no fork) | in theory via `session/load` [N] | tmux keys only |
| Approvals from the phone | yes, for every session, in parallel with the terminal panel | own sessions (and loaded ones) | tmux digits only |
| New code in agentd | RFC 6455 client on stdlib (`net/http` 101 upgrade + masked frames, ping/pong, close, fragmentation; ~300 lines) + control-socket client; or spawn `hermes gateway attach --json` per connection | NDJSON JSON-RPC client over stdio (reusable for other ACP agents [N]) | SQLite needs a dependency (e.g. a pure-Go driver) or the `sqlite3` CLI; undocumented columns |
| Protocol stability | large, fast-moving contract (generations, epochs, admissions) | ACP is a public spec; Hermes keeps the bridge | internal schema (v31), worst |
| Side effects | may start a gateway (`--start`); without it, discovery is empty when none runs | `hermes acp` always ensures a gateway | none (WAL sidecars may appear [D: `session-storage.md` L327-330]) |

Recommendation [N]: **A**, read-only first (attach without `--start`, `session.list` + `session.transcript`
polling, liveness from `live`), then hosting and phone approvals over the same connection. Owner decisions:
WebSocket code in-tree vs a dependency; whether agentd may start a gateway (`--start`, messaging side
effects); whether agentd may prompt or approve in a terminal-owned session (S8 forbids forks, and this is
not a fork); a new `drive` value for it (e.g. `gateway`; public API); the `source` agentd's hosted sessions use
(`cli` visible in the owner's pickers vs `tool` hidden).

## Implementation (agentd `internal/hermes`, 2026-11-23)

**Experimental, untested against the real tool.** Written from this document only; Hermes was not installed and was
not installed for it. Tests run against fixtures written from §3 (`testdata/hermes/`, "from docs, not captured") and a
fake gateway (`internal/testutil/fakehermes`: control socket, ticketed WebSocket attach, the JSON-RPC methods and
events of §3, with its own server-side WebSocket framing), so they show that agentd and this reading of the protocol
agree, not that Hermes does. Path **A** of §8 (gateway WebSocket), with the provisional answers recorded in
`docs/decisions.md`.

| Part | What agentd does | Section |
| --- | --- | --- |
| Activation | Registered only when `hermes` (`--hermes-bin`) is on PATH or the profile directory (`--hermes-home`, `$HERMES_HOME`, `~/.hermes`) exists; otherwise `hermes` is a planned name (501, like Codex and opencode where absent). Every session and `/info` carry `experimental: true`. `state.db` is never read (SQLite; stdlib only). One profile only (§7.10). | §1, §3.2 |
| Connecting | Control socket first, no Python started: `<home>/gateway.sock`, then the target of `<home>/gateway.sock.path` (0600 regular file owned by the user, target `…/hermes-gw-*/control.sock` in a 0700 directory, a socket owned by the user); `resolve-profile` with the canonical home, `session-ticket` (purpose `interactive`, `restart_wait` `refuse`), profile and instance ids checked. Only when a socket was there and failed: `hermes gateway attach --json` without `--start`. Then a stdlib RFC 6455 client (`ws.go`: loopback `ws://` only, no `Origin`, subprotocols `[hermes-gateway-v1, hermes-gateway-ticket.<ticket>]`, the server must select `hermes-gateway-v1`, masked client frames, fragments, ping/pong, close, 8 MiB per message), `runtime.describe` first. One connection, kept while it lives; after a failure the next attempt waits 5 s. Tickets, the subprotocol list and the CLI's stdout are never logged or put into errors. | §3.1 |
| Starting a gateway (decision, provisional) | Never by default: a new prompt without a gateway answers 409 ("start hermes in a terminal"). With `--hermes-start-gateway`, a new prompt runs `hermes gateway attach --json --start`; listing never starts one. | §1.3, §3.1a |
| Discover / Lookup | `session.list` `live` (once per second, `picker:true`) and `stored` (`picker:true`, 200 per page, cursor, at most 1 000, rows keyed by `session_id` because pages may repeat). Title, else the preview, else "Hermes session"; cwd; updated `last_active_at` (else `started_at`, epoch float seconds). An id outside the listing is looked up with a one-row `session.transcript`. Ids that are not valid agentd ids (cron ids with a `.`) are skipped. Without a gateway nothing is listed. | §3.2, §3.3 |
| Liveness (decision, provisional) | Attached by agentd on the current connection: `hosted` (drive hosted, approvals and questions on the phone, abort). In the live list otherwise: `terminal` (any other client: CLI, TUI, Desktop, a bot chat). Else `ended` (drive none, resumable). Busy from the live row's `running`, awaiting while the broker holds a prompt. No new liveness or drive value. | §6 |
| Follow / History / Raw | `session.transcript` `order:"oldest"`, 500 rows per page, read until a page is empty, the cursor kept for the next poll; `reset:true` reads from the start again, skips the rows already shown (by `row_id`) and notifies. Rows: `user` → `user_prompt` (opens a turn, closes the one before), `assistant` → `text_delta` (whole rows, no tokens), `tool` → `tool_start` + `tool_end` (summary from args or the 80-character context, output only where the row has content), `compaction` row → notification, `system` dropped. The last turn closes when the live list shows the session not running on two polls in a row; its `result` takes status, error and token usage from the `message.complete` agentd saw when it is attached. History and Raw read the whole transcript (at most 40 pages). | §3.4 |
| Hosting | New: `session.create {request_id: agentd-…, source: "cli", cwd, model?, client:{name:"agentd"} (only when described)}`, then `session.resume {omit_messages:true}` unless the answer already carries a subscription, then `prompt.submit {session_id, text, submission_id}`. Ended: `session.resume` (adopts it), then `prompt.submit`. Hosted: `prompt.submit` (Hermes' busy-input policy applies while a turn runs). Model only for new sessions. Fork: 501 (`session.mutate` shape unknown). Interrupt: `session.interrupt {execution_generation}` with the latest generation from the snapshot, the receipt or events; `stale_generation` → 409. Idle for `--hosted-idle` with no turn and nothing on the phone: `session.detach`. On shutdown every attachment is detached (a running turn goes on in the gateway). After a reconnect every attachment is resumed again. | §3.5, §3.6 |
| Events | Only of attached sessions: frames with `seq` at or below the last one of the same `replay_epoch` are dropped; `session.replay_gap` resumes again; `message.start`/`message.complete` refresh the live state; server-to-client requests are answered `-32601` (agentd never sends `client.capabilities`). | §3.5 |
| Approvals | `approval.request` (and the snapshot's `prompts`) → `permission_request`: tool `terminal` with `command` (or `edit` with the edit object), description; "always allow" offered when the choices include `session`, and answered as **`session`**, never `always` (which writes a permanent allowlist entry into `config.yaml`); allow → `once`, deny → `deny`, a choice not offered → `deny`. `approval.respond {session_id, execution_generation, prompt_id, choice}`. `approval.settled` (the terminal's panel answered first, or Hermes' own 300 s timeout denied) closes the phone's card (`expired`). Unanswered after `--approval-timeout`: `deny`. | §3.7 |
| Questions | `clarify.request` → one `user_question` (question, choices as options, multi-select); the answer text goes back as is, a multi-select one as a JSON array string of the labels (the phone joins them with commas); `clarify.respond`. Unanswered after `--approval-timeout`: an empty answer (skipped). Sudo and secret prompts are left to Hermes' own clients. | §3.7 |
| Terminal driving | tmux, classic CLI only (the Ink TUI's keys are not documented): the CLI process is found by `hermes --resume <id>` in its argv, or as the only bare CLI in the session's directory when exactly one held session is there (also as `python3 …/bin/hermes`). Only between turns (an approval panel's digit keys would answer it): text as `send-keys -l` then Enter. Interrupt: one `C-c`, only while the session runs (a second press within 2 s exits the CLI); another interrupt to the same pane within 3 s is refused with 409, and the listing is read again after it. Force, fork or `drive: hosted` on a `terminal` session: 409 `session_live` (S8). | §5 |

Not implemented, on purpose: ACP (`hermes acp`, path B) and SQLite reads (path C); live token deltas
(`message.delta`), `reasoning.delta`, `todo.updated` (task progress), `session.usage` and `status.update` on the
phone; forks; `prompt.cancel`, `session.steer`, unknown-admission resolution; named profiles; subagent transcripts as
S11 agents; prompting, approving or interrupting a `terminal` session through the gateway (possible, since it is not a
fork, but an owner decision). All items of §7 still apply; the first ones to check with a real Hermes are 1, 2, 3, 4
and 6, and whether `session.create` subscribes the connection.
