# agentd test fixtures

Captured in the protocol spike of 2026-11-22 (Claude Code 2.1.280 with haiku, pi 1.5.0); see
`docs/server-protocols.md`. All files are the spike's own sessions in a throwaway directory, never the owner's, except
`claude/agents/`, whose structure comes from an owner session with all content replaced (see its row).
Anonymised: paths → `/work/spike/ws`, home → `/home/user`, user → `user`, thinking signatures → `<signature>`,
inbox tokens → `<token>`, LAN address → `192.0.2.10`; heavy attachments (system prompt, CLAUDE.md, skill and
tool listings) are replaced by `{"type":…,"_omitted":"anonymised fixture"}`. Driver logs (`stream-json/*`,
`pi/rpc-*`) wrap each line as `{"t":<unix s>,"dir":"in"|"out"|"note","msg":…}`: `in` = written to the
agent's stdin, `out` = read from its stdout.

| File | What it shows |
|---|---|
| `claude/transcripts/tui-session.jsonl` | TUI session: prompts, permission dialog, AskUserQuestion (hook and keys), Escape interrupt, two cross-session messages |
| `claude/transcripts/headless-resumed.jsonl` | `-p` stream-json session, Stop-hook block, background task, then `--resume` with interrupt |
| `claude/transcripts/forked.jsonl` | `--resume … --fork-session`: copied history under the new id, AskUserQuestion via MCP prompt tool |
| `claude/stream-json/two-turns-stop-block.jsonl` | three prompts on one process, Stop `block`, PermissionRequest allow, idle interrupt |
| `claude/stream-json/resume-interrupt.jsonl` | `--resume`, `control_request` interrupt of a running Bash, next prompt |
| `claude/stream-json/stdio-permission-ask.jsonl` | `--permission-prompt-tool stdio`: `can_use_tool` for AskUserQuestion and Bash |
| `claude/stream-json/hook-deny-beats-stdio.jsonl` | hook deny wins over a slower stdio answer (`control_cancel_request`) |
| `claude/stream-json/fork-mcp-prompt-tool.{stdout,mcp}.jsonl` | fork plus MCP `--permission-prompt-tool` (stdout and the MCP server's JSON-RPC log) |
| `claude/hooks/settings.json` | the `--settings` file used (HTTP hooks, SessionStart as command hook) |
| `claude/hooks/*.jsonl` | hook receiver log: request headers, body, the answer given |
| `claude/inbox/peer-send-capture.jsonl` | bytes a real `SendMessage` wrote to a session's inbox socket |
| `claude/registry/*` | session registry record and key file (reconstructed from observed fields) |
| `claude/agents/session/` | S11: a session directory with an Agent tool subagent, a finished workflow run (journal, summary file, script) and a running one (no summary yet, one agent still in a tool call). Cut from the owner's real session of 2026-11-22 by a script: record structure, ids, stop reasons and token usage kept; every text, prompt, tool input and output replaced |
| `pi/rpc-fake-model.jsonl` | pi RPC with an approval extension and a scripted model: tool call, confirm, abort |
| `pi/rpc-connection-error.jsonl` | pi RPC when the provider is unreachable (auto-retry, settle) |
| `pi/session.jsonl` | the pi session file of the fake-model run |
| `pi/approve-extension.ts`, `pi/fake-models.json` | the extension and the fake provider config used |

## `codex/`: from docs, not captured

Codex is not installed where agentd's experimental Codex adapter was written (owner decision 2026-11-23,
"working in theory only"). Everything under `codex/` was **written by hand from the documented formats**
(`docs/protocols/codex.md`, from the official docs and source of Codex 0.171.0) and was **never produced by a real
Codex**; see `codex/README.md`.

## `hermes/`: from docs, not captured

Hermes Agent is not installed where agentd's experimental Hermes adapter was written (owner decision 2026-11-23,
"working in theory only"). Everything under `hermes/` was **written by hand from the documented protocol**
(`docs/protocols/hermes.md`, from the official docs and source at `main@0f602c5f`) and was **never produced by a real
Hermes**; see `hermes/README.md`.
