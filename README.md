<p align="center">
  <img src="assets/logo.png" width="112" alt="Handcium logo">
</p>

# Handcium Harness

Independent AI web-chat agent, computer-access MCP tools server (`hands`), and
adaptive browser-driver GUI for **ChatGPT, Claude, Gemini, and Mistral**.

`handcium-harness` is intentionally separate from [handcium](https://github.com/jayptl-me/handcium)
(the Chromium browser extension + bridge MCP server). Either project works on its own.

## Quick start (guided setup wizard)

```bash
handcium-harness setup        # opens an animated local setup wizard in your browser
handcium-harness setup --cli  # headless terminal wizard for SSH / servers
```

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

### Remote HTTPS MCP for Claude.ai & Mistral Le Chat ($0 via Tailscale Funnel)

```bash
# 1. Create a strong token file (read, never print)
openssl rand -hex 32 > ~/.config/handcium-http-token && chmod 600 ~/.config/handcium-http-token

# 2. Run hands over Streamable HTTP (Bearer auth + built-in OAuth 2.1 PKCE)
handcium-harness hands --session hands-http --cwd /path/to/project \
  --http 127.0.0.1:9888 --token-file ~/.config/handcium-http-token \
  --public-url https://<your-mac>.<tailnet>.ts.net

# 3. Expose with Tailscale Funnel (free Personal tier, permanent HTTPS URL)
tailscale funnel --bg 9888
```

- **Claude.ai (Free plan allows 1 custom connector):** Customize → Connectors → Add custom connector → `https://<your-mac>.<tailnet>.ts.net/mcp` (triggers OAuth PKCE; enter your token file contents on the consent form).
- **Mistral Le Chat:** Connectors → `+ Add Connector` → Custom MCP Connector → same `/mcp` URL with `Authorization: Bearer <token>`.
- Same 15-min fail-closed `hands allow` gate applies to writes, shell commands, and `box`.

### Web access on and off (macOS)

```bash
handcium-harness web on --hours 2   # start tunnel, tunnel-pro, hands-http (max 8h)
handcium-harness web status         # on/off per door, time left, public address
handcium-harness web off            # stop all three jobs and remove grants
```

By default a web chat reaches one folder and read-only commands. Two settings in the plist
files widen that:

- `HANDCIUM_ROOTS=/` lets it read and write the whole computer.
- `HANDCIUM_HANDS_MODE=work` lets it run ordinary commands inside the macOS sandbox.

Even then it cannot open Handcium's own sign-in, grant and on/off files, change login
programs, or run `sudo` and `launchctl`. `git push` and creating or merging pull requests are
refused when written plainly; treat that as a seat belt, not a lock. Everything else you can
read, a connected chat can read too, so turn web access off when you are done.

Put the three launchd plist files in `~/.local/state/handcium-hands/web/`
(never `~/Library/LaunchAgents`). `web on` bootstraps them with `launchctl`,
writes matching write+run grants, checks the local `/healthz` doors on ports
8080, 8081 and 9888, and starts one detached auto-off timer. `web off` stops
the jobs, removes the grants and cancels the timer; a second `web on` replaces
the timer.

## Development

```bash
go mod tidy
go vet ./...
go test ./...
```

## Security

Do not commit tokens, `.env` files, or browser profile directories. See [SECURITY.md](SECURITY.md).

## Licence

Handcium Harness is made and maintained by Jay Patel, under the [MIT licence](LICENSE).
