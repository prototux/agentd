# opencode fixtures: from docs, not captured

**None of these files was produced by a real opencode.** opencode is not installed on the machine where agentd's
experimental opencode adapter was written (owner decision 2026-11-23: "working in theory only"), so they were
written by hand from the shapes described in `docs/protocols/opencode.md` (official docs and the OpenAPI document and
source of opencode V2 2.3.0, read as a protocol reference). Field names follow the schemas cited there; values, ids,
paths, passwords and texts are invented. Replace them with captured answers (anonymised, as in `../README.md`) once a
real opencode has been run.

| File | What it shows (doc section) |
|---|---|
| `service.json` | the shared service's registration file `$XDG_STATE_HOME/opencode/service.json` (§2); tests point its `url`, `pid` and `password` at the fake |
| `session-list.json` | `GET /api/session`: a titled root session, an untitled one with a `subpath`, a child (subagent) session with `parentID` (hidden from lists) and an archived one (hidden) (§3) |
| `session-log.jsonl` | the durable log of the titled session, one event envelope per line with `durable.seq`, numbered from 0 as opencode does (§4a): a turn with reasoning, a `shell` tool, two `step.ended` usages and `execution.succeeded`; an unknown durable type (`session.viewed`); a second turn with a retry, a failed `edit` and `execution.interrupted` |
| `messages.json` | `GET /api/session/{id}/message`, newest first (§4c): the same two turns as messages (`user`, `assistant` with text, reasoning and tool parts, `idle` with its outcome), for History, Raw and the follower's fallback |
| `permission-asked.json` | a `permission.asked` event of the global stream (§6) |
| `form-created.json` | a `form.created` event of the `question` tool: one single-choice and one multi-select field (§7) |
| `event-stream.txt` | the global stream's framing: `data:` lines only, `server.connected` first, a `: heartbeat` comment (§4b) |

The SSE framing of the durable log is not documented (§4a). The fake server (`internal/testutil/fakeopencode`) sends
it both ways (`data:` holding the whole envelope, or `event:`/`id:` with the payload only) and the adapter reads
both. The fake implements the HTTP API of §2-§7 as documented, which is also unverified against a real opencode.
