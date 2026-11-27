# agentd decisions

Owner decisions (S1-S11) and implementation choices, carried over from the Remote Agents monorepo where agentd
started (2026-11-22). Paths like `server/...` refer to this repository root.

## Server (agentd), owner decisions 2026-11-22

Trigger: even-terminal cannot see Claude Code sessions it did not start, reports them `idle`, and a prompt to
one starts a second Claude process resuming the same transcript (a fork; observed with session bd72f82f).

| # | Topic | Decision |
|---|---|---|
| S1 | Approach | Own server in Go, single binary, **drop-in replacement** for even-terminal: same API, port 3456, same token (read from `~/.even-terminal/config.json`). Tested side by side on 3457 first; even-terminal is stopped only with the owner's go-ahead. |
| S2 | Hooks | Install HTTP hooks in the global `~/.claude/settings.json`, **fail-open** (server down or phone silent → Claude Code behaves as today), via `agentd hooks install|uninstall` with a backup. |
| S3 | Prompts into terminal sessions | All three: tmux (wrapper `agentd claude|pi` starts the agent in tmux), Claude Code's cross-session inbox socket, and Stop-hook delivery of queued messages. |
| S4 | Agents in v1 | Claude Code and pi. Adapter interface ready for Codex, opencode, Hermes (not installed, untestable). |
| S5 | Provenance | Written from `even-terminal-api.md` and observed wire behaviour only; no even-terminal code read or copied. |

## agentd core (step 1), implementation choices (2026-11-22)

Follow-only: discovery, liveness, transcript tail and the full even-terminal API surface; no hooks, hosting or
injection yet. Built on the spike findings (`server-protocols.md`), which correct the design where they differ.

- **Layout**: `server/` module `net.prototux/agentd`, Go 1.27, stdlib only. Packages as in the design plus
  `internal/jsonl` (tail of files being appended to: complete lines only, partial last line buffered,
  truncation restarts). `internal/procscan` reads `/proc` (argv, cwd, start time); helpers whose `comm` is
  `claude` (ugrep) are excluded by matching argv, and pi is found as `node …/pi`.
- **Adapter interface** (`internal/provider`): Discover, Lookup, Follow (a `Follower` with `Poll`), History, Raw,
  Info, Prompt, Interrupt, Permission, Question. The registry maps `claude-sync` to `claude` and knows `codex` as
  accepted-but-unsupported. A lookup tries the provider the client named first, then the others.
- **Liveness, Claude**: the session registry `~/.claude/sessions/<pid>.json` first (status `busy|idle|waiting`
  → `busy|idle|awaiting`), validated by pid + `procStart` against `/proc/<pid>/stat` field 22 so stale files
  after a crash do not count. Fallback for claude processes the registry does not list: `--resume`/`--session-id`
  argument, else cwd → newest transcript of that project (busy if written in the last 30 s). pi: `/proc` only
  (`--session` argument or cwd → newest session file); busy when the last entry is a prompt, a tool result or a
  tool call.
- **drive** is `none` and `canApprove` false for every session in this step. `POST /prompt` to a terminal session
  answers 409 `session_live`, also with `force`/`fork` (never fork until the owner decides how); every other
  driving call answers 501 `driving not implemented yet` after the usual 400/404 checks.
- **Buffer**: ids are one monotonic counter per session (changed in the review fixes below; first one counter
  for all sessions). 500 messages
  per session, but the start of a turn in progress is kept (up to 2 500) so a client joining mid-turn sees it.
  A subscriber more than 1 024 messages behind is dropped; it reconnects and replays.
- **Following**: the first `/events` or `/messages` of a session parses its whole transcript into the buffer
  (the last 500 messages stay), then polls every 500 ms; it stops 60 s after the last watcher, and the follower
  (file offset and parser state) is kept so a session is never replayed twice under new ids.
- **Turns from transcripts**: a prompt opens a turn; `turn_duration` (TUI), an interrupt, the next prompt, or the
  registry saying idle for two polls without new lines closes it (-p sessions write no turn marker). Turn end is a
  synthesized `result` (text = last assistant text block, tokens counted once per `message.id`, no cost:
  transcripts carry none) then `status idle`. The registry also turns busy periods without a prompt (compaction,
  a peer message) into status events. Peer messages, Stop-hook feedback and background-task notices are shown as
  `notification`s; slash commands as their `/name args` prompt; `<local-command-…>` output is skipped.
  `running_stats` every 10 s while a followed turn runs. `task_progress` from TodoWrite (older Claude Code) and
  TaskCreate/TaskUpdate (input shapes not verified yet).
- **/sessions** merges all providers newest first, limit 10 by default (applied after the merge), and adds
  `liveness`, `drive`, `canApprove`. Titles: Claude's `ai-title`, else the first prompt cut to 64 characters
  (as even-terminal); pi's `session_info` name, else the first prompt.
- **/info**: account from `~/.claude.json` `oauthAccount` (`organizationType` without `claude_` as
  `subscriptionType`); `model` and `version` are the last used, read from the newest transcripts (even-terminal
  0.10.4 reports the Claude Code version as `version`, observed). `extra.expose`: `off` (LAN), `tailscale`,
  `other` (interface or address). Added `server: {name: "agentd", version}`.
- **Observed even-terminal shapes kept**: `/messages` for an unknown session answers 200 with `provider: null`;
  `/sessions/:id/history` answers `{"history":[]}` for an unknown id and its `limit` counts entries (user and
  assistant text blocks), capped at 10; error texts `Missing 'sessionId'`, `Missing 'text' field`,
  `Missing 'sessionId' query parameter`, `Session not found`, `Unsupported provider "x". Supported providers: …`.
  Changed: an unknown `/api` route answers JSON 404 instead of an HTML page; `/update-check` makes no network call
  (`newestVersion` and `updateAvailable` null).
