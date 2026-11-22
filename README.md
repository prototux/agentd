# agentd

Drop-in replacement for even-terminal (same API, token and port) that also follows Claude Code and pi sessions
running in a terminal. Design: `../docs/server-design.md`; observed protocols: `../docs/server-protocols.md`;
decisions: `../docs/decisions.md`.

Status: follow-only. Sessions are listed with their real liveness and status, and their transcripts are streamed
as even-terminal events; prompts, approvals, answers and interrupts are not implemented yet (501, or 409
`session_live` for a prompt to a session that runs in a terminal).

```sh
go build -o agentd ./cmd/agentd          # on the workstation: through ~/.cache/amtest/heavy.sh
./agentd serve --port 3457               # token and network mode from ~/.even-terminal/config.json
./agentd serve -h                        # flags
./agentd pair | qrencode -t ansiutf8     # pairing QR (the URL contains the token)
go test ./internal/...                   # unit tests, fixtures in testdata/
```
