# opencode: protocol reference for an experimental agentd adapter

Research of 2026-11-23 for the owner decision of the same day (Codex, opencode and Hermes as EXPERIMENTAL adapters,
"working in theory only"). **opencode is not installed on this machine and nothing here was run against a real
opencode.** Every statement comes from the official documentation or the official source code, read as a protocol
reference only (no code copied).

Markers: **[D]** official docs, **[S]** official source code, **[I]** inferred from docs/source (not stated
outright), **[N]** not known. Nothing is **[V]** (verified by experiment).

## 0. Sources and versions

- Repository: `sst/opencode` now redirects to **https://github.com/anomalyco/opencode** (HTTP 301, checked
  2026-11-23). Default branch `dev`, read at commit **`361bed51ef53b65135c24b55874f3378ced36ae6`** (2026-11-22),
  package versions `2.3.0`. Source links below are relative to
  `https://github.com/anomalyco/opencode/blob/361bed51ef53b65135c24b55874f3378ced36ae6/` and written `path:line`.
- Released versions (npm registry, 2026-11-23): **V2** `@opencode/cli` `latest` = **2.3.2**; **V1** `opencode-ai`
  `latest` = **1.19.6**. Both install an `opencode` command and are not installed side by side
  (https://opencode.ai/docs/migrate-v1).
- Docs: V2 at https://opencode.ai/docs/... (sources in `services/site/src/docs/content/`), V1 at
  https://opencode.ai/v1/docs/... (sources in `services/site/src/docs/v1/content/`).
- Machine-readable API: `packages/protocol/openapi.json` (OpenAPI 3.1, title "opencode HttpApi", 175 operations),
  rendered at https://opencode.ai/docs/api (the page lists the same paths, checked by grep).

**V1 and V2 have different server APIs** ("The server API and clients have new contracts", "Integrations that call
the V1 server API must migrate to the V2 API", https://opencode.ai/docs/migrate-v1). This document targets **V2**;
§10 summarises V1 in case the owner wants that too. An adapter should check `GET /api/info` (V2 only) and refuse
anything else rather than guess.

## 1. Architecture: one shared background server, the TUI is a client

- "By default, OpenCode discovers or starts one shared background server for your user account. Every local OpenCode
  client connects to that server, which owns sessions, configuration, integrations, permissions, and tool execution."
  [D https://opencode.ai/docs/cli] `--standalone` runs a private server instead, `--server <url>` connects to a given
  one [D same page; S `packages/cli/src/commands/commands.ts:15-27`].
- The service is started as `opencode serve --service` [S `packages/cli/src/services/service-config.ts:150`];
  `opencode service start|stop|restart|status|get|set|unset` manages it [D https://opencode.ai/docs/cli/commands#service].
  `opencode service set disabled true` makes private servers the default [D https://opencode.ai/docs/cli].
- A `--standalone` client spawns `opencode serve --stdio --port 0` with `OPENCODE_PASSWORD=<random>` in its env,
  reads one stdout line `{"url":"http://..."}`, and the server ends its "ownership lease" on stdin EOF
  [S `packages/cli/src/services/standalone.ts:17-32,40-55`]. `--stdio` is an undocumented flag of `serve`
  [S `commands.ts:612-625`].
- Consequence for agentd: **a TUI session is not a process agentd must avoid**. The prompt, interrupt, approvals
  and questions of a session a TUI shows all go through the same HTTP server, and every client sees the same
  events (the non-interactive `run` client answers permissions through the API too:
  S `packages/cli/src/run/noninteractive.ts:98-110`). Claude's S8 problem (two processes on one transcript) does
  not arise as long as agentd talks to the **same** server as the TUI [I].

## 2. Finding and authenticating to the server

### Registration file (how clients find the shared service)

`$XDG_STATE_HOME/opencode/service.json`, default `~/.local/state/opencode/service.json`
[S `packages/client/src/service-probe.ts:39-40`]; channels other than latest/dev/beta/next use
`service-<channel>.json` [S `service-config.ts:41-44`]. Written with mode **0600**
[S `packages/cli/src/services/service-registration.ts:22-34`]. Shape [S `packages/client/src/effect/service.ts:142-148`]:

```json
{"id":"<instance id>","version":"2.3.2","url":"http://127.0.0.1:49374","pid":12345,"password":"<secret>"}
```

`id`, `version`, `password` optional; `pid` > 0. The service removes the file when it stops, and shuts itself down
when another instance replaces it (checked every 5 s) [S `service-registration.ts:36-78`]. Clients validate it with
`GET <url>/api/info` and accept it only when the answer's `pid` (and `version`, when given) matches
[S `service-probe.ts:49-90`].

Separate **settings** file `$XDG_CONFIG_HOME/opencode/service.json` (`~/.config/opencode/service.json`, 0600):
`{disabled?, remote?:{route}, remoteAccepted?, hostname?, port?, password?, cors?, env?}`; the password is generated
once (32 random bytes, base64url) and kept across restarts [S `service-config.ts:14-29,116-131,183-192`].

### Port and auth

- Default port **49374** on Linux/macOS/WSL (28894 on Windows), localhost only
  [D https://opencode.ai/docs/cli/web; S `service-config.ts:46-59`, `0xc0de`]. `opencode serve` without `--port`:
  port not documented for V2 [N] (V1: 4096).
- HTTP **Basic auth**, username always **`opencode`**, password from `OPENCODE_PASSWORD` (`OPENCODE_SERVER_PASSWORD`
  still accepted); `OPENCODE_SERVER_USERNAME` is gone in V2 [D https://opencode.ai/docs/migrate-v1#server-authentication,
  https://opencode.ai/docs/cli/web#authentication; S `packages/server/src/auth.ts:18-37`].
  Example from the docs: `curl -u opencode:a-long-secret http://127.0.0.1:4096/api/info`.
- Pairing session tokens (`opencode pair`, 5 min one-time links, 30-day sessions) are accepted wherever the password
  is [D cli/web; S `auth.ts:32-55`]. agentd does not need them.
- A server without a password: `required()` is false when the password is empty [S `auth.ts:28-30`]; whether such a
  server then accepts unauthenticated requests was not traced [N].
- `GET /api/info` → `{version, pid, hostname?, urls[], paths:{tmp}, capabilities?:{persistentPty?}}`; 401
  `{"_tag":"UnauthorizedError","message":…}` without credentials [S openapi `server.info`].

### Location (working directory) of a request

Requests that act on a directory take `?location[directory]=<abs path>` or header `x-opencode-directory`, else the
**server's** cwd [S `packages/server/src/location.ts:59-63`]. `session.create` without `location` also uses the
server's cwd [S `packages/server/src/handlers/session.ts:114,128`], so agentd must always send it.

## 3. Sessions

### Ids

`ses_` + 12 hex (inverted ms timestamp and counter, so newer ids sort first) + 14 base62 = 30 characters
[S `packages/schema/src/session-id.ts:5-10`, `packages/schema/src/identifier.ts:2-30`]. Example `ses_4f2a1c…` in the
docs [D cli/commands]. Passes agentd's `provider.ValidID` (letters, digits, `_`, not leading) [I]. Other ids:
messages `msg_`, permissions `per`, forms `frm_`, events `evt_` [S openapi schemas `Session.Message.ID`,
`Permission.ID`, `Form.ID`, `Event.ID`].

### List / get

`GET /api/session?limit=&order=desc|asc&search=&parentID=<id>|null&archived=true|false&directory=&project=&subpath=&cursor=`
(default newest 50; `parentID=null` = root sessions only) → `{data:[Session.Info], cursor:{previous?, next?}}`
[S openapi `session.list`; `protocol/src/groups/session.ts:128`]. `GET /api/session/{id}` → `{data: Session.Info}`.
Without `directory` the list is not scoped to a location [I from `handlers/session.ts:68-78`].

`Session.Info` (required: id, projectID, cost, tokens, time, location) [S openapi]:

```json
{"id":"ses_…","parentID":"ses_…","fork":{"sessionID":"ses_…","boundary":{"type":"before","messageID":"msg_…"}},
 "projectID":"…","agent":"build","model":{"id":"claude-sonnet-5-5","providerID":"anthropic","variant":"high"},
 "cost":0.0123,"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},
 "outcome":"succeeded","time":{"created":0,"updated":0,"busy":0,"idle":0,"viewed":0,"archived":0},
 "title":"Fix parseToken","subpath":"pkg/x","location":{"directory":"/home/u/proj"}}
```

Times are **epoch milliseconds** (event `created` comes from `Clock.currentTimeMillis`, `time_updated` is set from
the event's `created`) [S `packages/core/src/bus.ts:521`, `packages/core/src/session/projector.ts:87,187`].
`outcome` is the last execution's `succeeded|failed|interrupted`.

agentd mapping: `ID=id`, `Title=title` (optional; a built-in `title` agent generates it, D
https://opencode.ai/docs/migrate-v1 "small_model becomes the model selection for the built-in title agent"; renames
arrive as `session.renamed {sessionID,title}`), `Cwd=location.directory` (+ `subpath` when set [I]),
`Updated=time.updated`, children (`parentID` set) are subagent sessions (V2.3 runs subagents in the background as
child sessions, D `CHANGELOG.md` v2.3.0) and should be hidden from the main list (`parentID=null`) [I].
`Path` has no file to point at (see storage below).

### Storage on disk

SQLite **`~/.local/share/opencode/opencode.db`** (`$XDG_DATA_HOME/opencode/`, `OPENCODE_DB` override, non-release
channels `opencode-<channel>.db`) [S `packages/cli/src/database-path.ts:4-13`, `packages/util/src/global-roots.ts:5-18`;
D https://opencode.ai/docs/cli "opencode debug paths db"]. V1 also uses `opencode.db` (D
https://opencode.ai/v1/docs/troubleshooting#storage). agentd is Go stdlib only, so it cannot read SQLite without a
new dependency; **use the HTTP API, not the database** [I]. The schema is internal (Drizzle tables in
`packages/core/src/session/projector.ts`) and not a public contract [I].

### Liveness and status

- `GET /api/session/active` → `{"data":{"ses_…":{"type":"running"}}}`: "foreground Session drains currently owned by
  this OpenCode process. Sessions absent from the result are inactive." [S openapi `session.active`]
- `session.status` event: `status` = `{"type":"idle"}` | `{"type":"busy"}` |
  `{"type":"retry","attempt":1,"message":"…","next":<ms>,"action"?:{…}}` [S openapi `SessionStatus`];
  `session.idle {sessionID}`.
- Pending approvals/questions: `GET /api/session/{id}/permission`, `GET /api/session/{id}/form` (§6, §7) → agentd
  `awaiting` when either is non-empty [I].
- **No API says whether a TUI is showing a session.** `POST /api/session/{id}/view {idle:<ms>}` only marks "the idle
  transition observed by the viewer as viewed" (`time.viewed`, event `session.viewed`) [S openapi `session.view`].
  A TUI can switch sessions in tabs (D https://opencode.ai/docs/cli/tui#sessions), so a process scan cannot map a
  TUI process to one session either [I]. Since driving through the server is safe for TUI sessions (§1), agentd
  does not need that mapping for correctness, only for display.
- Proposed agentd liveness (owner decision, see §9): server up and session known → driveable through the API;
  server down → `ended` (agentd can start the service or its own server to resume it).

## 4. Following a session

### 4a. Durable session log (recommended for Follow/History)

`GET /api/experimental/session/{id}/log?after=<seq>&follow=true|false` → `text/event-stream`, "Experimental durable
session event log. Reads events after an exclusive aggregate sequence and continues with live events when
follow=true." [S openapi `experimental.session.log`; `protocol/src/groups/session.ts:659-676`]. Items are the 48
durable session events (below) plus a one-time marker
`{"type":"log.synced","aggregateID":"ses_…","seq":42}` = "the reader holds every event committed at or below seq"
[S openapi `EventLog.Synced`]. Each durable event carries `durable:{aggregateID, seq, version}`; keep the last
`seq` and pass it as `after` to resume without gaps or replays [I]. Sequence numbers start at **0** (an aggregate's
first event is `latest + 1` with `latest` = -1 when none exists; the read starts at `input.after ?? -1`; the marker
carries `seq` only when the log is not empty) [S `packages/core/src/bus.ts:22-32,372,836,861`], and `Event.Seq` has
minimum 0 [S openapi], so the first read sends no `after` (`after=0` would skip event 0, `after=-1` is invalid). This fits agentd's `Follower.Poll` either as
a background reader with `follow=true` or as one `follow=false` read per poll [I: that `follow=false` closes the
stream after `log.synced` is not stated]. It is marked **experimental** (may change).

The SSE framing of this endpoint is produced by Effect's `HttpApiSchema.StreamSse` (outside this repo); the OpenAPI
shape is `{id?, event, data}` per frame [S openapi]. Exact `event:`/`id:` lines **[N]**: parse generically.

Durable event types [S openapi `Session.Event.Durable`]: `session.created`, `.agent.selected`, `.model.selected`,
`.moved`, `.renamed`, `.metadata.updated`, `.permissions`, `.viewed`, `.archived`, `.unarchived`, `.deleted`,
`.forked`, `.inbox.delivered|enqueued|cancelled|delivery.changed`, `.execution.started|succeeded|failed|interrupted`,
`.instructions.updated`, `.synthetic`, `.skill.activated`, `.shell.started|ended`,
`.step.started|first-token|streamed|ended|failed`, `.text.started|ended`, `.reasoning.started|ended`,
`.tool.input.started|ended`, `.tool.called|success|failed`, `.retry.scheduled`, `.compaction.started|ended|failed`,
`.revert.staged|cleared|committed`, `.usage.recorded`, `.message.content.updated`.
**Not durable** (only on `/api/event`): `session.text.delta`, `session.reasoning.delta`, `session.tool.input.delta`,
`session.tool.progress`, `session.status`, `session.idle`, `permission.asked|replied`, `form.created|replied|cancelled`.

### 4b. Global live event stream

`GET /api/event?types=<t1>&types=<t2>` (optional filter, one or more event types) → SSE "across all server
locations. Volatile by contract: a slow consumer overflows and fails the stream, and events during disconnection
are missed." [S openapi `event.subscribe`]. Wire format [S `packages/server/src/handlers/event.ts:13-34`,
`packages/server/src/event-feed.ts:8,29-31,48-70`]:

```
data: {"id":"evt_…","type":"server.connected","data":{}}

data: {"id":"evt_…","created":1763900000000,"type":"session.text.delta","location":{"directory":"/p"},"data":{"sessionID":"ses_…","assistantMessageID":"msg_…","ordinal":0,"delta":"Hel"}}

: heartbeat
```

Only `data:` lines (no `event:` or `id:`), first frame `server.connected`, a `: heartbeat` comment every 15 s, a
subscriber queue of 4,096 frames that fails the stream on overflow. There is **no session filter**: filter on
`data.sessionID` client-side [S]. Use it for what the log lacks: token deltas, status, permission and form events.

Event envelope (all events): `{id:"evt_…", created:<ms>, type, data, location?:{directory, workspaceID?},
metadata?, durable?:{aggregateID, seq, version}}` [S openapi `V2Event` members].

### 4c. Messages (History, Raw)

`GET /api/session/{id}/message?limit=&order=desc|asc&cursor=&type=user|assistant|idle|…` →
`{data:[Session.Message.Info], cursor:{previous?, next?}}` [S openapi `session.message.list`]. Message variants:
`agent-switched`, `model-switched`, `location-switched`, `user`, `synthetic`, `system`, `skill`, `shell`, `assistant`,
`compaction`, `idle`. Useful shapes [S openapi]:

```json
{"type":"user","id":"msg_…","time":{"created":0},"text":"Fix the test","files":[],"agents":[],"skills":[]}
{"type":"assistant","id":"msg_…","agent":"build","model":{"id":"…","providerID":"…"},
 "time":{"created":0,"firstToken":0,"completed":0},"finish":"stop","cost":0.01,"tokens":{…},
 "content":[{"type":"text","text":"Done."},
            {"type":"reasoning", "…":"…"},
            {"type":"tool","id":"call_1","name":"shell","time":{"created":0,"ran":0,"completed":0},
             "state":{"status":"completed","input":{"command":"go test ./..."},
                      "content":[{"type":"text","text":"ok"}],"metadata":{}}}]}
{"type":"idle","id":"msg_…","time":{"created":0},"outcome":"succeeded"}
```

Tool `state.status`: `streaming {input:string}` | `running {input, metadata}` | `completed {input, content[], metadata?}`
| `error {input, error:{type,message,status?,…}, content?}`. `Tool.Content` = `{type:"text",text}` | file content.

### 4d. Mapping to agentd's vocabulary

| agentd message | opencode source |
|---|---|
| `status busy` | `session.execution.started` (log) or `session.status {type:"busy"}` (event) |
| `status idle` | `session.execution.succeeded|failed|interrupted` (log), `session.idle` / `status idle` (event); message `idle` |
| `user_prompt` | `session.inbox.enqueued {sessionID, inboxID, item:{type:"user", payload:{text}, delivery}}` (log; `delivery` `steer`\|`queue`) [S openapi]; message `type:"user"`. An item queued behind a running turn (`queue`, Ctrl+X Enter) is not a prompt of that turn: it reaches the session with `session.inbox.delivered {sessionID, inboxID}`, is dropped by `session.inbox.cancelled {sessionID, inboxID}` and may become a steer with `session.inbox.delivery.changed {sessionID, inboxID, delivery}` [S openapi; their order relative to `execution.started` is [N]]. `session.synthetic {text}` is injected text, not the user's [I] |
| `text_delta` | live: `session.text.delta {delta}` (event); from the log: `session.text.ended {text}` once per text part (like Claude transcripts) |
| `status think_start/think_end` | `session.reasoning.started` / `.ended` [I] |
| `tool_start` | `session.tool.input.started {id, name}` (carries the name); `session.tool.called {id, input, executed}` gives the input [S] |
| `tool_end` | `session.tool.success {id, content[], metadata?}` / `session.tool.failed {id, error, content?}`; name from the `id` → name map [I] |
| `permission_request` | `permission.asked` (event) or `GET /api/session/{id}/permission` (§6) |
| `permission_result` | `permission.replied {sessionID, requestID, reply}` (`once`→allowed, `always`→always, `reject`→denied) |
| `user_question` | `form.created` with `form.metadata.kind == "question"` (§7) |
| `question_answer` | `form.replied {id, sessionID, answer}`; `form.cancelled` → expired/no answers |
| `result` | `session.execution.succeeded` → success; `.failed {error}` / `.interrupted {reason}` → not success; text = last `session.text.ended` of the turn; cost/tokens from `session.step.ended {cost, tokens}` (per step, sum them) or `session.usage.updated {cost, tokens}` (session totals) |
| `error` | `session.execution.failed {error:{type,message}}`, `session.step.failed`, `session.retry.scheduled {attempt, at, error}` (notification rather than error [I]) |
| `task_progress` | `todowrite` tool input `{todos:[{content, status: pending|in_progress|completed|cancelled}]}`; todos are **off by default** in V2 (`experimental.todo`) [S `packages/core/src/tool/plugin/todo.ts:12-25`; D migrate-v1] |

`session.step.ended.finish`: `stop|length|tool-calls|content-filter|error|unknown`;
`session.execution.interrupted.reason`: `user|shutdown|superseded|inactivity` [S openapi].

Built-in tool names and inputs [S `packages/core/src/tool/plugin/*.ts`]: `shell {command, workdir?, timeout?,
background?}`, `edit {path, oldString, newString, replaceAll?}`, `write {path, content}`, `patch`, `read`, `glob`,
`grep`, `webfetch`, `websearch`, `question`, `subagent`, `skill`, `todowrite`. V1 called the shell tool `bash`
(D migrate-v1: "`bash` is now `shell`").

## 5. Driving a session

All under Basic auth; JSON bodies [S openapi].

| Need | Call |
|---|---|
| new session | `POST /api/session {"location":{"directory":"/abs/cwd"},"title"?, "agent"?, "model"?:{id,providerID,variant?}, "id"?:"ses_…", "permissions"?:[…]}` → `{data: Session.Info}`. A client may choose the `id` (pattern `^ses`). |
| prompt | `POST /api/session/{id}/prompt {"text":"…","delivery"?:"steer"\|"queue","resume"?:bool,"files"?,"agents"?,"skills"?,"id"?:"msg_…"}` → `{data:{id:"msg_…",sessionID,time,type:"user",payload:{text,…},delivery}}`. "Durably admit one session input and schedule agent-loop execution unless resume is false." Returns at once (asynchronous) [S]. |
| prompt while busy | `delivery` defaults to **`steer`** (joins the running turn) [S `packages/core/src/session/prompt.ts:52`]; `queue` waits for the next turn. Matches the TUI: Enter steers, Ctrl+X Enter queues [D https://opencode.ai/docs/cli/tui]. Pending items: `GET /api/session/{id}/inbox`, `DELETE …/inbox/{inboxID}`. |
| resume an ended session | prompt it by id: sessions live in the server, not in a process; the server must be running [I]. |
| fork | `POST /api/session/{id}/fork {"before"?:"msg_…"}` (omit to copy all history) → `{data: Session.Info}` with `fork:{sessionID, boundary}`; event `session.forked`. CLI: `opencode mini --session <id> --fork` / `opencode run --session <id> --fork` (the full-screen TUI command has no `--fork` flag) [S `commands.ts:70-92,392-440`]. |
| interrupt | `POST /api/session/{id}/interrupt[?resume=true]` → `{"interrupted":true}` when it stopped an execution, `false` when idle. Only executions **owned by this server process** [S openapi `session.interrupt`]. |
| wait for idle | `POST /api/experimental/session/{id}/wait` (experimental) [S]. |
| model / agent | `POST /api/session/{id}/model`, `POST /api/session/{id}/agent` [S]. |
| errors | `{"_tag":"…Error","message":"…"}`, e.g. 401 `UnauthorizedError`, 400 `InvalidRequestError {kind?, field?}`, 404 for unknown session/request, 409 on a form already settled [S openapi]. |

CLI equivalents [D https://opencode.ai/docs/cli/commands]: `opencode run [--session <id>] [--continue] [--model
p/m#variant] [--agent a] [--format json] [--auto] [--archived] [--standalone|--server <url>] "<prompt>"`
(`--format json` prints NDJSON `{type, timestamp, sessionID, …}` [S `packages/cli/src/run/run.ts:232-246`,
`noninteractive.ts:367-371`]); `opencode session list --format json --max-count N`; `opencode api <op|METHOD path>`.
Non-interactive `run` auto-rejects permission requests unless `--auto` and cancels question forms
[S `noninteractive.ts:58,98-138`], so it is not a host for phone approvals; the HTTP API is.

### Hosting options for agentd

1. **Use the shared service** (read `~/.local/state/opencode/service.json`, start it with `opencode service start`
   when absent). Same server as the user's TUIs, so phone and terminal see one state. Needs agentd to read the
   service password (0600 file of the same user).
2. **Own a private server**: `OPENCODE_PASSWORD=<agentd secret> opencode serve --hostname 127.0.0.1 --port <p>`
   (or `--stdio --port 0` like `--standalone` clients: one JSON line `{"url"}` on stdout, stdin EOF ends it). Whether
   sessions started there show up in TUIs on the shared service, and how the two servers coordinate, is open
   [N: whether two servers may share
   `opencode.db` safely, and what happens when both run the same session, is not documented; the per-process
   "owned by this OpenCode process" wording and "Shell commands now survive server handoffs" (CHANGELOG 2.3.0)
   suggest the database is shared with per-session ownership, not verified].

## 6. Approvals

Permission rules are `{action, resource, effect: allow|deny|ask}` in an ordered `permissions` array; actions include
`shell`, `edit`, `read`, `external_directory` (allowed by default in V2), `subagent`, `question`, `websearch`
[D https://opencode.ai/docs/permissions, https://opencode.ai/docs/migrate-v1#permissions-and-tools].
- Defaults: an agent's rules start with `{action:"*", resource:"*", effect:"allow"}` (only `read` of `*.env` asks)
  [S `packages/schema/src/agent.ts:39-50`], so with no permission config nothing asks.
- Evaluation: the agent's rules, then the **session's** `permissions` (set on `POST /api/session`, Permission.Ruleset),
  then the project's saved "always" rules; the **last** matching rule wins (`findLast`), and a deny found in the
  agent's and session's rules blocks first [S `packages/core/src/permission.ts:102-118,186-240`]. So session rules
  override the agent's in both directions (an `ask` there also turns a configured `deny` of that action into an
  ask), and saved "always" answers still allow.

Request (event `permission.asked`, data = `Permission.Request`) [S openapi]:

```json
{"id":"per…","sessionID":"ses_…","action":"shell","resources":["git push origin main"],
 "save":["git push *"],"metadata":{},"source":{"type":"tool","messageID":"msg_…","id":"call_1"},"message":"…"}
```

`resources` are what is asked (shell: the parsed commands; edit: the target paths with `metadata.filepath`,
`metadata.diff`, `metadata.files`) and `save` what "always" would store [S `packages/core/src/shell/permissions.ts:41-59`,
`packages/core/src/tool/plugin/patch.ts:207-216`]. `source.id` is the tool call id (= `tool_start.toolId`).
Pending lists: `GET /api/session/{id}/permission` → `{data:[Permission.Request]}`; all sessions of a location:
`GET /api/permission/request?location[directory]=…`.

Reply: `POST /api/session/{sessionID}/permission/{requestID}/reply {"decision":"once"|"always"|"reject","message"?:"…"}`
→ **204** [S openapi; `protocol/src/groups/permission.ts:142`]. Semantics [S `packages/core/src/permission.ts:334-395`]:
- unknown/already answered id → `NotFoundError` (404): first reply wins, so a TUI and agentd can race safely [I].
- `reject` also rejects every other pending request of the same tool-call message; with `message` the model gets it
  as corrective feedback (`CorrectedError`) and continues, without it the step is declined.
- `always` saves `{action, resources: save}` for the project and auto-approves other pending requests it now covers
  (each gets its own `permission.replied` with `always`).
- Event `permission.replied {sessionID, requestID, reply}`.

agentd options: `[{Allow once,"once"},{Always allow,"always"},{Reject,"reject"}]` — the TUI labels
[S `packages/tui/src/util/permission.ts:162-168`]. `toolUseId` = `source.id` when present, else the request `id` [I].
No timeout on the server side was found [N]; agentd's own approval timeout would reply `reject`.

## 7. Questions (the `question` tool → forms)

The `question` tool asserts permission `question`, then creates a **form** [S `packages/core/src/tool/plugin/question.ts:48-130`]:
tool input `{questions:[{question, header, options:[{label, description}], multiple?}]}`
[S `packages/schema/src/question.ts:6-18`]; form `title:"Questions"`, `metadata:{kind:"question", tool:{messageID, id}}`,
one field per question with `key:"q<index>"`, `title:header`, `description:question`,
`type:"multiselect"` if `multiple` else `"string"`, `options:[{value:label, label, description}]`, `custom:true`
(free text allowed). Event `form.created {form}`:

```json
{"form":{"id":"frm_…","sessionID":"ses_…","title":"Questions",
 "metadata":{"kind":"question","tool":{"messageID":"msg_…","id":"call_2"}},
 "fields":[{"key":"q0","type":"string","title":"Beverage","description":"Tea or coffee?","custom":true,
            "options":[{"value":"Tea","label":"Tea","description":"…"},{"value":"Coffee","label":"Coffee","description":"…"}]}]}}
```

Answer: `POST /api/session/{sessionID}/form/{formID}/reply {"answer":{"q0":"Coffee","q1":["A","B"]}}` → 204
(409 when already settled) [S openapi `session.form.reply`]. Cancel: `DELETE /api/session/{sessionID}/form/{formID}?message=…`
(with a message the model gets it as tool feedback and continues; without, the tool dies with "The user dismissed
this question") [S question.ts:88-95]. The model then receives
`User has answered your questions: "Tea or coffee?"="Coffee". You can now continue with the user's answers in mind.`
[S question.ts:38-46]. Pending: `GET /api/session/{id}/form`, `GET /api/form?location[directory]=…`.

agentd mapping: `user_question.questions[i] = {question: field.description, header: field.title, multiSelect:
field.type=="multiselect", options: field.options → {label, description}}`, `toolUseId = metadata.tool.id`; agentd's
`answers` map is keyed by question text, so convert back to `q<i>` keys; multi-select labels arrive comma-joined in
agentd and must be split into an array [I]. Other forms (non-`question` kinds, `sessionID:"global"`, field types
`number|integer|boolean|external`) exist [S openapi `Form.*`]; agentd should show only `kind:"question"` [I].

## 8. Terminal driving (tmux), fallback only

The API covers everything, so tmux is only needed if the owner wants parity with the Claude path. TUI keys
[D https://opencode.ai/docs/cli/tui, https://opencode.ai/docs/cli/keybinds; S tui]:
- Submit: `Enter` (`input.submit = return`); newline `Shift+Enter`/`Ctrl+J`; while busy Enter **steers**,
  `Ctrl+X` then `Enter` queues.
- Interrupt: `Escape` (`session.interrupt`).
- Permission prompt: `Left`/`Right` (or `h`/`l`) move between Allow once / Always allow / Reject, `Enter` selects,
  `Escape` rejects (then a reason prompt: Enter confirms, Escape cancels) [S `packages/tui/src/routes/session/permission.tsx:272-320,465-493`].
- Leader `Ctrl+X`; `Ctrl+C`/`Ctrl+D` exit (`app.exit`); `Ctrl+C` also clears the input.
- Question form keys: not traced [N].
- Busy/idle screen markers for scraping: not traced [N]; use the API status instead.
- Start in tmux: `opencode [dir] [--session <id>] [--prompt "…"] [--continue]` [S `commands.ts:70-92`].

## 9. agentd adapter sketch and decisions for the owner

Mapping of the `provider.Adapter` interface (`internal/provider/provider.go`):

| Method | opencode V2 |
|---|---|
| `Name` | `opencode` (already reserved by `reg.Plan` comment in `cmd/agentd/main.go:166`) |
| `Discover` | `GET /api/session?parentID=null&order=desc&limit=N[&directory=cwd]`; status from `/api/session/active` + pending permission/form lists |
| `Lookup` | `GET /api/session/{id}` (404 → not ours) |
| `Follow` | durable log `after=<seq>` (§4a) + `/api/event` for deltas/approvals (§4b) |
| `History` | `GET /api/session/{id}/message?order=desc&limit=…` user/assistant text |
| `Raw` | same messages, or the last log events |
| `Info` | `GET /api/info` (version); model from `GET /api/model/default` [S openapi `model.default`] |
| `Prompt` | create (with `location`) or `POST …/prompt`; `Fork` → `POST …/fork` then prompt the new id |
| `Interrupt` | `POST …/interrupt` |
| `Permission` | `POST …/permission/{per}/reply` |
| `Question` | `POST …/form/{frm}/reply` |

Decisions needed (not mine to make):
1. **Which server**: the user's shared service (reads its password from `~/.local/state/opencode/service.json`, a
   secret of another program) or an agentd-owned `opencode serve` (own secret, but sessions split across servers and
   DB sharing unverified, §5).
2. **Liveness/drive values**: opencode sessions are driven through an API, not a process agentd owns or a terminal.
   Options: report `hosted` (the opencode server is the host, `Drive.Prompt=hosted`), or add a new drive value such
   as `api` (public API change for the app).
3. **V1 support**: V2 only (simpler, current) or also V1 1.x (different API, §10).
4. **Experimental endpoints**: the durable log is under `/api/experimental/`; fall back to polling messages if it
   disappears?

## 10. V1 (1.x) in brief

From `services/site/src/docs/v1/content/server.mdx` and `cli.mdx` (https://opencode.ai/v1/docs/cli):
`opencode serve [--port 4096] [--hostname 127.0.0.1] [--mdns] [--cors]`; Basic auth via `OPENCODE_SERVER_PASSWORD`
(+ `OPENCODE_SERVER_USERNAME`, default `opencode`); each TUI starts **its own** server on a random port unless given
`--port`/`--hostname`; `opencode attach <url>` and `opencode run --attach <url>` connect to a running server.
Routes (no `/api` prefix): `GET /session`, `POST /session {parentID?, title?}`, `GET /session/status`,
`POST /session/:id/message` (waits) and `POST /session/:id/prompt_async` (204), body `{messageID?, model?, agent?,
noReply?, system?, tools?, parts}`; `POST /session/:id/abort`; `POST /session/:id/fork {messageID?}`;
`POST /session/:id/permissions/:permissionID {response, remember?}`; `GET /event` and `GET /global/event` (SSE,
first event `server.connected`); `/tui/append-prompt`, `/tui/submit-prompt`, … to drive a TUI through its server;
spec at `/doc`. Storage `~/.local/share/opencode/opencode.db` (SQLite). V1 event and message shapes were **not**
researched [N].

## Unknown / unverified

Nothing in this document was run; all of it is "working in theory only". Specifically open:
1. Everything at runtime: auth headers accepted, response bodies, event order within a turn, timing.
2. SSE framing of `/api/experimental/session/{id}/log` (`event:`/`id:` lines) and whether `follow=false` ends the
   stream after `log.synced`; the `version` field of `durable`.
3. Whether a server with no password accepts unauthenticated requests; the default port of `opencode serve` without
   `--port` in V2.
4. Two servers (shared service + standalone/agentd-owned) on one `opencode.db`: safety, session ownership, whether a
   prompt admitted on one server runs when another owns the session; `interrupt` only reaches the owning process.
5. Whether `/api/session` without filters lists every directory's sessions (inferred from the handler).
6. Permission request timeouts or expiry on the server; what a TUI shows after another client answered.
7. TUI question-form keys and busy/idle screen markers (tmux path).
8. How subagent (child) sessions' permission requests appear to a parent watcher (they carry the child `sessionID`);
   mapping to agentd's `agentId` (S11) not designed.
9. Exact `reasoning` content shape and the `Tool.FileContent` shape (not needed for v1 of the adapter).
10. V1 message/event shapes; whether V1 1.19 still matches the V1 docs read here.
11. Whether session-level `permissions` on create behave as `permission.ts` reads (ask wins over the default allow;
    forks keep them); the order of `inbox.delivered` against `execution.started` for a queued prompt; that a log's
    first event is really numbered 0 on the wire.
11. Whether `opencode debug paths db` or `service status` output formats are stable enough to use (not needed if
    agentd reads `service.json`).

## Implementation (agentd `internal/opencode`, 2026-11-23)

**Experimental, untested against the real tool.** Written from this document only; opencode was not installed and
was not installed for it. Tests run against fixtures written from §2-§7 (`testdata/opencode/`, "from docs, not
captured") and a fake server (`internal/testutil/fakeopencode`) that implements the HTTP API as described here, so
they show that agentd and this reading of the protocol agree, not that opencode does. Only V2 is implemented (§9
decision 3, provisional): a server whose `/api/info` version is not `2.x` is not used.

| Part | What agentd does | Section |
| --- | --- | --- |
| Activation | Registered only when `opencode` (`--opencode-bin`) is on PATH or its data directory (`--opencode-data`, `$XDG_DATA_HOME/opencode`, `~/.local/share/opencode`) exists; otherwise `opencode` is a planned name (501, like Codex where it is absent). Every session and `/info` carry `experimental: true`. The database in the data directory is never read (SQLite; stdlib only). | §3 |
| Which server (decision 1, provisional) | The user's shared service when `service.json` (`--opencode-state`, `$XDG_STATE_HOME/opencode`) names a live V2 server: `GET /api/info` must return the registered `pid` (and `version`), checked at most once a second; Basic auth `opencode:<password>` from that 0600 file (never logged). Otherwise agentd's own private server, started only for a new prompt (never for a listing): `opencode serve --stdio --port 0` with a fresh `OPENCODE_PASSWORD`, its first stdout line `{"url"}`, stdin as the ownership lease, own process group; ended after `--hosted-idle` once it runs nothing and nothing waits for the phone, and on shutdown (stdin closed, SIGTERM after the grace period, SIGKILL 5 s later). Sessions created or driven there stay on it while it runs; the rest goes to the shared service once one is up. Without any server nothing is listed. | §1, §2, §5 |
| Discover / Lookup | `GET /api/session?parentID=null&order=desc&archived=false[&directory=]`, cursor pages up to the limit (1 000 at most); children (subagent sessions) and archived ones are hidden, found by id. Title, else "opencode session"; cwd `location.directory` (+ `subpath`); updated `time.updated` (ms). Busy from `GET /api/session/active`, awaiting while the broker holds a request. Ids that do not start with `ses_` never reach opencode. | §3 |
| Liveness (decision 2, provisional) | A session on a server agentd uses is `hosted`, drive `hosted` (no new public value): that server runs it, and its TUIs see what agentd sends. Processes are scanned (`/proc`, program `opencode`, also as a node/bun script): another `opencode serve` (a `--standalone` client's server) makes every session `unknown` (force needed, drive none); a client that names `--session <id>` and is not a client of the shared service (`--standalone`, or `--server` with another URL) makes that session `terminal`. Descendants of the shared service and of agentd's own server are ignored. A session agentd's own server runs while the shared service is up too is `unknown` (force needed; interrupt still allowed): both servers share the database and a TUI of the shared service may open it. The own server then ends as soon as it runs nothing and nothing waits for the phone (checked every second, before its idle timeout), and the session is served from the shared service. | §1, §3 |
| Follow / History / Raw (decision 4, provisional) | The durable log `GET /api/experimental/session/{id}/log?after=<seq>&follow=false` (no `after` before the first numbered event: numbers start at 0), one bounded read per poll (stops at `log.synced`, gives up after 5 s), both framings of §4a read (whole envelope in `data:`, or `event:`/`id:` with the payload); events without a sequence number are counted instead. Mapping as §4d: `inbox.enqueued` user item → `user_prompt` (opens the turn; one queued behind a running turn waits for its `inbox.delivered`, is dropped on `inbox.cancelled`, joins the turn on `inbox.delivery.changed` to steer), `execution.started` → busy, `text.ended` → `text_delta` (whole parts; token deltas are not in the log), `reasoning.*` → think status, `tool.input.started`/`tool.called` → `tool_start`, `tool.success`/`failed` → `tool_end` (output from content, error message first), `todowrite` input → `task_progress`, `step.ended` cost and tokens summed per turn, `execution.succeeded`/`failed`/`interrupted` → `result` (duration from the envelopes' `created`), `retry.scheduled` → "Retrying" notification, `compaction.ended` → notification. A server without the log endpoint (404 while the session exists) is followed from `GET …/message` instead, finished messages only. History and Raw read the message list (200 newest). | §4 |
| Driving | New: `POST /api/session {location:{directory}, model?, permissions}` with `permissions` = ask for `shell`, `edit` and `external_directory` (resource `*`), so a session started from the phone never runs those unasked (§6 defaults allow everything); forks and sessions created elsewhere keep their own rules (`model` as `provider/model[#variant]`), then `POST …/prompt {text}` (delivery left to the server's default, steer, as Enter in the TUI). Hosted: the same prompt call (`model` refused: new sessions only). Fork: `POST …/fork {}` then the prompt to the copy. Interrupt: `POST …/interrupt`; `interrupted:false` → 400 "Session is not running". 400/404/409 answers of the server map to 400, 404 and 409. | §5 |
| Approvals | One watcher per server on `GET /api/event?types=permission.asked&types=permission.replied&types=form.created&types=form.replied&types=form.cancelled` (reconnects with backoff); on `server.connected`, and every 2 s for a followed session, the pending lists `GET …/permission` and `GET …/form` are compared with what agentd asks (missed events, requests answered while the stream was down). Permission → `permission_request` (tool = action, `command` = shell resources, `path` for edits, `toolUseId` = the tool call id), allowAlways offered when `save` is non-empty; reply `POST …/permission/{id}/reply {decision: once|always|reject}`. Question forms (`metadata.kind` "question" only) → `user_question` (field description, title, multiselect, options); the answer goes back by field key, option labels mapped to their values, multi-select split on commas: `POST …/form/{id}/reply {answer}`. Unanswered after `--approval-timeout` (S8): in a session agentd created or prompted (or a subagent session under one), reject with the timeout text as message / `DELETE …/form/{id}?message=` (the model is told and goes on); in any other session of the shared service (the owner's TUI) the card is only withdrawn and the request stays open there. `permission.replied`/`form.replied`/`form.cancelled` (a TUI answered first) closes the phone's card (`expired`); a late reply's 404/409 is ignored. | §6, §7 |
| Terminal driving | tmux only, for a `terminal` session whose client process runs in a pane, and only between turns (busy when the session's `time.busy` is after `time.idle` [I]: a permission prompt can be open only during a turn, and `h`/`l`/Enter would answer it). Text as `send-keys -l` then Enter; interrupt Escape. Prompt, fork and force on a `terminal` session are refused (409 `session_live`, S8). | §8 |

Not implemented, on purpose: V1 servers (§10), the `follow=true` log stream and token deltas from `/api/event`,
non-question forms (MCP or plugin input: left to opencode's own clients), subagent child sessions as S11 agents,
starting the shared service (`opencode service start`) instead of a private server, model changes of existing
sessions, queued delivery. All items of "Unknown / unverified" above still apply; the first ones to check with a
real opencode are 1, 2, 4, 6 and 8.