- **codex**: `/sessions?provider=codex` answers 200 `{sessions:[], error}` (even-terminal's failure shape),
  `/info?provider=codex` 501 `{"error":{"code":"provider_unsupported",…}}`, every other route 501.
- **Config**: token `BRIDGE_TOKEN` > config `token`; agentd refuses to start without one (even-terminal would make
  a per-process token nobody can read). Port flag > `PORT` > config > 3456. Network mode from flags
  (`--lan`, `--tailscale`, `-i/--interface/--if`, `--listen`, `--loopback`, mutually exclusive) or the config;
  config `expose` mode serves loopback only (no tunnels). Loopback is always served.
- **Not in this step**: hooks, hosted processes, inbox/tmux/Stop-hook delivery, TLS flags, agentd's own config
  file, tmux pane detection.

## agentd driving (step 2), implementation choices (2026-11-22)

Hosting, hooks and terminal delivery, on the formats verified in `server-protocols.md`. Choices marked
**(owner)** settle an open spike question provisionally and are easy to change.

- **Packages**: `internal/approval` (pending permissions and questions, shared by hosted processes and the hook
  receiver; the design had them in `hooks`), `internal/hooks` (receiver, relay, settings installer),
  `internal/inject` (tmux, inbox, Stop-hook queue), `internal/ids`, `internal/testutil/fake{claude,pi}`
  (scripted agents; a test binary re-executes itself as one, so no model runs in tests).
- **Hook transport (owner)**: every hook is a command hook, `'<agentd>' hooks relay --port N --timeout S`.
  SessionStart cannot be an HTTP hook, and the relay reads the secret from `~/.config/agentd/hook-secret`
  (0600, created by `hooks install` or `serve`; a file others can read is refused), so the secret is not in the
  0644 settings.json and terminals need no environment variable. The relay always exits 0 (fail open). Our
  entries are recognised by a command hook running `<…agentd…> hooks relay`; install replaces them
  (idempotent), uninstall removes only them, the file keeps its key order and indentation and is backed up to
  `settings.json.agentd-backup-<UTC time>` before any change. The settings path defaults to
  `~/.claude/settings.json` and `--settings` overrides it. Receiver: `/hooks/claude` on the API port, loopback
  peers with the secret only, outside the token check.
- **Terminal permissions**: PermissionRequest waits for the phone up to `--hook-wait` (120 s; hook timeout
  wait + 15 s) while the terminal dialog stays usable; no phone answer, or Claude Code dropping the call → `{}`
  and a notification. Sessions agentd hosts get `{}` at once (their stdio host asks), so nothing is asked twice.
  `allowAlways` is offered only when Claude sent `permission_suggestions`, which go back as
  `updatedPermissions` (documented, not verified live). **(owner)** AskUserQuestion in hooked terminal sessions is
  answered from the phone (`updatedInput.answers`), as the spike verified. `canApprove` is true for a terminal
  session once it has called a hook (until SessionEnd).
- **Hosted Claude**: `claude -p --input-format stream-json --output-format stream-json --include-partial-messages
  --verbose --permission-prompt-tool stdio` plus `--session-id <new uuid>` / `--resume <id>` /
  `--resume <id> --fork-session`, `--model` when `/prompt` has `model`. One turn at a time: agentd queues later
  prompts (notification "Queued") and sends the next on `result`; interrupt is the `interrupt` control request
  and also drops the queue and cancels pending approvals. Hosted approvals are denied after
  `--approval-timeout` (S8, below). `costUsd` is the turn's increase of the cumulative `total_cost_usd`; `num_turns:0` task-notification
  results (stale background tasks after `--resume`) are ignored. The process runs in its own process group with
  the parent session's `CLAUDE*` session variables removed (agentd may be started from a Claude Code shell).
  An idle process is ended after `--hosted-idle` (30 min; 0 = never) by closing stdin, which also ends its
  background tasks; the next prompt resumes it. Shutdown closes stdin, then SIGTERMs the group after 5 s.
- **Ids**: a new session gets a random UUID; a fork's id comes from `system/init` (up to 60 s) and `/prompt`
  returns it. `force:true` never hosts a terminal session (S8, below); `fork:true` never
  touches the original.
- **No double display**: while a session is hosted its process output is the source and the transcript
  follower only advances its offset; when the process ends the follower catches up silently, and a follower
  created later for a session hosted in this run skips the backlog (the buffer already has it). Resuming loads
  the history into the buffer first.
- **Terminal delivery** (`drive`): tmux pane (found by walking the agent's parent pids to a `pane_pid`, any
  pane of the user's default tmux server), else the inbox socket (registry `messagingSocketPath` + peer token
  from `<pid>.<hash>.key`), else the Stop-hook queue (only while a turn runs, since an idle session's Stop hook
  does not fire), else `none` → 409 `session_live` as before. **(owner)** The inbox is used even though Claude
  sees the text as another session's message; tmux comes first because it delivers the user's words. A client
  can pick a method with the `drive` body field (agentd extension). tmux refuses while the session is
  `awaiting` (keys would answer the dialog); one line goes as `send-keys -l` + Enter, several lines as a
  bracketed paste (`paste-buffer -p`). Interrupt of a terminal session: Escape in its pane, else 409.
- **Errors**: 400 for "No permission pending", "No question pending", a decision not offered, a bad `cwd`; 409
  `session_live` for a method a live session does not offer.
- **pi**: `pi --mode rpc` with `--session-id <uuid>` (new), `--session <file>` (resume), `--fork <file>
  --session-id <uuid>` (fork); one prompt at a time, `abort`, `agent_settled` ends the turn (aborted →
  "Interrupted by user"). Extension dialogs go to the phone (confirm → permission, select/input/editor →
  question) within the dialog's timeout. **(owner)** agentd ships no approval extension, so hosted pi runs tools
  without asking, as pi does in a terminal.
- **Wrappers**: `agentd claude|pi [args]` creates a detached tmux session `agentd-<program>-<6 hex>` in the
  current directory running the agent directly (arguments unchanged, verified) and `exec`s `tmux attach`; inside
  tmux it just execs the agent. If a tmux server already runs, the session gets that server's environment, not
  the calling shell's (tmux behaviour).
- **Not in this step**: TLS flags, agentd's own config file, a pi approval extension, answering terminal
  questions by keys, Codex.

## agentd review fixes (2026-11-22)

Fixes from the security and correctness review of steps 1-2. Choices inside the agreed design; the ones marked
**(owner)** change wire behaviour additively and are easy to revert.

- **Request ids (owner)**: every pending permission/question has an id, its `toolUseId` (the agent's, the
  matching PreToolUse's for hook calls, or `agentd_<hex>`). `/permission-response` and `/question-response`
  accept an optional `toolUseId`; without it only a lone pending request of that kind is answered. Several
  pending, or an id no longer pending, answer `409 {"error", "code":"request_not_pending"}`. A request that
  ends unanswered publishes `permission_result` with decision `expired` (or `question_answer` with no
  answers); results carry `toolUseId`. The app sends the id from the sheet and the notification actions and
  matches results by it. Rejected: answering the newest (what clients show) without an id, since a stale tap
  would still reach a newer request. Also refused (409) without an id (2026-11-22, review of S8): a request
  that opened after another of the same session and kind ended unanswered less than 1 min ago (the card a
  legacy client may still show, a tap that crossed the timeout) or was answered less than 2 s ago (a repeated
  tap). Cost: a client that never sends ids waits up to a minute after an expiry or interrupt to answer the
  next request of that session from the phone.
- **Message ids per session**: the same transcript replays under the same ids after a restart, so clients see
  duplicates or a known id with other content (their reset signal), never a second copy under higher ids.
  Rejected: an epoch field in `/info` and messages (needs a client change for every client).
- **tmux delivery** is refused while the broker holds a request, while the hook receiver saw a PermissionRequest
  whose tool call has not finished, while the registry read without cache says waiting, and for sessions neither
  the registry nor the hooks report on. A pane counts only when the agent's controlling tty is the pane's and its
  process group is the foreground group. Text goes as `send-keys -l -- <text>` with a trailing `;` escaped.
- **Liveness without a registry**: every session of the directory written since an unnamed process started is
  live; only one process with one such session is an exact match (pid, pane, tmux). The rest are live with drive
  `none`, so `/prompt` answers 409 unless `force`.
- **Hook auth**: the relay never sends the secret; it signs `v1 <ts> <nonce> HMAC(secret, req…body)` and prints an
  answer only with a valid `X-Agentd-Reply` HMAC. The receiver refuses stale (±5 min) or replayed calls and calls
  with `Forwarded`/`X-Forwarded-For`/`X-Real-IP`. `hooks install` warns when agentd does not answer on the port.
- **Stop-hook queue**: entries expire after 30 min and are dropped on SessionEnd (notification "Not delivered");
  queueing without an explicit `drive` is refused when the registry says idle.
- **Hosted processes**: unregistered before `exited` closes; the idle timer marks closing under its lock;
  `WaitDelay` 5 s; `BRIDGE_TOKEN`, `PORT`, `EVEN_ALLOW_CORS` removed from their environment.
- **Bounds**: session ids must match `[A-Za-z0-9][A-Za-z0-9_-]{0,127}` (no glob patterns); `/history` reads from the
  end; SSE writes have a 30 s deadline; hub entries for unknown ids are forgotten with their last watcher.
- **settings.json**: written without HTML escaping, through symlinks, and not at all when the file changed
  between read and rename.
- **Open (owner)**: `/sessions` without `?provider=` still merges claude and pi; NothingEven never sends the
  parameter and was built against single-provider lists. Options: default to the configured provider (merged only
  with `?provider=all`), or keep the merge after checking NothingEven tolerates `provider:"pi"`.

## agentd after review, owner decisions 2026-11-22

| # | Topic | Decision |
|---|---|---|
| S6 | `/sessions` without `?provider=` | Merge Claude and pi by default, **configurable** (which providers the unfiltered list includes). `?provider=` still filters. |
| S7 | Terminal sessions | Keep all three: AskUserQuestion answered from the phone through the PermissionRequest hook; inbox delivery (after tmux); Stop-hook delivery (last). |
| S8 | Hosted safety | Permission requests and questions in hosted sessions are **denied after a timeout** (default 30 min, configurable); hosted pi loads an **approval extension** so tools ask the phone; `force:true` **never** hosts a session that is live in a terminal (409 `session_live`); the additive wire extensions (toolUseId, 409 `request_not_pending`, decision `expired`, per-session ids) are accepted. |
| S9 | Cutover | Now: install the hooks (with backup), stop even-terminal, run agentd on port 3456 as a systemd user service. |
| S10 | Defaults accepted | Hook secret through `agentd hooks relay` (0600 file, not in settings.json); refuse to start without a token; network mode `expose` refuses to start; `/info` unchanged; app skips the resume warning when even-terminal already hosts the session, no "force" button, shows when a terminal session's approvals can't reach the phone. |

### Implemented (2026-11-22)

- **S6**: `--session-providers` (comma list, default `claude,pi`; env `AGENTD_SESSION_PROVIDERS`, flag wins) sets
  what `/sessions` merges without `?provider=`. Names are checked at start against the served adapters (aliases
  allowed, `claude-sync` counts as `claude`); an unknown or planned one (`codex`) stops `agentd serve` with exit 2
  rather than giving a silently empty list. Rejected: checking per request (the error would reach the phone).
- **S8 timeout**: `--approval-timeout` (default `30m`, `0` = never) is a field of the approval request, not a
  context deadline, so a host can tell "timed out: deny" from "cancelled elsewhere: say nothing". On expiry the
  broker publishes `permission_result` decision `expired` (or an empty `question_answer`) and a notification
  "The phone did not answer within 30m, so the request was denied"; Claude gets a `can_use_tool` deny with that
  message, pi gets `confirmed:false` (other dialogs `cancelled:true`). Terminal hook waits keep `--hook-wait`.
- **S8 pi extension**: `server/internal/pi/approval-extension.ts`, embedded with `go:embed`, written to
  `~/.config/agentd/pi-approval.ts` (dir 0700, file 0600, temp file + rename, rewritten when the bytes differ)
  before every hosted pi start and passed with `-e`. Hook `tool_call` (pi `extensions.md`) on every tool
  except the read-only `read`, `grep`, `find`, `ls`, `tool_search` and `codemode` (its nested calls fire
  `tool_call` again): an allowlist, so MCP tools, extension tools and later built-ins ask too (review of S8;
  rejected: trusting MCP `readOnlyHint`, which pi says is not verified). `ctx.ui.confirm(<tool>, <command or
  path for bash/powershell/write/edit, else the input as JSON>, {signal})`; anything but a confirm blocks the
  call (`{block:true, reason}`), as does a missing UI. agentd reads the title back as the tool name and the
  message as `command`/`path` or the input, so the phone shows it like a Claude tool call. A hosted pi refuses
  to start when the file cannot be written, when the path is not absolute (no HOME), or when its folder belongs
  to another user (a looser mode is set back to 0700; a symlink in place of the file is replaced). Liveness: the
  extension sets status `agentd-approval` on `session_start`; agentd sends no prompt before it and ends a pi
  that has not sent it within 15 s, and ends a hosted pi on an `extension_error` from this extension (pi
  itself logs extension errors and goes on). Checked with real pi 1.5.0 and a scripted model: the marker
  arrives at startup, bash asks, read does not, an abort during the confirm raises no `extension_error`.
  Terminal pi (`agentd pi`) does not load it.
- **S8 force**: `provider.Hostable`: `terminal` is never hosted (409 `session_live` with or without force),
  `unknown` only with force, `ended`/`hosted` always. `fork` is unchanged. No adapter reports `unknown` yet.
- **S9**: `server/contrib/agentd.service` (user unit, `%h/.local/bin/agentd serve`, `Restart=on-failure`,
  `RestartPreventExitStatus=2` so a configuration error fails the unit instead of restarting forever,
  `After=network-online.target`, PATH with `~/.local/bin`, no flags or secrets); steps in `server/README.md`
  "Install as a service". Not installed.
- **Open**: S10 says network mode `expose` refuses to start; `config.Parse` still maps it to loopback.

## Cutover done (2026-11-22, 20:2x)

even-terminal stopped by the owner. agentd runs as the systemd user unit `agentd` (`~/.local/bin/agentd serve`,
interface enp0s3 + loopback, port 3456, token from `~/.even-terminal/config.json`). Hooks installed in
`~/.claude/settings.json` (backup `settings.json.agentd-backup-20261122T192636Z`; the owner's PreToolUse hook kept).
Verified: Remote Agents' live test on 10.0.2.15:3456; a real Claude TUI in tmux driven end to end (prompt in via
tmux, Bash permission request out through the hook, allow from the API, command ran, result emitted).
Rollback: `systemctl --user disable --now agentd`, `agentd hooks uninstall`, start `even-terminal` again.

## Subagents and workflows (owner decision S11, 2026-11-22)

Owner: show subagents and workflows (ultracode) with **live progress and full transcripts**. Implementation
choices (additive API, decided inside S11):
- Sources: `<session>/subagents/agent-<id>.jsonl` + `.meta.json` (agentType, description, toolUseId, model,
  workflowPhase); `<session>/subagents/workflows/<runId>/journal.jsonl` (launched / started{agentId,label,phase}
  / result) and its `agent-*.jsonl`; `<session>/workflows/<runId>.json` (name, summary, phases, status, totals).
  Hosted sessions write the same files, so one follower serves both.
- New event types `agent_update` and `workflow_update` are sent only to `/events` clients passing `agents=1`
  (the Even app never sees unknown types). `GET /api/sessions/:id/agents` lists them; `/events` and
  `/messages` with `agentId=` stream one agent's transcript in the usual vocabulary, read-only.
- `permission_request` / `user_question` from a subagent carry an optional `agentId` (and label when known).

Implemented in agentd (2026-11-22, server only; the app is a separate step). Choices made inside S11:
- Agent updates are a **separate channel**, not ring-buffer messages: state (latest wins), sent to `agents=1`
  clients as the full current state on connect and then per change, polled at most once a second per session
  (which coalesces a busy agent to one update per second). Rejected: buffering them with ids and filtering at
  write time, which would leave id gaps for the Even app and let one busy workflow evict the session's real
  messages from its 500-entry buffer. The SSE frame carries an empty `id:` field: by the SSE spec the last event id
  carries over to events without one, so a reader would otherwise give it the previous message's id.
- Agent transcripts are hub streams of their own (`<session>/<agent>` key, own ids), dropped with their
  buffer after the grace period; the tracker keeps a per-agent summary only, capped at 256 agents and 64 runs.
- State rules: workflow agent done at its journal `result`; Agent tool subagent done at a final `end_turn`
  answer; failed when its run ended without its result, or when the session has no process and nothing moved
  for 45 min (longer than a capped 30 min build). Revised after review (2026-11-22, see below): also from the
  parent side, and bounded while the session lives. The run's summary file overrides counts once it exists; the
  script file name gives the run's name before.
- Not verified on real data: `agent_id` in hook input from a subagent and the hosted `can_use_tool` mapping
  (both from the docs; no capture yet).
- Checked on the owner's session (agentd built from this tree on 127.0.0.1:3458, read-only): `/agents` lists
  the Agent tool subagent and the runs agentd-build (8/8 done, 594 tool calls) and agentd-decisions (3/3),
  per-agent tool counts and tokens matching the run summaries; the running S11 run (no summary yet, named from
  its script) streamed `agent_update`s for its agent over `agents=1` as it worked. running → done was seen on
  a scratch copy of agentd-decisions with its last journal result and summary appended live.
- Known gap: an agent transcript's harness notification records (`[SYSTEM NOTIFICATION …]` user text) parse
  as a new prompt, so that agent's stream shows an extra result/prompt pair (the main parser does the same).

App side of S11 (2026-11-22). Choices made inside S11:
- agentd is detected per client from `/info` `server.name == "agentd"` (agentd puts `server` at the top level;
  `extra.server` is read too). Only then does the app pass `agents=1` and call `/agents`; an unreachable `/info`
  counts as "not agentd" and is asked again next time. even-terminal sessions are unchanged.
- Agent state lives in its own reducer (`AgentsState`, latest wins per agent and run), not in `Transcript`, which
  ignores `agent_update`/`workflow_update`. An agent whose run is not known yet gets a placeholder run.
- Agent transcripts are a cold flow per open agent screen (`/messages?agentId=` then `/events?agentId=`). The
  screen shows nothing if `/messages` does not echo `agentId`: a server without S11 ignores the parameter and
  would page the session's own transcript.
- Running agents or runs keep a watched session's stream and the foreground service on (a background workflow
  runs while the session is idle). Bounded by agentd's end rules (task notification, then 45 min stale, 2 h
  while the session's process lives). The ongoing notification adds the
  agents line under the session and is re-posted only when its text changes.
- Rejected: one combined Transcript+agents state (agent updates would churn every transcript consumer); polling
  `/agents` (the stream already carries changes; `/agents` is read on open and when the panel opens).
- Bug found by the live check and fixed: `connectOnce` used `trySend` into a 64-item `callbackFlow` buffer and
  silently dropped frames when OkHttp's reader got ahead (a 437-message replay lost about 290 messages and 14
  of 17 agent states). Now `trySendBlocking`, with a regression test. This affected main transcripts too.
