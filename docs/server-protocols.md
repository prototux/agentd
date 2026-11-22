# agentd: observed wire protocols

Protocol spike of 2026-11-22 against Claude Code **2.1.280** (`/opt/claude-code/bin/claude`, model haiku) and
pi **1.5.0**. Every statement is marked **[V]** (verified by experiment, evidence in `server/testdata/`),
**[D]** (from the official docs only) or **[N]** (not verified). Fixtures are anonymised spike captures
(paths `/work/spike/ws`, user `user`); `server/testdata/README.md` lists them. No owner session, transcript
content, global setting or the running even-terminal was touched.

## 1. Claude transcripts (`~/.claude/projects/<dir>/<sessionId>.jsonl`)

`<dir>` is the cwd with every non-alphanumeric character replaced by `-` (`/tmp/x.y` → `-tmp-x-y`) [V].
One JSON object per line; a file being written can end in a partial line, so the tailer must buffer until `\n`
[V: `jq` failed at EOF on a live owner file]. `--resume` appends to the same file; `--fork-session` writes a new
file holding a copy of the history with `sessionId` rewritten to the new id [V].

Records to use (all carry `uuid`, `parentUuid`, `timestamp`, `sessionId`, `cwd`, `version`, `gitBranch`):

| Record | How to recognise it | Use |
|---|---|---|
| user prompt | `type:"user"`, `message.content` is a **string**, no `isMeta` | prompt. `origin.kind`: `human` (TUI, `promptSource:"typed"`), `sdk` for `-p` (`promptSource:"sdk"`) [V] |
| injected text | `type:"user"`, `isMeta:true` | Stop-hook feedback (`"Stop hook feedback:\n<reason>"`), peer messages (`origin.kind:"peer"`, `origin.from`, `origin.name`, `origin.body`), task notifications (`origin.kind:"task-notification"`) [V] |
| assistant block | `type:"assistant"`, `message.content` = **one** block: `thinking` (text empty, signature only), `text`, `tool_use` {id,name,input} | one record per content block; blocks of one API message share `message.id` and repeat `message.usage` → count usage once per `message.id` [V] |
| tool result | `type:"user"`, content array of `tool_result` {tool_use_id, content, is_error}; `toolUseResult` holds the structured result (Bash: stdout/stderr/interrupted; AskUserQuestion: `questions` + `answers`) | tool_end [V] |
| interrupt | tool_result `is_error:true` + `toolDenialKind:"user-rejected"`, then a user text block `"[Request interrupted by user for tool use]"` with `interruptedMessageId` | status idle [V] |
| turn end | `type:"system", subtype:"turn_duration"` {durationMs, messageCount} (TUI only; not written by `-p`) | idle marker [V] |
| title | `type:"ai-title"` {aiTitle}; `type:"last-prompt"` {lastPrompt} | session title [V] |
| compaction | `type:"system", subtype:"compact_boundary"` {compactMetadata}; next user record has `isCompactSummary:true` (the summary text) | summary [V, owner shapes] |
| queue | `type:"queue-operation"` {operation: enqueue/dequeue/remove/popAll, content} | queued prompts [V] |
| hooks | `attachment.type`: `hook_success`, `hook_permission_decision`, `hook_blocking_error`; `system/stop_hook_summary` | ignore or debug [V] |
| other | `mode`, `permission-mode`, `atis-latch`, `file-history-*`, `cost-state` (totalCostUSD, modelUsage), `attachment` (environment, prompt_snapshot, instructions, …) | ignore (cost-state optional) [V] |

There is no `summary` record type and **no `TodoWrite` tool** in 2.1.280: the task tools are `TaskCreate`,
`TaskUpdate`, `TaskList`, `TaskGet`, `TaskStop` (seen in the `system/init` tool list) [V]. Their input shapes
were not exercised [N]; task_progress must be built from them, not from TodoWrite.

## 2. Hosted headless Claude (stream-json)

Command [V]: `claude -p --input-format stream-json --output-format stream-json --include-partial-messages
--verbose [--session-id <uuid> | --resume <id> [--fork-session]] --permission-prompt-tool stdio
[--settings <file>] [--model <m>]`. Flags taking lists (`--allowedTools a,b`) swallow a following positional
prompt; pass the prompt first or via stdin [V].

