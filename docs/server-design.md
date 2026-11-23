# agentd: design

A single Go binary that replaces even-terminal (v0.10.4) for the Even app and Remote Agents, and fixes what
even-terminal cannot do: follow and drive coding-agent sessions that are already running in a terminal.
Owner decisions: `docs/decisions.md` (S1-S5). Protocol reference (the compatibility contract):
`/home/jason/Projects/NothingEven/nothingeven/docs/specs/even-terminal-api.md`.

## Hard rules

- **Clean room**: never read or copy files under `/usr/lib/node_modules/@evenrealities/even-terminal/` (README
  excepted). Implement from the API reference, this document and observed wire behaviour.
- **Compatibility**: every route, field, SSE framing detail and error shape in the API reference keeps working
  for existing clients (the Even app, Remote Agents). Extensions only add fields or routes. Current
  extensions: `liveness`/`drive`/`canApprove` on sessions, `drive`/`force`/`fork` on `/prompt`, `toolUseId` on
  `/permission-response` and `/question-response` (409 `request_not_pending` when it names no pending request
  or several are pending without it) and on `permission_result`/`question_answer`, decision `expired`,
  `server` in `/info` (with `server.providers`, what this server knows and runs), and `/sessions` `limit` capped at 500.
- **Same token, same port**: token from `~/.even-terminal/config.json` (`token`), env `BRIDGE_TOKEN` wins;
  port `config.port` or 3456. Never print the token in logs; redact `?token=` in logged URLs.
- **Never break the owner's running sessions**: never resume, write to, or signal a session that is live in a
  terminal unless the owner asked (explicit `force`/`fork`). Hooks fail open.
- **Go stdlib only** unless a dependency is clearly needed (ask first: it is an owner decision). Go 1.27.
- **Machine rules**: `go build`/`go test` through `MEM=5 ~/.cache/amtest/heavy.sh timeout 1800 ...`, targeted
  packages (`go test ./internal/x/...`), never two heavy jobs at once.

## Layout (`server/`, module `net.prototux/agentd`)

```
cmd/agentd/          main: serve | claude | pi | hooks install|uninstall|status | pair | version
internal/config      even-terminal config + own config (~/.config/agentd/config.json), flags
internal/api         HTTP routes, auth, error shapes, SSE, pairing URL, provider guard
internal/hub         session registry, per-session ring buffer (500 msgs, monotonic ids), subscribers
internal/event       the message vocabulary (status, user_prompt, text_delta, ...), JSON encoding
internal/provider    Adapter interface + registry
internal/claude      Claude Code: transcript discovery/tail/parse, hosted headless process, liveness
internal/pi          pi: session files, hosted rpc process, liveness
internal/codex       Codex (EXPERIMENTAL, from docs only): rollouts, writer-lock liveness, hosted app-server
internal/opencode    opencode V2 (EXPERIMENTAL, from docs only): its HTTP server (shared service or own), durable log
internal/hermes      Hermes Agent (EXPERIMENTAL, from docs only): its gateway (control socket, WebSocket JSON-RPC)
internal/hooks       hook receiver (loopback + secret), pending approvals, settings.json install/uninstall
internal/inject      tmux send-keys, Claude cross-session inbox socket, Stop-hook message queue
internal/procscan    /proc scan: agent processes, their cwd, tty, tmux pane
testdata/            captured transcripts and stream-json/rpc samples (anonymised)
```

## Sessions

Every session has: `id`, `provider` (`claude`, `pi`; `claude-sync` accepted as an alias of `claude`),
`cwd`, `title`, `timestamp` (last activity), and two new fields:

- `liveness`: `hosted` (agentd runs it), `terminal` (live in a terminal; known by hooks or process scan),
  `ended` (no live process), `unknown`.
- `drive`: how the app can send to it: `hosted`, `tmux`, `inbox`, `stophook`, `none` (watch only), plus
  `canApprove` (hooks active for it).

`status` keeps its meaning (`idle|busy|awaiting`), now real for terminal sessions too (from hooks and the
transcript tail).

### Following (read-only, any session)