- Verified: real agentd answers as fixtures (agentd serving its anonymised test data); live, the rebuilt agentd on
  127.0.0.1:3458 against the owner's session (`LiveServerTest`, `ET_SESSION`): 14 agents, 3 runs, three agent
  transcripts paged, all 17 states over `agents=1` with null ids. OkHttp reads the empty `id:` line as no id.
- Not verified: the UI on a device (no emulator by rule); a real subagent permission request end to end.

Review fixes to S11 (2026-11-22). Choices made inside S11, checked against the owner's data (read-only):
- An agent stopped inside a terminal that stays open used to stay `running` (no end_turn, and the stale rule
  was off while the session had a process). All 457 real Agent tool calls are launched async (the parent's
  tool_result is "Async agent launched" at once), so the parent's tool_result says nothing; the end comes from
  the parent's `<task-notification>` (`<task-id>` = agent id, status completed / failed / killed / stopped,
  in `queue-operation` and `user` records; a record must start with it, so a quoted one in a tool result does
  not count). A write after the notification means the agent was resumed (SendMessage). Workflows: the
  notification's task id is not the run id; the Workflow tool's `toolUseResult` maps `taskId` to `runId`.
- Stale bound now also applies with a live session, at 2 h (an agent may wait for a permission answer without
  writing); journal-only agents and agent-less runs use the journal's mtime as activity.
