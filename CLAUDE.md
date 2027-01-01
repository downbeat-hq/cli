# Working on the downbeat CLI

Public repository (Apache 2.0): never commit infrastructure details, server
addresses, internal hostnames, keys or anything else from the private
`portal` and `infra` repositories.

- One binary, `cmd/downbeat`: `run`, `ping`, `checks`, `whoami`, `mcp`.
- It talks only to the documented Downbeat REST API and ping protocol
  (`/docs/api` in the app). When the API changes, change `internal/api`
  and the fake in `internal/fake` together.
- `downbeat run` must never stop a job from running or change its exit
  status because Downbeat is unreachable.
- MCP tools live in `mcpserver`, a public package. Those for checks are
  written by hand in `server.go`, each with a test. `openapi.go` makes one for
  every other operation in the public API description, which is
  `internal/openapi/openapi.json` for `downbeat mcp`. Tools that change
  something are left out by `--read-only`, and none may change billing.
  Another module can import the package to serve many callers over HTTP, so it
  sends nothing about the machine, exports no type of `internal/`, and keeps no
  key from one call to the next. `internal/importer` tests it from that side.
- When the API changes, refresh the description and run the tests:
  `curl -fsS https://app.downbeat.sh/api/v1/openapi.json | jq . > internal/openapi/openapi.json`.
  New operations become tools by themselves. Add them to the table in
  `README.md`. A test fails when an operation has neither a tool nor a reason
  in `leftOut`, when a tool for checks lacks a field, and when the
  description holds something `openapi.go` has no rule for.
- Before pushing: `gofmt -l .`, `go vet ./...`, `go tool staticcheck ./...`,
  `go test -race ./...`.
- Releases: raise `VERSION` and merge. Do not push tags.