- Claude: `~/.claude/projects/<dir>/<sessionId>.jsonl`. Discovery lists files by mtime; title from the first
  user prompt (or a summary record). Tail: poll stat (≈500 ms) and read appended lines; parse records into
  the vocabulary (user prompt, assistant text, tool_use → tool_start, tool_result → tool_end with summary
  and detail, TodoWrite → task_progress, result/usage where present). Partial streaming is not in transcripts:
  text arrives per message, not per token; that is fine.
- pi: `~/.pi/agent/sessions/<dir>/*` per `docs/session-format.md` of the pi package (MIT; reading its docs is fine).
- Following starts when a client opens `/events` or `/messages` for the session and stops when the last
  subscriber leaves (plus a grace period), so idle sessions cost nothing.

### Subagents and workflow runs (S11, Claude only)

- Source: the files of `server-protocols.md` §6b. One tracker per watched session lists them (newest 256
  agents, 64 runs) and folds each transcript incrementally into a summary (state, tool count, latest action,
  context tokens), never holding records. A workflow agent is done at its journal `result`, an Agent tool
  subagent at a final `end_turn` answer; the run's summary file, once written, gives names, phases and counts.
  An Agent tool subagent that stops without a final answer ends at the parent transcript's task notification for
  it (`<task-id>` = agent id; `completed` → done, `failed`/`killed`/`stopped` → failed), unless it wrote again after
  (resumed). A run with no summary ends at its Workflow call's notification (task id from the launch result's
  `toolUseResult.runId`), with that status. An unfinished agent is `failed` when its run ended without its
  result, or when nothing moved for 45 min with no session process, 2 h with one; a journal-only agent or an
  empty run counts the journal's last write as its activity. A later `started` with the same journal `key` (a
  retried call) hides the earlier agent, and once the summary lists the run's agents the others (an earlier
  attempt's) are hidden; a summary older than the journal (a resumed run) is ignored except for the name.