- Retried and resumed runs (3 of 58 real journals have a `started` repeating a `key`): a later `started` of the
  same key hides the earlier agent; once the summary exists, agents not in its `workflowProgress` are hidden
  (an aborted attempt's, e.g. 17 started for 11 counted); a summary older than the journal is ignored (in all
  55 real summaries the summary is written 3 ms to 3.5 s after the journal). Rejected: a `superseded` state
  (a new public value) and matching retries by label (labels repeat in fan-outs).
- Agent transcript buffers hold 5,000 messages (10x a session's) and `/messages?agentId=` says
  `truncated:true` when the start is gone; the app shows that. Rejected: paging agent transcripts from the
  file (a second paging path for one rare case).
- `/events?agents=1` for a session not found yet keeps retrying the tracker (every 5 s) while the client stays;
  `provider.ErrNotFound` is now a retryable error for the hub, and "no tracker" (pi) is final.
- App: `/agents` read while the stream is open keeps what the stream updated meanwhile
  (`AgentsState.refreshedWith`); `/info` is asked again before each stream reconnect (last answer kept when it
  is unreachable), so a rollback to even-terminal stops `agents=1`; an agent screen checks agentd first and
  retries its first page instead of falling through to `/events?agentId=`.

## Experimental adapters, owner decision 2026-11-23

Owner: add Codex, opencode and Hermes Agent as **EXPERIMENTAL** adapters, "working in theory only": none is installed
here and none may be installed for this; implement from their official documentation and public source as a protocol
reference (no code copied). Research per tool: `docs/protocols/{codex,opencode,hermes}.md`.

### Codex (2026-11-23): experimental, untested against the real tool

`internal/codex`, details in `docs/protocols/codex.md` "Implementation". Choices made inside the owner decision:
- **Visibility**: registered only when `codex` is on PATH or `CODEX_HOME` exists; otherwise `codex` stays a planned
  name and nothing changes (on this machine: 501 as before). `--codex-bin`, `--codex-home` flags.
- **Marker**: sessions and `/info` carry `experimental: true` (additive field, omitted for Claude and pi).
- **`--session-providers`** default is now `claude,pi,codex`; at start the default list drops names this machine
  does not serve. A list set by flag or `AGENTD_SESSION_PROVIDERS` is checked as before: a planned or unknown name
  stops `agentd serve` with exit 2.
- **S8 rules as for Claude and pi**: a thread whose writer lock another process holds is `terminal` and never
  resumed or forked into a second writer, with or without `force` (Codex would refuse too: "already has an active
  writer", mapped to 409); a lock file without a readable `/proc/locks` is `unknown` (force needed).
- **Provisional answers to the open questions of `codex.md` §13 (owner to confirm)**: (1) hosting runs agentd's own
  `codex app-server` child over stdio, not the shared daemon (no WebSocket client; daemon threads are watch-only
  unless their TUI has a tmux pane); (2) no new drive method; (3) `deny` sends `decline` (the turn continues), not
  `cancel`; (4) `.jsonl.zst` rollouts are skipped; (5) sub-agent and `exec` threads are hidden from lists.
- **Hosted safety**: new, resumed and forked threads open with `approvalPolicy: on-request`, `sandbox:
  workspace-write` and `approvalsReviewer: user` whatever `config.toml` or the parent thread says, and every
  `turn/start` repeats them (`sandboxPolicy {type: workspaceWrite}`), so a hosted Codex never runs outside the
  sandbox, nor has a request decided by a reviewer agent, without asking the phone. (Corrected 2026-11-23: this
  said a fork keeps the parent's sandbox because `thread/fork` took no sandbox parameter; `ThreadForkParams` has
  the same overrides as resume, so a fork of a danger-full-access thread ran unsandboxed and never asked.)
- **tmux**: only between turns (approval dialogs are not in the rollout, and their one-letter keys would answer
  them), 300 ms before Enter (`inject.Tmux.SendTextWait`).
- **Tests**: fixtures from the docs (`testdata/codex/README.md`) and `internal/testutil/fakecodex`; the writer lock is
  a real `flock` read back from the real `/proc/locks`. Rejected: a fake that skips the lock (the liveness rule would
  go untested).
- **Not verified**: anything against a real Codex. See the "Unknown / unverified" list in `codex.md`.

### opencode (2026-11-23): experimental, untested against the real tool

`internal/opencode`, details in `docs/protocols/opencode.md` "Implementation". Choices made inside the owner decision:
- **Visibility**: registered only when `opencode` is on PATH or its data directory exists; otherwise `opencode` is a
  planned name (501, as Codex where absent) and nothing else changes (on this machine: neither exists).
  `--opencode-bin`, `--opencode-data`, `--opencode-state` flags. Sessions and `/info` carry `experimental: true`.
- **`--session-providers`** default is now `claude,pi,codex,opencode`, filtered at start to what this machine serves as
  before; a list set by flag or environment still stops `agentd serve` on a planned or unknown name.
- **Through the server only**: opencode keeps sessions in SQLite behind one HTTP server per user, and its TUIs are
  clients of it, so agentd lists, follows and drives sessions through that server's API (no database reads, no new
  dependency). Rejected: reading `opencode.db` (needs a SQLite dependency; its schema is internal).
- **Provisional answers to the open questions of `opencode.md` §9 (owner to confirm)**: (1) the user's shared service
  when `service.json` names a live V2 server (agentd reads its 0600 password file), else agentd's own
  `opencode serve --stdio --port 0`, started for a prompt only (not for listing) and ended when idle; rejected:
  `opencode service start` (a long-lived service agentd would leave behind) and listing via a server started just for
  that. (2) No new liveness or drive value: a session on a server agentd uses is `hosted`/`hosted`. (3) V2 only.
  (4) The experimental durable log, with a fallback to the message list when it is gone.
- **S8**: a session another opencode server runs (named by a `--standalone` client, or by a client of another server)
  is `terminal` and is never prompted, resumed or forked through agentd's server, force or not (tmux between turns
  only); while any other opencode server runs, every other session is `unknown` and needs `force`. Approvals and
  questions are rejected after `--approval-timeout` with the timeout text as the model's feedback in the sessions
  agentd created or prompted; in the owner's other sessions the card is only withdrawn (amended 2026-11-23, below);
  a TUI's earlier answer closes the phone's card.