**stdin** (one JSON per line) [V]:
- prompt: `{"type":"user","message":{"role":"user","content":"say hi"}}` — a second line later on the same
  process starts the next turn (each turn re-emits `system/init`).
- interrupt: `{"type":"control_request","request_id":"req_1","request":{"subtype":"interrupt"}}` →
  `{"type":"control_response","response":{"subtype":"success","request_id":"req_1","response":{"still_queued":[]}}}`.
  The running Bash is killed; the turn ends with `result` `subtype:"error_during_execution"`, `is_error:true`,
  `terminal_reason:"aborted_tools"`; the process stays usable. No Stop hook fires. Interrupting when idle also
  succeeds (no effect).
- permission answer: see below. Closing stdin ends the session **and kills its background tasks** [V], so
  keep stdin open for the life of the hosted session. SIGTERM exits 143 without a result [D].

**stdout** events [V]:
- `system/init` {session_id, model, cwd, tools[], mcp_servers[], permissionMode, capabilities
  (`interrupt_receipt_v1`, `interrupt_cancel_queued_v1`, `msg_lifecycle_v1`, …), `messaging_socket_path`,
  slash_commands, skills, claude_code_version}; `system/status` {status:"requesting"};
  `system/thinking_tokens`; `system/hook_started`/`hook_response` (SessionStart only by default);
  `system/task_started|task_updated|task_notification|background_tasks_changed` (Bash tasks);
  `system/notification`; `rate_limit_event`.
- `stream_event` {event, session_id, parent_tool_use_id, uuid, ttft_ms?}: Anthropic SSE events
  `message_start`, `content_block_start` (thinking|text|tool_use), `content_block_delta`
  (`text_delta` / `thinking_delta` / `input_json_delta` / `signature_delta`), `content_block_stop`,
  `message_delta`, `message_stop`. `text_delta.text` is the token stream for `text_delta` events.
- `assistant` {message (one content block, as in the transcript), parent_tool_use_id, session_id, uuid}.
- `user` {message: tool_result or injected text, `tool_use_result`, `isSynthetic` for Stop-hook feedback}.
- `result` {subtype `success`|`error_during_execution`, is_error, result (final text), stop_reason,
  terminal_reason, num_turns, duration_ms, total_cost_usd (cumulative), usage, modelUsage,
  permission_denials[], session_id}. On `--resume`, a `result` with `num_turns:0` and
  `origin.kind:"task-notification"` can arrive before any prompt (stale background task); it is not a turn end
  of a user prompt.
- `control_request` / `control_cancel_request` (permission host, below).

**Session ids** [V]: `--session-id <uuid>` creates that id; `--resume <id>` keeps it (SessionStart
`source:"resume"`); `--resume <id> --fork-session` gives a new id (`source:"fork"`), reported in `system/init`.

**Permissions and questions, hosted** [V]: with `--permission-prompt-tool stdio`, Claude asks on stdout
```json
{"type":"control_request","request_id":"<uuid>","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash","input":{"command":"touch b.txt","description":"…"},"tool_use_id":"toolu_…","description":"…","permission_suggestions":[…],"blocked_path":"…"}}
```
and the host answers on stdin
```json
{"type":"control_response","response":{"subtype":"success","request_id":"<uuid>","response":{"behavior":"allow","updatedInput":{…}}}}
```
(`{"behavior":"deny","message":"…"}` to refuse [D]). `AskUserQuestion` is offered in `-p` only when a
permission host exists [V: absent from `tools` without one]; its request has `requires_user_interaction:true`
and input `{"questions":[{"question","header","options":[{"label","description"}],"multiSelect"}]}`; answer with
`allow` + `updatedInput` = the questions plus `"answers":{"<question text>":"<label>"}` (multi-select: labels
joined by commas [D]). Claude then gets `Your questions have been answered: "Tea or coffee?"="Coffee"…` [V].
The PermissionRequest hook runs **in parallel** with the host: whichever decides first wins; the loser gets
`{"type":"control_cancel_request","request_id":…}` and its late answer is ignored [V]. An MCP tool works too
(`--mcp-config` + `--permission-prompt-tool mcp__perm__approve`): `tools/call` arguments
`{tool_name, input, tool_use_id}`, result one text block `{"behavior":"allow","updatedInput":{…}}` [V], but
stdio needs no extra process. Without any host, `-p` denies what would prompt (`permission_denials`) [D].

