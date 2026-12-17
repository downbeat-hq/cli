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
- MCP tools live in `internal/mcpserver`; every tool needs a test there.
  Tools that change something are left out by `--read-only`.
- Before pushing: `gofmt -l .`, `go vet ./...`, `go tool staticcheck ./...`,
  `go test -race ./...`.
- Releases: raise `VERSION` and merge. Do not push tags.
