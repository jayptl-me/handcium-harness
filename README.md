<p align="center">
  <img src="assets/logo.png" width="112" alt="Handcium Harness logo">
</p>

<h1 align="center">Handcium Harness</h1>

<p align="center">
  <strong>Let your web chats work on your computer, from the sites you already use.</strong>
</p>

<p align="center">
  <a href="https://github.com/jayptl-me/handcium-harness/actions/workflows/ci.yml"><img src="https://github.com/jayptl-me/handcium-harness/actions/workflows/ci.yml/badge.svg" alt="CI status"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/licence-MIT-blue" alt="MIT licence"></a>
</p>

It works in two directions:

| | What it does | Command |
|---|---|---|
| **Agent** | Your editor sends a task, and the work is done by a web chat you are signed in to. | `handcium-harness agent` |
| **Hands** | A web chat reads files, edits them and runs commands on your computer, within limits you set. | `handcium-harness hands` |

To let an agent control your browser instead, see the sister project
[Handcium](https://github.com/jayptl-me/handcium). Each one works without the other.

## Install

You need Go 1.27.5 or newer.

```bash
git clone https://github.com/jayptl-me/handcium-harness
cd handcium-harness
go build -o bin/handcium-harness ./cmd/handcium-harness
./bin/handcium-harness setup
```

`setup` opens a guided page in your browser. On a server, use `setup --cli`.

## Commands

| Command | What it does |
|---|---|
| `setup` | Guided setup, in the browser or with `--cli` |
| `agent` | Agent Client Protocol server for supported editors |
| `hands --session <id> --cwd <dir>` | File and command tools for one session and one folder |
| `hands allow --session <id> --cwd <dir> --minutes 15 --write --run` | Allow writing and commands for a limited time |
| `models refresh` | Read the current model list from each chat site |
| `web on`, `web off`, `web status` | Turn web access on or off (macOS) |

Without `hands allow`, a session can read its folder and use read-only Git, nothing more.

## Connect a supported web chat

Web chats need a public address. Tailscale Funnel gives you one for free.

```bash
openssl rand -hex 32 > ~/.config/handcium-http-token
chmod 600 ~/.config/handcium-http-token

handcium-harness hands --session hands-http --cwd /path/to/project \
  --http 127.0.0.1:9888 --token-file ~/.config/handcium-http-token \
  --public-url https://<computer>.<tailnet>.ts.net

tailscale funnel --bg 9888
```

Then add `https://<computer>.<tailnet>.ts.net/mcp` as a custom connector:

- For a chat with a **Customize** menu: **Connectors**, **Add custom connector**.
- For a chat with direct connector settings: **Connectors**, **New connector**, **Custom MCP Connector**.

A sign-in page opens. Paste the contents of your token file there. The token works only on
that page, so do not add it to the connector as a key or header.

## Turn web access on and off

On a Mac, one command controls every connection:

```bash
handcium-harness web on --hours 2   # 8 hours at most
handcium-harness web status
handcium-harness web off
```

It turns itself off when the time is up. The three launchd files it starts belong in
`~/.local/state/handcium-hands/web/`, not in `~/Library/LaunchAgents`, so none of the three
starts at login. Setup's own background service is separate: it is installed into
`~/Library/LaunchAgents` and does start at login, keeping the loopback HTTP door alive.

A connected chat can use one folder and read-only commands. Two settings in those files
allow more:

| Setting | Effect |
|---|---|
| `HANDCIUM_ROOTS=/` | Read and write the whole computer |
| `HANDCIUM_HANDS_MODE=work` | Run ordinary commands inside the macOS sandbox |

Even with both, a chat cannot open Handcium's own sign-in, permission and on/off files,
change login programs, or run `sudo` or `launchctl`. Plain `git push` and merging pull
requests are refused too, but a determined command could get around that check. A chat with
these settings can read everything you can, passwords included. Turn access off when you
finish.

## How the code is organised

| Folder | Contents |
|---|---|
| `agent/`, `loop/`, `turn/` | The agent, its tool loop and one chat turn |
| `sites/`, `models/` | What each chat site looks like and which models it offers |
| `hands/` | File, command and Git tools |
| `internal/browserdriver/` | Browsers it can start itself: rod, chromedp and Playwright |
| `tabdriver/` | Uses a running Handcium bridge instead |
| `setup/`, `desktop/` | The setup page and its desktop app |

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for building and testing, and
[SECURITY.md](SECURITY.md) to report a security problem privately.

Community links: [Code of conduct](CODE_OF_CONDUCT.md), [support](.github/SUPPORT.md),
and [changes](CHANGELOG.md).

## Licence

[MIT](LICENSE), by Jay Patel.
