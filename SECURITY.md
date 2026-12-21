# Security Policy

## Reporting a vulnerability

Please open a private security advisory on GitHub rather than a public issue.
Never include live tokens, cookies, API keys, or browser profile files in reports.

## Scope & safety rules

- `hands` binds every MCP server to an explicit `--session` and `--cwd`. Write and
  shell tools fail closed unless explicitly granted for that session and directory.
- Browser profiles store live session cookies locally and must never be committed
  or shared.