- **Tests**: fixtures from the docs (`testdata/opencode/README.md`) and `internal/testutil/fakeopencode` (in-process as
  the shared service, and the test binary as the private `serve --stdio`). Rejected: a fake that skips Basic auth or
  the lease on stdin (the server choice would go untested).
- **Not verified**: anything against a real opencode. See the "Unknown / unverified" list in `opencode.md`.

### Hermes Agent (2026-11-23): experimental, untested against the real tool

`internal/hermes`, details in `docs/protocols/hermes.md` "Implementation". Choices made inside the owner decision:
- **Visibility**: registered only when `hermes` is on PATH or its profile directory exists (`$HERMES_HOME`, else
  `~/.hermes`); otherwise `hermes` is a planned name (501) and nothing else changes (on this machine: neither exists).
  `--hermes-bin`, `--hermes-home`, `--hermes-start-gateway` flags. Sessions and `/info` carry `experimental: true`.
- **`--session-providers`** default is now `claude,pi,codex,opencode,hermes`, filtered at start to what this machine
  serves as before; a list set by flag or environment still stops `agentd serve` on a planned or unknown name.
- **Provisional answers to the owner questions of `hermes.md` §8 (owner to confirm)**:
  (1) **Path A**, the gateway WebSocket, listing, following and hosting in one; rejected: ACP (blind to terminal
  sessions), SQLite reads (a dependency, an internal schema). (2) **WebSocket client in-tree** on the stdlib (`ws.go`,
  about 290 lines, tested against the RFC 6455 examples); rejected: a dependency. Tickets come from the control socket
  (no Python started), the CLI `hermes gateway attach --json` only when a socket was there and failed. (3) **agentd
  never starts a gateway** unless `--hermes-start-gateway` (a new prompt then runs `attach --start`; it may start the
  owner's messaging bots); listing never starts one. (4) **No prompting, approving or interrupting through the gateway
  of a session another client holds** (`terminal`): it would not fork it, but it writes into the owner's live session,
  so it stays tmux-only between turns as for Claude (S8), until the owner decides otherwise. (5) **No new `drive`
  value**: hosted is "agentd is attached". (6) **Source `cli`** for agentd's sessions, so the owner's pickers list them
  and `hermes --resume` can continue them; rejected: `tool` (hidden from pickers, and from the stored listing agentd
  reads back after a restart).
- **"Always allow" means `session`**, never `always` (a permanent allowlist entry in `config.yaml` agentd would write
  for the owner). Hermes denies a prompt itself after its own timeout (300 s by default), which then closes the phone's
  card; `--approval-timeout` only applies when it is shorter.
- **Fork**: 501, the branch mutation's wire shape is not documented.
- **Tests**: fixtures from the docs (`testdata/hermes/README.md`) and `internal/testutil/fakehermes` (in-process control
  socket and gateway with its own WebSocket framing; the test binary as `hermes gateway attach`). Its strict mode
  refuses prompts and answers from an unattached connection, the stricter reading of `hermes.md` §7.3.
- **Not verified**: anything against a real Hermes. See "Unknown / unverified" (§7) in `hermes.md`.

### `/info` lists the providers (2026-11-23)

So the app can offer only what this server runs: `/info` `server.providers` is
`[{name, label, installed, experimental, canFollow, canHost, canDriveTerminal, canApprove}]`, additive inside the
existing `server` object. It lists every canonical name the registry accepts (aliases such as `claude-sync` left out):
the known five in the order claude, pi, codex, opencode, hermes, with `installed: false` for a planned name. `installed` means "registered": claude and pi are always registered, so
they always say `true`, even where their binary is missing (as before, a prompt then fails). The
labels and capabilities are a static table (`provider.Known`), not asked of each adapter, so a provider that is not
installed is still described and `/info` starts no process. The capabilities say what an adapter supports at all; a
session's `drive` still says what it can do right now. Rejected: an optional interface on each adapter (adapters
that are not installed are never constructed, so they could not answer).

