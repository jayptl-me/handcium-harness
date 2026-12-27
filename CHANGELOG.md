# Changelog

## Unreleased

- `handcium-harness ask < question` asks one question in a new ChatGPT chat, prints the answer with its sources and deletes that chat, also when it is cut off.
- ChatGPT's own page components (cards, tables with `<Link>`, `<Cite>` marks, small loops) arrive as plain Markdown with real source links.
- A swallowed click on Send is repeated while the message is still in the box.
- The chat may use its own web search; before, it was told to ignore it.
- The first message after a quiet hour waits until the browser bridge is up again instead of failing.
- Notes on limits and recoveries live in `~/.local/state/handcium-harness`, one folder per browser profile. Before, they landed in the open project.
- A ChatGPT answer that comes in several messages arrives whole. Before, only the last part did.
- An answer that talks about rate limits no longer pauses the account for an hour.
- A turn is not given up while the page shows it is still working, such as during a long web search.
- Clients that speak protocol 2 (T3 Code) see a turn end. Before, every job stayed "running" for ever, and a failed one never showed as failed.
- A closed thread deletes the web chats it opened; one nobody touched for a day is cleaned up later. `HANDCIUM_KEEP_CHATS=1` keeps them.
- The answer arrives once. What the page shows on the way is sent as thinking.
- A second message in a chat whose tab the browser had put to sleep wakes the tab instead of failing.
- `/delete-chat` deletes the web chats a session opened itself, and only those (ChatGPT and Claude).
- ChatGPT opens an empty chat again. On accounts with a dot, the old address led to the dot's page; nothing is typed there now.
- "Thinking" and "still waiting" lines no longer end up inside the answer.
- A chat started from any project folder finds the browser bridge's key, and a missing key is explained in plain words.
- Web access can be turned on for a set time and turns itself off.
- A chat can be given the whole computer. Handcium's own access files stay blocked.
- The browser bridge's token files are blocked the same way, wherever the checkout sits.
- Outside MCP servers receive only the settings they need, not your whole environment.
- Mistral can connect again: its new sign-in address is allowed.
- Commands started by a chat end when its access ends.
- Checks run on every change.