- `GET /api/sessions/:id/agents` → `{sessionId, provider, agents:[Agent], workflows:[Workflow]}` (empty lists
  for pi). Agent: `id, kind (subagent|workflow), runId?, label, description?, agentType?, phase?, model?,
  state (running|done|failed), startedAt?, endedAt?, updatedAt?, lastAction?, toolCount, tokens?, toolUseId?`
  (`toolUseId` = the parent's Agent `tool_start.toolId`). Workflow: `runId, name?, summary?, phases
  [{title, detail?}], currentPhase?, agentsDone, agentsFailed, agentsTotal, status (the run's own, else
  running; interrupted when stale), startedAt?, endedAt?, durationMs?, tokens?, toolCalls?`.
- `/events?…&agents=1` adds `{"type":"agent_update","sessionId","agent":Agent}` and
  `{"type":"workflow_update","sessionId","workflow":Workflow}`. They are state, not messages: never in the ring
  buffer, no message id (the frame has an empty `id:` field, so an SSE reader does not give it the previous
  message's id), the current state of every agent and run on each connect (after the replay, with or without
  `needReplay`), then each change, at most one per agent per second. Clients without `agents=1` (the Even app)
  never see them, and ids, replay and eviction are unchanged for everyone.
- `/events` and `/messages` with `agentId=<id>` stream / page that agent's transcript in the usual vocabulary
  (own buffer of 5,000 messages and ids; the turn closes at the agent's end). `/messages?agentId=` adds
  `"truncated":true` when the buffer no longer holds the first message after `after`. Read-only: `prompt` and `interrupt` with an
  `agentId` answer 400. Unknown agent: 404 `Agent not found`.
- `permission_request` / `user_question` carry `agentId` and `agentLabel` (the agent's description, else its
  type) when the hook input has `agent_id`, or when a hosted request's tool call was streamed under a parent
  tool call that a subagent's meta file names.
- Lifecycle: trackers and agent streams start on demand and stop after the grace period like transcripts; an
  agent stream's buffer is dropped then (rebuilt with the same ids next time), so memory follows what is watched.

### Liveness

1. Hooks: `SessionStart` / `SessionEnd` (and every other hook call) mark a session `terminal` with its
   `transcript_path`, `cwd`, PID if derivable. Strongest signal.
2. Process scan: `claude`/`pi` processes, cwd, controlling tty, tmux pane (`tmux list-panes -a -F ...`).
   Match to sessions via hooks data, `--resume`/`--session-id` arguments, or cwd + most recently written
   transcript in that project dir.
3. Transcript mtime as a hint only.

### Driving

| Session | Prompt | Interrupt | Permission | Question |
|---|---|---|---|---|
| hosted claude | stream-json stdin of a long-lived `claude -p --input-format stream-json --output-format stream-json --include-partial-messages --verbose` | process control (verify mechanism) | PermissionRequest hook via `--settings` (or `--permission-prompt-tool`, verify) | permission-prompt tool `updatedInput` (verify) |
| terminal claude in tmux | `tmux send-keys` | `send-keys Escape` | global PermissionRequest hook | shown; answer via send-keys (verify feasibility) |
| terminal claude, inbox enabled | cross-session inbox socket | n/a | global hook | shown only |
| terminal claude, other | Stop-hook queue (delivered when the turn ends) | n/a | global hook | shown only |
| hosted pi | `pi --mode rpc` | rpc abort | per pi docs/extension | per pi docs |
| terminal pi in tmux | send-keys | Escape | n/a unless pi offers it | n/a |

`POST /prompt` with a `sessionId` that is `terminal` uses the best drive method; if `drive` is `none`, it
answers `409 {"error":"Session is running in a terminal and cannot be driven", "code":"session_live"}`. An
`ended` session is resumed as a hosted process (same id, Claude `--resume`). `fork:true` hosts a copy
(`--fork-session`, returns the new id); `force:true` resumes a session whose liveness is `unknown`, never a
`terminal` one (409 `session_live`, decision S8). Hosted permission requests and questions are denied after
`--approval-timeout` (30 min); hosted pi loads agentd's approval extension (`-e`) so `bash`/`write`/`edit` ask
the phone.

### Hooks

`agentd hooks install` merges HTTP hooks for SessionStart, SessionEnd, UserPromptSubmit, PreToolUse,
PostToolUse, PermissionRequest, Notification, Stop into `~/.claude/settings.json` (backup first, idempotent,
marked so uninstall removes only ours). URL `http://127.0.0.1:<port>/hooks/claude` with header
`X-Agentd-Hook: <secret>` (secret in `~/.config/agentd/hook-secret`, 0600; header value via env var per the
documented `allowedEnvVars` mechanism, or the literal secret if that is how the docs say it works). The receiver
accepts only loopback + secret. PermissionRequest waits for the phone up to a configured time (default 120 s,
hook timeout above that) then returns nothing so the terminal dialog appears. Stop returns `block` + queued
text only when a phone message is queued for that session.

## Security

Same auth as the reference (Bearer; `?token=` still accepted for existing clients, never logged). Binding like
even-terminal (`--lan`, `--tailscale`, `-i <if>`, plus `--listen <addr>`), default from the even-terminal
config's `network.mode`, loopback always. Optional `--tls-cert/--tls-key` or `--tls-self-signed` (prints the
SPKI pin for the app). No CORS unless `--allow-cors`. No tunnels.

## Testing

Go unit tests per package with fixtures in `testdata/`; an end-to-end test with a fake `claude` executable
(a Go test binary emitting scripted stream-json) so no real model is called; the Android `:api` module's
`LiveServerTest` (read-only) must pass against agentd. Real-CLI checks only in the protocol spike, with the
cheapest model and tiny prompts, never touching the owner's sessions or global settings.

## Known clients and what they rely on

- **NothingEven glasses app** (stated by its session, 2026-11-22): Bearer header only (no `?token=`, no CORS);
  `GET /api/info`, `GET /api/sessions` items `{id,title,timestamp,cwd,provider,status}`, `GET /api/status`,
  `POST /api/prompt` → 202 `{ok,sessionId,provider}`, `POST /api/permission-response {sessionId,decision}`,
  `POST /api/question-response {sessionId,answer}`, `POST /api/interrupt`, `GET /api/sessions/:id/history`;
  SSE `/api/events?sessionId&needReplay=true` with SSE `id` = monotonic message id, `:` comments as heartbeat
  (45 s of silence = dead), the 14 event types and field names exactly as in the API reference §4. Accepts both
  error shapes; 401 = re-pair. It will treat sessions with `status idle` + `/status` "Session not found" as
  read-only, so agentd's new `liveness`/`drive` fields are what can later unlock real attach for it.
- **Remote Agents** (this repo, `api/` and `app/`): the same, plus `/messages`, `?provider=` on every call,
  and the agentd extensions.