### Experimental adapters: review fixes (2026-11-23)

A review of the three adapters against their source found these; all fixed inside the owner decision above, with
regression tests (fakes changed where they shared the wrong reading). Still untested against the real tools.
- **Codex fork sandbox** (see "Hosted safety" above): `thread/fork` now sends `cwd`, `approvalPolicy`,
  `approvalsReviewer: user` and `sandbox`; `turn/start` adds `approvalsReviewer` and `sandboxPolicy`. The fake
  reports what a fork leaves out as "inherited", so a fork without the overrides fails the test.
- **Codex without the writer lock**: an older Codex writes rollouts without `thread-writer-locks`, so "no lock" was
  read as "ended" while a TUI wrote the thread. Without the daemon, a `codex` TUI that holds no lock (and is no
  parent of a holder) now makes the thread it names `terminal`, or the threads of its directory `terminal`/`unknown`
  via `procscan.Attribute`, as for Claude. Rejected: refusing to host below a `cli_version` (the release that brought
  the lock is not known here).
- **opencode sessions ask**: opencode's default agent allows every action, so a session started from the phone ran
  shell commands and edits without one permission request. `POST /api/session` now carries session rules that ask for
  `shell`, `edit` and `external_directory`. Trade-off for the owner: session rules win over the agent's, so they also
  turn a configured `deny` of those actions into an ask (shown on the phone, never run unasked). Rejected: copying the
  agent's denies into the session (a second request and a snapshot that goes stale), `OPENCODE_CONFIG_CONTENT` for
  the own server only (sessions created on the shared service would still allow everything). Sessions created in a
  TUI and prompted from the phone keep their own rules (opencode has no call to change them).
