# Contributing

Bug reports, fixes and support for more chat sites are welcome. For anything larger than a
small fix, open an issue first so we can agree on the approach.

## Build and test

You need Go 1.27.5 or newer. The browser tests also need Chromium.

```bash
go build -o bin/handcium-harness ./cmd/handcium-harness
go vet ./...
go test ./...
```

## Before you open a pull request

- Branch from `main` and keep to one topic.
- A bug fix comes with a test that failed before the fix.
- Run `gofmt`, `go vet` and the tests, and paste the result.
- Leave out tokens, browser profiles, personal paths and machine names.
- Keep this project independent of the `handcium` repository.

Pull requests are squashed when merged, so the title becomes the commit message. Say what
changes for the person using it, for example "Keep the chat open when a model list is empty".
