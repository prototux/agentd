# agentd

Drop-in replacement for even-terminal (same API, token and port) that also follows and drives Claude Code and pi
sessions running in a terminal. Design: `../docs/server-design.md`; observed protocols: `../docs/server-protocols.md`;
decisions: `../docs/decisions.md`.

Status: follows every session, hosts new and ended sessions (Claude Code headless stream-json, pi rpc), and
delivers phone prompts to terminal sessions through tmux, Claude Code's inbox socket or the Stop hook. Permission
requests and questions reach the phone from hosted sessions and, once the hooks are installed, from terminal
sessions. Choices: `../docs/decisions.md` ("agentd driving").

```sh
go build -o agentd ./cmd/agentd          # on the workstation: through ~/.cache/amtest/heavy.sh
./agentd serve --port 3457               # token and network mode from ~/.even-terminal/config.json
./agentd serve -h                        # flags
./agentd pair | qrencode -t ansiutf8     # pairing QR (the URL contains the token)
./agentd hooks install                   # add agentd's hooks to ~/.claude/settings.json (backup first)
./agentd hooks status                    # installed? secret ok? agentd answering?
./agentd hooks uninstall                 # remove only agentd's hooks
./agentd claude [args]                   # Claude Code in a tmux session the phone can type into
./agentd pi [args]                       # the same for pi
go test ./internal/...                   # unit tests, fixtures in testdata/
```

`POST /api/prompt` extensions: `model` (passed to a newly started process), `drive` (`tmux`, `inbox` or `stophook`
for a terminal session), `fork:true`, `force:true` (resumes a session whose liveness is `unknown`; a session
live in a terminal is never hosted, force or not: 409 `session_live`). `/sessions` and `/status` report `liveness`, `drive` and
`canApprove`.

`GET /api/sessions` without `?provider=` merges the providers of `--session-providers` (comma list, default
`claude,pi`; env `AGENTD_SESSION_PROVIDERS`); `?provider=` still picks any one.

Hosted sessions: a permission request or question the phone leaves unanswered for `--approval-timeout` (default
`30m`, `0` = never) is denied (Claude Code gets a deny saying the phone did not answer; pi's confirm gets
`false`, its other dialogs are cancelled) and its card closes with `permission_result` decision `expired`.
Terminal sessions keep `--hook-wait`.

Hosted pi loads agentd's approval extension (`-e ~/.config/agentd/pi-approval.ts`, embedded in the binary,
rewritten 0600 whenever it differs): `bash`, `powershell`, `write` and `edit` calls ask the phone first and are
blocked unless allowed. A hosted pi does not start when the file cannot be written.