## 3. Hooks (`--settings <file>` per process in the spike)

HTTP hook entry [V]:
```json
{"type":"http","url":"http://127.0.0.1:18765/hooks/claude","timeout":30,
 "headers":{"X-Agentd-Hook":"$AGENTD_HOOK_SECRET"},"allowedEnvVars":["AGENTD_HOOK_SECRET"]}
```
POST, `Content-Type: application/json`, `User-Agent: axios/…`; `$VAR` is substituted only when listed in
`allowedEnvVars`, an unlisted one becomes `""` [V]. The variable must be in the environment **of the claude
process**, so a global install cannot rely on it unless every terminal exports it (see §8).

**SessionStart does not support `type:"http"`** (only `command` and `mcp_tool`) [D, V: no call arrived].
A command hook works [V]: `curl -s -m 2 -H 'Content-Type: application/json' -H "X-Agentd-Hook: …"
--data-binary @- http://127.0.0.1:<port>/hooks/claude/cmd || true` (stdout `{}`).

Inputs [V] (common: `session_id`, `transcript_path`, `cwd`, `hook_event_name`; most add `permission_mode`,
`prompt_id`; the TUI adds `scratchpad_dir`). **No PID is sent**; map session → PID with the registry (§6).

| Event | Extra fields |
|---|---|
| SessionStart | `source` (`startup`/`resume`/`fork`/…), `model` |
| UserPromptSubmit | `prompt` (peer messages arrive here too, with their wrapper text) |
| PreToolUse | `tool_name`, `tool_input`, `tool_use_id` |
| PermissionRequest | `tool_name`, `tool_input`, `permission_suggestions` (no `tool_use_id`); also fires for `AskUserQuestion` |
| PostToolUse | `tool_name`, `tool_input`, `tool_response`, `tool_use_id`, `duration_ms` |
| Notification | `message` ("Claude needs your permission"), `notification_type` (`permission_prompt`, ~6 s after the dialog opens) |
| Stop | `stop_hook_active`, `last_assistant_message`, `background_tasks`, `session_crons` |
| SessionEnd | `reason` (`prompt_input_exit` on `/exit`); fired on `-p` exit in 4 of 5 runs (missing in the first) |

