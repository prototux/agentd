# Codex fixtures: from docs, not captured

**None of these files was produced by a real Codex.** Codex is not installed on the machine where agentd's
experimental Codex adapter was written (owner decision 2026-11-23: "working in theory only"), so they were written
by hand from the formats described in `docs/protocols/codex.md` (official docs and source of Codex 0.171.0, read
as a protocol reference). Field names follow the structs cited there; values, ids, paths and texts are invented.
Replace them with captured files (anonymised, as in `../README.md`) once a real Codex has been run.

| File | What it shows (doc section) |
|---|---|
| `rollout-legacy.jsonl` | a CLI thread in legacy history mode (§3.3): IDE prefix before `## My request for Codex:`, injected user context in a `response_item`, a `shell` call with a JSON-wrapped output, an `apply_patch` custom tool call, cumulative `token_count`, `task_complete`, then a second turn ended by `turn_aborted` |
| `rollout-paginated.jsonl` | a VS Code thread in paginated history mode: prompts and answers as `item_completed` items, an `exec_command` call, plus a legacy `agent_message` copy the parser must ignore in this mode; the second turn is still open |
| `rollout-exec.jsonl` | a `codex exec` thread (`source: "exec"`): hidden from the session list |
| `rollout-subagent.jsonl` | a sub-agent thread (object `source`, `parent_thread_id`): hidden from the session list |
| `session_index.jsonl` | thread names, appended; the last entry of an id wins (§4) |
| `proc-locks.txt` | `/proc/locks` lines in the kernel's format (not Codex's): an exclusive flock, a blocked waiter, a shared flock, POSIX and OFD locks, a hex major device number (§6.2) |

The fake app-server (`internal/testutil/fakecodex`) writes rollouts in both modes at test time; it implements the
JSON-RPC protocol of §7 and §9 as documented, which is also unverified against a real Codex.
