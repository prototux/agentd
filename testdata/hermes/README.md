# Hermes fixtures: from docs, not captured

**None of these files was produced by a real Hermes Agent.** Hermes is not installed on the machine where agentd's
experimental Hermes adapter was written (owner decision 2026-11-23: "working in theory only"), so they were written by
hand from the shapes described in `docs/protocols/hermes.md` (official docs, and the generated gateway contract and
source of NousResearch/hermes-agent at `main@0f602c5f`, read as a protocol reference). Field names follow the schemas
cited there; values, ids, paths, tickets and texts are invented (`TICKET-INVENTED-FOR-THE-FIXTURE` is not a ticket).
Replace them with captured frames (anonymised, as in `../README.md`, and with every ticket removed) once a real Hermes
has been run.

| File | What it shows (doc section) |
|---|---|
| `attach.json` | `hermes gateway attach --json` when a gateway is ready: URL, protocol, the subprotocol list with the ticket (§3.1a) |
| `attach-stopped.json` | the same without a gateway: `message`, no `url`, no ticket (§3.1a) |
| `control.jsonl` | the control socket: `resolve-profile`, `session-ticket` and a refused ticket for a stale instance, one line each way, wrapped as `{"dir":"out"\|"in","line":…}` (§3.1b) |
| `session-list-stored.json` | `session.list` scope `stored` with `picker:true`: a titled CLI session, an untitled TUI one (title from `preview`), and a cron session whose id has a `.` (not a valid agentd id: skipped) (§3.2, §3.3) |
| `session-list-live.json` | `session.list` scope `live`: the TUI session held and running (agentd: terminal, busy) (§3.2) |
| `transcript.json` | one `session.transcript` page, oldest first: a system row (dropped), two turns with a terminal tool row (no output), a compaction row and a `write_file` row that keeps its content (§3.4) |
| `events.jsonl` | event notifications of an attached session: a turn with a tool, an approval sent twice with the same `seq` (a replayed frame, dropped), its `approval.settled`, a multi-select clarify and its settle, `message.complete` with usage, then a failed turn in a new replay epoch (§3.5, §3.7) |

The fake gateway (`internal/testutil/fakehermes`) implements the control socket, the ticketed WebSocket attach and the
JSON-RPC methods of §3 as documented, which is also unverified against a real Hermes.