- **opencode timeouts only where agentd drives**: the shared service's watcher saw the permission requests of the
  owner's TUI sessions too and rejected them after `--approval-timeout`. Now only sessions agentd created or prompted
  since it started (and their subagent sessions) get the timeout reject; in the others the phone's card is withdrawn
  and the TUI keeps its prompt.
- **opencode hand-over**: a session agentd's own server runs while the shared service is up as well is `unknown`
  (force needed, interrupt allowed), and the own server ends as soon as it runs nothing and nothing waits for the
  phone, then the shared service serves it. Rejected: routing to the shared service at once (the own server may still
  run the turn).
- **opencode queued prompts**: a prompt queued behind a running turn (`delivery: queue`) showed as a steer of that
  turn; it now shows on `session.inbox.delivered` (the next turn), never after `session.inbox.cancelled`.
- **opencode log numbering**: durable sequence numbers start at 0 and `after` is exclusive, so the first read sent
  `after=0` and lost event 0; the first read now sends no `after`, and seq 0 counts as numbered. Fake and fixture
  numbered from 1 and were changed with it.
- **Hermes Ctrl+C**: two interrupts within 2 s quit the classic CLI; a second tmux interrupt to the same pane within
  3 s is now refused with 409, and the listing is read again after an interrupt.
- **App** (remote-agents): Codex slash commands are offered only when the text is typed into a Codex TUI (`drive`
  tmux) or on even-terminal; agentd's own `codex app-server` passes `/compact` to the model as text.

### Owner confirmation (2026-11-23)

The provisional answers above (Codex §13, opencode §9, Hermes §8) are confirmed as owner decisions, including
Codex `deny` → `decline` (the command is skipped, the turn goes on). To revisit once a real install shows how the
tools behave. Shipped as v1.0.0-rc.2.

### "Always allow Bash" policy (2026-11-25)

The owner wants shell-command permission requests auto-approved, configurable globally, per provider, and per
session, instead of every one reaching the phone.

