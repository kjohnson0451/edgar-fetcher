# edgar-fetcher

@../edgar-docs/project-context.md

## Commands
- Check everything CI checks: `go build ./... && go vet ./... && go test ./... -v`
- Regenerate types: `make generate`

## This repo
- `filing_envelope_generated.go` is generated. Don't edit it.
- Send every SEC request through `edgarClient.Do`. It applies the rate limit
  and User-Agent.
- Polling logic talks to the `FilingPublisher` interface, never to `net/http`
  directly.
- One bad filing must not stop the rest of the batch.
- Relevant ADRs: 0007, 0008, 0009.