Outputs [V]:
- PermissionRequest allow: `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow"}}}`;
  deny: `…"decision":{"behavior":"deny","message":"Denied from the phone"}` (Claude sees the message as the
  tool_result, `is_error:true`); AskUserQuestion: `allow` + `updatedInput` with `answers` (as in §2) — this
  **answers the question in a terminal TUI** too ("User answered Claude's questions … Allowed by
  PermissionRequest hook").
- Stop: `{"decision":"block","reason":"<text>"}` → Claude continues with a user message
  `"Stop hook feedback:\n<text>"` (transcript `isMeta:true`), then Stop fires again when that turn ends;
  answer `{}` to let it stop (the `stop_hook_active` value on that second call was not captured [N]). `-p` also emits a
  `system/notification` key `stop-hook-error`.
- `{}` = no decision.

Failure behaviour [V]: in the TUI the permission dialog opens **immediately**, in parallel with the pending
hook; a hook that answers before its timeout closes it (verified at 5 s and 8 s); a hook that exceeds its
`timeout` (40 s delay vs 30 s) is cancelled, its late answer discarded, the dialog stays and works by keys.
Non-2xx, non-JSON and connection refused are non-blocking errors [D; not separately run]. So the design's
"wait up to 120 s, then return nothing so the dialog appears" is unnecessary: the dialog is already there; agentd
can hold the request up to the hook timeout and answer only if the phone answers. Escape / interrupt does not
fire Stop [V].

## 4. Interactive TUI in tmux

Started with `tmux -L <private> new-session -d -s <name> -x 150 -y 45 -c <cwd> "claude …"` [V].
- New directory: a trust dialog appears first, **default "No, exit"** (Down, Enter to trust) [V].
- Prompt: `send-keys -l '<text>'` then a separate `send-keys Enter` [V].
- Busy marker: footer `esc to interrupt`; idle footer `? for shortcuts` [V].
- Escape interrupts a running tool: `⎿ Interrupted · What should Claude do instead?` [V].
- Permission dialog (`Do you want to proceed? ❯ 1. Yes / 2. Yes, and always allow … / 3. No`): key `1`
  answers at once [V].
- AskUserQuestion (`☐ Beverage … ❯ 1. Tea / 2. Coffee / 3. Type something. / 4. Chat about this`): digit
  selects at once, no Enter [V] (`Tea or coffee? → Coffee`).
- `/exit` + Enter ends the process (SessionEnd `prompt_input_exit`) [V].

## 5. Cross-session inbox socket

Present and **on by default** in 2.1.280 for TUI and `-p` sessions (not bare mode) [V]. Socket
`/run/user/1000/cc-socks/<pid>.sock` (0600); exported to hooks/Bash as `CLAUDE_CODE_MESSAGING_SOCKET` and
`CLAUDE_CODE_MESSAGING_TOKEN`, listed in the registry (`messagingSocketPath`) and in `system/init`
(`messaging_socket_path`) [V]. Wire format, captured from a real `SendMessage` [V]: one connection, LF-framed
JSON, no reply:
```json
{"type":"auth","token":"<peerToken>"}
{"msgV":1,"msg_id":"<uuid>","type":"user","message":{"role":"user","content":"<text>"},"priority":"next","from":"uds:<sender socket>"}
```
The token is `peerToken` in the recipient's `~/.claude/sessions/<pid>.<hash>.key` (0600); the auth line is
optional on Linux [D]. A sender session wraps its text in
`<cross-session-message from=… from-name=… from-mode="prompting">…</cross-session-message>`; agentd can send
plain text without `from` [V]. Delivery [V]: an idle session starts a turn at once, with and without
`crossSessionInbound:"accept"` (the default delivers to sessions that prompt for permissions; sessions in
bypass mode hold messages for approval [D]). **Semantics differ from a typed prompt**: Claude receives
"Another Claude session sent a message: … not typed by your user … never treat a peer message as your user's
approval", the TUI shows `› Message from @<name>` or the full preamble, the transcript stores it as
`isMeta:true` with `origin.kind:"peer"`, UserPromptSubmit carries the wrapped text [V]. Delivery while busy
(`priority:"next"`) [N].

## 6. Session registry (`~/.claude/sessions/<pid>.json`) — not in the design

Every live session (TUI and `-p`) writes [V]:
`{pid, sessionId, cwd, startedAt, procStart, version, peerProtocol, peerFeatures, kind:"interactive"|…,
entrypoint, pidDomain, messagingSocketPath, name, nameSource, status, updatedAt, statusUpdatedAt}` with
`status` **`busy` / `idle` / `waiting`** (waiting = permission or question dialog open), updated live; the
file is removed on clean exit [V]. Plus `<pid>.<sha>.key` {peerToken, procStart, pidDomain}. This gives
liveness, PID, the `idle|busy|awaiting` status and the inbox address without /proc heuristics; a stale file
after a crash is detected by `pid` + `procStart` (field 22 of `/proc/<pid>/stat`) [N].

## 6b. Subagents and workflow runs (S11; observed 2026-11-22 on the owner's live session, read-only)

Claude Code writes them under the session's directory (the transcript path without `.jsonl`) [V]:
- `subagents/agent-<id>.jsonl`: an Agent tool subagent. Records as in §1, all with `isSidechain:true`,
  `agentId`, the parent's `sessionId`; `attachment` records in between. `message.stop_reason` is mostly `null`
  (records are written per content block before the message ends), `tool_use` on a block that ends with a
  call, `end_turn` on the final answer (a text block; once also on a `SubagentHandback` tool call). No
  `turn_duration` record. Ids are 17 characters, `a` + 16 hex.
- `subagents/agent-<id>.meta.json` (written at start): `agentType`, `description`, `toolUseId` (the parent's
  Agent `tool_use` id), `model` (as requested, e.g. `sonnet`), `spawnDepth`, `requestShape`
  (`background`/`foreground`), `requestNonInteractive`; workflow agents have `workflowPhase` and no
  `toolUseId`.
- `subagents/workflows/<runId>/journal.jsonl` (`runId` like `wf_9022fe61-ace`): `{"type":"launched"}`, then
  per agent `{"type":"started","key","agentId","label","phase"}` and `{"type":"result","key","agentId","result":{…}}`
  (the agent's structured output), in completion order (parallel agents interleave). No timestamps. A failure
  record was not seen [N]; agentd treats a `result` with `error`, or a type `error`/`failed`, as failed.
  The run's agents' transcripts and meta files sit next to it.
- `workflows/<runId>.json`: written **once, when the run ends** (absent while it runs): `runId`, `workflowName`,
  `summary`, `status` (`completed` seen), `startTime` (ms), `durationMs`, `agentCount`, `totalTokens`,
  `totalToolCalls`, `phases` [{title, detail}], `workflowProgress` (`workflow_phase` {index, title} and
  `workflow_agent` {agentId, label, phaseTitle, model, state `done`, startedAt, durationMs, tokens, toolCalls,
  lastToolName, lastToolSummary, …}), plus the script and its whole result.
- `workflows/scripts/<name>-<runId>.js`: the script, written at launch, so its name is known before the summary.
- Ends seen from the parent transcript [V on the owner's data, 2026-11-22]: every Agent call's tool_result is
  "Async agent launched…" (`toolUseResult.status` `async_launched`), even without `run_in_background`. When an
  agent stops, the parent gets `<task-notification>\n<task-id>{agentId}</task-id>…<status>{completed|failed|
  killed|stopped}</status>…` as a `queue-operation` (`content`) and/or a `user` record (string content), each
  time it stops (a SendMessage resumes it, and it writes again). A Workflow call's `toolUseResult` is
  `{status:"async_launched", taskId, taskType:"local_workflow", workflowName, runId, …}`; its notification
  carries that `taskId`. A retried agent call writes a second `started` with the same `key` and a new agentId;
  the summary's `workflowProgress` lists only the final attempt's agents. The summary is written 3 ms to 3.5 s
  after the journal's last line (55 runs); summaries of stopped runs say `killed`.
- `workflow_agent.tokens` is the context of the agent's last model call (input + cache creation + cache read
  of its last assistant message, within a few tokens), `toolCalls` the number of `tool_use` blocks [V on one
  agent: 77 = 77, 177798 vs 177790].
- Hook input from inside a subagent carries `agent_id` and `agent_type` per the Claude Code hooks reference
  [D, not captured]; a hosted `can_use_tool` request names only the tool call, which the stream-json
  `assistant` line of the subagent carries under `parent_tool_use_id` [D for the request side, not captured].

## 7. pi 1.5.0

Docs read: `rpc.md`, `rpc-commands.md`, `json.md`, `rpc-extension-ui.md`, `session-format.md`,
`extensions.md`, `security.md` (MIT). The configured model (LAN server) was unreachable (`Connection error.`,
3 auto-retries, `agent_settled`) [V], so the run used a scripted OpenAI-compatible fake model
(`PI_CODING_AGENT_DIR=<spike>/pi-agent`, `testdata/pi/fake-models.json`); the pi side is real.

- Start: `pi --mode rpc [-e <extension.ts>] [--session-dir <d>] [--session <id>] [--session-id <id>]` [V].
- Commands (stdin, optional `id` echoed in the response) [V]: `{"id":"p1","type":"prompt","message":"…"}` →
  `{"id":"p1","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`; while
  streaming a prompt needs `streamingBehavior:"steer"|"followUp"` or use `steer`/`follow_up` [D];
  `{"type":"abort"}` → response after the run settles [V]; `get_state` → `{sessionId, sessionFile,
  isStreaming, messageCount, model, thinkingLevel, …}` [V].
- Events [V]: `agent_start`, `turn_start`, `message_start`/`message_update`
  (`assistantMessageEvent.type`: `text_start|text_delta|text_end|toolcall_start|toolcall_delta|toolcall_end|…`)/
  `message_end`, `tool_execution_start` {toolCallId, toolName, args}, `tool_execution_update`,
  `tool_execution_end` {result, isError, durationMs}, `turn_end` {message.stopReason, toolResults},
  `agent_end`, **`agent_settled` {aborted}** (the real "idle"), `auto_retry_start|end`, `entry_appended`.
- Abort mid-tool [V]: `tool_execution_end` `isError:true` "Command aborted", `turn_end` stopReason `error`
  "This operation was aborted", `agent_settled` `aborted:true`.
- **No built-in tool approval** ("does not ask for approval before every tool call") [D]. Approval needs an
  extension: `pi.on("tool_call", …)` + `ctx.ui.confirm(title, msg, {timeout})` → stdout
  `{"type":"extension_ui_request","id":"<uuid>","method":"confirm","title":"Allow bash?","message":"echo hi","timeout":60000}`,
  stdin `{"type":"extension_ui_response","id":"<uuid>","confirmed":true}`; return `{block:true, reason}` to
  deny [V for allow]. `tool_execution_start` is emitted **before** the confirm, so it does not mean "approved".
  `select`/`input`/`editor` dialogs use `value`, any can be `cancelled:true` [D].
- Sessions [V]: `~/.pi/agent/sessions/--<cwd, '/' → '-'>--/<ISO timestamp>_<uuidv7>.jsonl` (or
  `--session-dir`). Line 1 `{"type":"session","version":3,"id","timestamp","cwd"}`; then `model_change`,
  `thinking_level_change`, `message` entries (`role`: system/user/assistant/toolResult; assistant content
  blocks `text`/`toolCall`; `stopReason` `toolUse|stop|error`), tree-linked by `id`/`parentId`.
- Terminal pi in tmux (send-keys, Escape) [N].

## 8. What the design (`server-design.md`) gets wrong or misses

1. **Hooks install**: SessionStart cannot be an HTTP hook; it needs a command hook (e.g. `agentd hook relay`
   or `curl … || true`).
2. **Hook secret**: `allowedEnvVars` only reads the env of each claude process, which a global install does
   not control. A literal secret in `~/.claude/settings.json` is readable by other local users (the file is
   0644 here). Options for the owner: literal header plus chmod 600; a command-hook relay that reads
   `~/.config/agentd/hook-secret`; or loopback with no secret and the registry as a cross-check. (Owner decision.)
3. **Liveness and status**: use `~/.claude/sessions/<pid>.json` (PID, sessionId, cwd, status busy/idle/waiting,
   inbox socket) first; hooks carry no PID; /proc scan and transcript mtime become fallbacks.
4. **Permission fallback**: the terminal dialog is shown at once, in parallel with the hook; no "return nothing
   after 120 s to show the dialog" step. Keep the hook `timeout` ≥ the phone wait; a late answer is dropped.
5. **Questions in terminal sessions**: answerable from the phone through the PermissionRequest hook
   (`updatedInput.answers`) for every hooked session, not only "shown"; send-keys digits work for tmux.
6. **Hosted permissions/questions**: use `--permission-prompt-tool stdio` (`can_use_tool` control requests);
   no MCP server needed. Interrupt is `control_request {subtype:"interrupt"}`. The global hook also fires for
   hosted sessions, so agentd must answer `{}` there (or route both to the same pending approval).
7. **Inbox**: on by default, not an opt-in "inbox enabled" class; any agentd can post with the recipient's
   `peerToken`. But the text reaches Claude flagged as another session's request, not the user's; the owner
   should decide whether that is acceptable as a "prompt from the phone" (tmux and Stop-hook delivery arrive
   as the user's words; Stop-hook text arrives as "Stop hook feedback").
8. **task_progress**: there is no TodoWrite in 2.1.280; map `TaskCreate`/`TaskUpdate` instead.
9. **Transcript parsing**: assistant records are one block each (dedupe usage by `message.id`); thinking text
   is empty; peer/Stop-hook/task-notification records are `isMeta` user records; partial last lines happen.
10. **Hosted process lifecycle**: closing stdin kills background Bash tasks; `--resume` can emit a startup
    `result` for stale tasks.
11. **pi**: approval exists only through an agentd-supplied extension (`-e`); "rpc abort" is
    `{"type":"abort"}`; idle is `agent_settled`.

## Not verified

TaskCreate/TaskUpdate shapes; inbox delivery while a turn runs; hook connection-refused and non-2xx paths (docs
only); user answering the TUI dialog while the hook is still pending; PermissionRequest `updatedPermissions`;
pi deny path, pi in tmux, pi with a real model; stale-registry detection; SIGINT on `-p`.
