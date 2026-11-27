# agentd

[![ci](https://github.com/prototux/agentd/actions/workflows/ci.yml/badge.svg)](https://github.com/prototux/agentd/actions/workflows/ci.yml)


Drop-in replacement for even-terminal (same API, token and port) that also follows and drives Claude Code and pi
sessions running in a terminal. Design: `docs/server-design.md`; observed protocols: `docs/server-protocols.md`;
decisions: `docs/decisions.md`.

Status: follows every session, hosts new and ended sessions (Claude Code headless stream-json, pi rpc), and
delivers phone prompts to terminal sessions through tmux, agentd's own pty relay, Claude Code's inbox socket or the
Stop hook. Permission
requests and questions reach the phone from hosted sessions and, once the hooks are installed, from terminal
sessions. Choices: `docs/decisions.md` ("agentd driving").

```sh
go build -o agentd ./cmd/agentd          # on the workstation: through ~/.cache/amtest/heavy.sh
./agentd serve --port 3457               # token and network mode from ~/.even-terminal/config.json
./agentd serve -h                        # flags
./agentd pair | qrencode -t ansiutf8     # pairing QR (the URL contains the token)
./agentd hooks install                   # add agentd's hooks to ~/.claude/settings.json (backup first)
./agentd hooks status                    # installed? secret ok? agentd answering?
./agentd hooks uninstall                 # remove only agentd's hooks
./agentd claude [args]                   # Claude Code where the phone types into it as you (pty relay; in tmux: as is)
./agentd pi [args]                       # the same for pi
./agentd resume [id]                     # go on here with a session started on the phone (default: latest here)
go test ./internal/...                   # unit tests, fixtures in testdata/
```

`POST /api/prompt` extensions: `model` (passed to a newly started process), `drive` (`tmux`, `pty`, `inbox` or
`stophook` for a terminal session), `fork:true`, `force:true` (resumes a session whose liveness is `unknown`; a session
live in a terminal is never hosted, force or not: 409 `session_live`). `/sessions` and `/status` report `liveness`, `drive` and
`canApprove`.

### One session, phone and terminal

To move between the workstation and the phone without "message from another session", start agents through
agentd (`alias claude='agentd claude' pi='agentd pi'` in the shell rc does it everywhere):

- **Terminal → phone**: `agentd claude|pi` runs the agent on a pty relay in this terminal (inside tmux it runs
  as is and the pane is used), so phone prompts are typed in as your own keys. A bare `claude` still works, but
  Claude Code shows phone prompts from its inbox as another session's message.
- **Phone → terminal**: `agentd resume` (the latest Claude or pi session of this directory, or `agentd resume
  <id prefix>`) resumes the session here; agentd ends its hosted copy as soon as the terminal has it open, and
  the phone goes on following and driving it. `claude --resume` (picker included) is noticed the same way
  through Claude Code's registry; pi only through `agentd resume`/`agentd pi --session <id>`, since pi hides
  its arguments.
- `AGENTD_WRAP=tmux agentd claude` keeps the old behaviour (a new tmux session, attached).

`GET /api/sessions` without `?provider=` merges the providers of `--session-providers` (comma list, default
`claude,pi,codex,opencode,hermes`, where a provider not installed here is left out; env `AGENTD_SESSION_PROVIDERS`, in which every
name must be served); `?provider=` still picks any one.

**"Always allow Bash" policy** (`docs/decisions.md`, "Always allow Bash policy"): auto-approves shell-command
permission requests, globally, per provider, or per session, skipping the phone for a plain, undisguised shell
command that is not on a small built-in still-ask list (`sudo`, `rm -rf`, `git push --force`, `git reset --hard`,
`git clean -f`, `dd`, `mkfs`). `GET /api/policy` and `PUT /api/policy` read and replace the global switch and the
provider overrides (persisted to `~/.config/agentd/policy.json`, `--policy` to change the path); `POST
/api/sessions/{id}/policy` sets or clears (`null`) one session's in-memory override. `/api/sessions` items and
`/api/status` gain `bashAutoAllow` (the effective value) and, only when a session has its own override,
`bashAutoAllowSession`; `/api/info` gains `"policy": true`. An auto-allowed call publishes no `permission_request`
(no card on the phone), only a `permission_result` with `"auto": true`.

**Codex (experimental, untested against the real tool)**: written from Codex's documentation and source only
(`docs/protocols/codex.md`, "Implementation"); Codex was never run against it. It is on only when `codex` is on
PATH (`--codex-bin`) or `~/.codex` exists (`--codex-home`, `$CODEX_HOME`); elsewhere `provider=codex` answers 501 as
before. Its sessions and its `/info` carry `"experimental": true`.

**opencode (experimental, untested against the real tool)**: written from opencode's documentation and source only
(`docs/protocols/opencode.md`, "Implementation"); opencode was never run against it. It is on only when `opencode` is
on PATH (`--opencode-bin`) or its data directory exists (`--opencode-data`, default `~/.local/share/opencode`);
elsewhere `provider=opencode` answers 501. It talks to the user's shared opencode service (found through
`~/.local/state/opencode/service.json`, `--opencode-state`), else to a private `opencode serve` it starts for a prompt.
Its sessions and its `/info` carry `"experimental": true`.

**Hermes Agent (experimental, untested against the real tool)**: written from Hermes' documentation and source only
(`docs/protocols/hermes.md`, "Implementation"); Hermes was never run against it. It is on only when `hermes` is on
PATH (`--hermes-bin`) or its profile directory exists (`--hermes-home`, default `$HERMES_HOME` or `~/.hermes`);
elsewhere `provider=hermes` answers 501. agentd is a client of the profile's gateway (found through its control
socket); it never starts one unless `--hermes-start-gateway` (which may also start your messaging bots). A session
another Hermes client holds is only typed into by tmux. Its sessions and its `/info` carry `"experimental": true`.