- **Scope**: only the shell-execution tool of each provider (`approval.IsShell`, verified against each host):
  Claude `Bash` (`internal/claude/host.go` `canUseTool`, and the same `PermissionRequest` hook for terminal
  sessions, `internal/hooks/receiver.go`), Codex `shell` (`internal/codex/host.go`
  `item/commandExecution/requestApproval`), pi `bash` (`internal/pi/host.go` `gatedTools`), opencode `shell` or
  `bash` (`internal/opencode/approve.go` `permInput`, keyed on the permission's `Action`), Hermes `terminal`
  (`internal/hermes/host.go` `askApproval`). Every one of them carries the command text in
  `Request.Input["command"]`. A request the policy cannot read a command out of is never auto-allowed. A
  subagent's request (`Request.AgentID` set) is covered the same way: it carries the same session, provider and
  tool name as the main conversation's.
- **Precedence**: a session's own in-memory override, else the provider's, else the global switch; each absent
  level inherits the next. Session overrides are kept in memory only (never persisted), so a stale "yes" from an
  earlier conversation never outlives agentd restarting.
- **Still-ask list**: a fixed, built-in safety net, no owner setting and no API to change it: `sudo`; `rm` with
  both recursive and force (`-rf`, `-fr`, `-r -f`, `-Rf`, `--recursive --force`, `-rfv`, …); `git push` with
  `-f`, `--force`, `--force-with-lease`, or a `+refspec`; `git reset --hard`; `git clean` with force in any
  combined form; `dd`; `mkfs` (including `mkfs.ext4` and the like). Matching is on word boundaries anywhere in
  the command text split on `&&`/`;`/`|`/newline (not a shell parse), so it is found the same after those
  separators, inside a quoted `bash -c '...'`, or after an `env X=1` assignment. This is a safety net against
  accidents, not a security boundary: shell text can disguise any of it (a variable, a wrapper script, base64,
  an alias), and a determined agent or a prompt-injected one can reach the same effect another way; it only
  catches the plain, undisguised form appearing literally in the command text. Each entry has a short human
  label, exposed through `GET /api/policy`'s `stillAsk`.
- **Persistence**: the global switch and the provider overrides persist to `~/.config/agentd/policy.json` (the
  hook secret's directory, `config.DefaultPolicyFile`), atomically (temp file + rename) and 0600, since the
  policy decides what runs without asking and is as sensitive as the hook secret next to it. A missing file is
  all off; a corrupt one is logged as a warning by `cmd/agentd` and also treated as all off (agentd never
  refuses to start over a bad policy file).
- **No card for an auto-allowed call**: the Broker (`internal/approval/approval.go`), given a `*Policy`, decides
  in `Ask` before publishing anything: when the policy says yes, no `permission_request` is published at all
  (the phone never sees a card for it), only the `permission_result` that would have closed it, with a new
  `"auto": true` field, and `slog.Info("bash auto-allowed", ...)` with the command truncated to 120 characters.
  A nil `*Policy` (a `Broker` nobody wired one into) keeps today's behaviour exactly: every request reaches the
  phone.
- **API**: `GET /api/policy`, `PUT /api/policy`, `POST /api/sessions/{id}/policy` (internal/api/policy.go);
  `/api/sessions` items and `/api/status` gain `bashAutoAllow` (effective) and, only when a session override is
  set, `bashAutoAllowSession`; `/api/info` gains `"policy": true` so the app can hide the policy UI on
  even-terminal, which has no such thing. Provider names in `PUT /api/policy`'s `providers` are validated
  against the five known providers (`approval.KnownProviders`), not against what this agentd instance happens to
  run: the policy for a provider agentd does not serve yet still has somewhere to live. Same token auth as every
  other `/api/` route.
- **Not done**: no UI; the Android app is expected to build one against the API above.

### AskUserQuestion from phone-hosted Claude sessions (2026-11-25)

Observed: in sessions started from the phone, Claude has asked the owner questions as plain text instead of
calling `AskUserQuestion`, which the app has no tappable UI for (only Claude's own `AskUserQuestion` tool call
becomes a `user_question` message). Every hosted Claude start (new, resume, fork) now carries
`--append-system-prompt` with a fixed sentence (`internal/claude/host.go`'s `askUserQuestionPrompt`) asking it to
call `AskUserQuestion` for choices and questions, plain text for everything else. Only Claude: the other
providers' own UIs already turn their question mechanism into a phone card without this nudge.

### One session on the phone and in the terminal (2026-11-27)

Owner need: start a session on the workstation and go on from the phone (and back) without the phone's
prompts arriving as "a message from another session", for Claude Code and pi, as seamless as possible.
Cause: the owner runs `claude` in plain terminals, not tmux, so agentd's only route was Claude Code's inbox.
The owner delegated the choice ("do as you recommend"). Chosen:
- **pty relay** (`internal/ptyrelay`): `agentd claude|pi` outside tmux now runs the agent on a pty of its own
  between the user's terminal and the agent (raw mode, window size, signals passed on) and serves a socket,
  `$XDG_RUNTIME_DIR/agentd/term/<relay pid>.sock` (0700 directory, SO_PEERCRED same-uid check), with three
  calls: `info` (pty, agent pid, the agent's arguments), `text` (typed, then Enter after a pause; several lines
  as a bracketed paste, refused if the agent has not turned bracketed paste on, which the relay watches in the
  output), `key` (Escape: interrupt). New drive `pty`, after `tmux` and before `inbox`; the same "no dialog
  open" checks as tmux (`tmuxSafe`). Rejected: making tmux the default (changes how the owner's terminal
  scrolls and behaves; kept as `AGENTD_WRAP=tmux`), TIOCSTI (disabled by default since Linux 6.2), a
  dependency for the pty (`/dev/ptmx` + three ioctls is enough, Linux only like the release).
- **Takeover** of hosted sessions: when another process has a session agentd hosts open (Claude: a second
  registry entry, or `--resume/--session-id` in a claude command line; pi: `--session/--session-id` in the
  arguments a relay started it with, since pi rewrites its command line to `pi`), the hosted process is asked
  to end (stdin closed, once, `yield`) and the session is reported and driven as the terminal's. `IsHosted` is
  false from then on, so the terminal's own hooks reach the phone. Checked lazily (listing, status, prompt,
  interrupt), not by a timer: until then the hosted process sits idle and writes nothing.
- **`agentd resume [id]`**: the one command for phone → terminal: asks the local agentd (loopback, token from
  the config) for the latest Claude or pi session of the directory, or the one an id prefix names, refuses one
  already open in a terminal (a fork), changes to its directory and runs `agentd claude --resume <id>` /
  `agentd pi --session <id>`.
- Verified on this VM (2026-11-27, Claude Code 2.1.280, pi 1.6.1, a test agentd on :3457): prompts through
  `/api/prompt` typed into Claude Code and pi on the relay, one and two lines (one prompt, not two); a
  phone-hosted session of each resumed with `agentd resume`, the hosted process ended, and a following
  `/api/prompt` reached the terminal with the reply on `/api/events`. Not verified: a real terminal emulator
  (the tests ran under `script`), resizing, Ctrl-Z, `claude -r`'s picker taking over.
