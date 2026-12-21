# Handcium Harness

Independent AI web-chat agent, computer-access MCP tools server (`hands`), and
adaptive browser-driver GUI for **ChatGPT, Claude, Gemini, and Mistral**.

`handcium-harness` is intentionally separate from [handcium](https://github.com/jayptl-me/handcium)
(the Chromium browser extension + bridge MCP server). Either project works on its own.

## What is inside

- `agent/` — ACP agent over stdio for driving web chats with per-site model discovery
- `hands/` — session-and-directory-bound MCP tools server (`read_file`, `write_file`, `edit_file`, `run_command`, read-only git)
- `sites/`, `models/`, `turn/`, `loop/`, `core/`, `mcpclient/` — chat driving, model catalog & refresh logic
- `internal/browserdriver/` — standalone browser drivers (`rod`, `chromedp`, `playwright-go`)
- `tabdriver/` — optional HTTP client for talking to a running `handcium` loopback bridge
- `cmd/handcium-harness/` — main CLI (`agent`, `hands`, `models`)
- `cmd/handcium-harness-gui/` — local login & model-discovery UI

## Subcommands

```bash
handcium-harness agent
handcium-harness hands --session <id> --cwd <dir>
handcium-harness hands allow --session <id> --cwd <dir> --minutes 15 --write --run
handcium-harness models refresh
```

## Development

```bash
go mod tidy
go vet ./...
go test ./...
```

## Security

Do not commit tokens, `.env` files, or browser profile directories. See [SECURITY.md](SECURITY.md).

## Licence

MIT. See [LICENSE](LICENSE).