Hosted sessions: a permission request or question the phone leaves unanswered for `--approval-timeout` (default
`30m`, `0` = never) is denied (Claude Code gets a deny saying the phone did not answer; pi's confirm gets
`false`, its other dialogs are cancelled) and its card closes with `permission_result` decision `expired`.
Terminal sessions keep `--hook-wait`.

Hosted pi loads agentd's approval extension (`-e ~/.config/agentd/pi-approval.ts`, embedded in the binary,
rewritten 0600 whenever it differs): every tool call except the read-only `read`, `grep`, `find`, `ls`,
`tool_search` and `codemode` (MCP and extension tools included) asks the phone first and is blocked unless
allowed. A hosted pi does not start when the file cannot be written or HOME is unset, and is ended when it does
not report the extension loaded within 15 s or the extension reports an error.

## Install as a service

`contrib/agentd.service` is a systemd user unit (`agentd serve`, restarted on failure except a configuration error,
exit 2). It holds no secrets and no flags: token, port and network mode come from `~/.even-terminal/config.json`.
Switching over from even-terminal (decision S9):

```sh
go build -o ~/.local/bin/agentd ./cmd/agentd             # through ~/.cache/amtest/heavy.sh on the workstation
~/.local/bin/agentd hooks install                         # backs up ~/.claude/settings.json first
install -Dm644 contrib/agentd.service ~/.config/systemd/user/agentd.service
systemctl --user daemon-reload
# stop even-terminal now: both use port 3456
systemctl --user enable --now agentd
systemctl --user status agentd
journalctl --user -u agentd -f                            # logs
loginctl enable-linger "$USER"                            # optional: keep it running while logged out
```

To go back: `systemctl --user disable --now agentd`, `~/.local/bin/agentd hooks uninstall`, start even-terminal.

## Install

- **Release binary** (Linux amd64/arm64, static): download `agentd-linux-<arch>` and `SHA256SUMS` from the
  [releases](https://github.com/prototux/agentd/releases), check with `sha256sum -c --ignore-missing SHA256SUMS`,
  then `install -m 0755 agentd-linux-amd64 ~/.local/bin/agentd`.
- **From source**: `go install github.com/prototux/agentd/cmd/agentd@latest` (Go 1.27).
- **Container** (`ghcr.io/prototux/agentd`): for trying the API only. agentd follows sessions through the host's
  `~/.claude`, `~/.pi`, `/proc` and tmux, so a real setup runs the binary directly.

Then see "Install as a service" above, and pair the phone with `agentd pair | qrencode -t ansiutf8`.
The Android client is [remote-agents](https://github.com/prototux/remote-agents).

## Licence

GPL-3.0-or-later. agentd speaks even-terminal's network protocol and was written from its protocol description
only; it contains no even-terminal code and is not affiliated with Even Realities, Anthropic or the pi authors.
