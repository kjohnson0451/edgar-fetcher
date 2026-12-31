# edgar-fetcher

Go service in Edgar Pipeline that finds new Form 4 filings in SEC's daily
index files and sends each one to `edgar-parser`.

## How it works

Each poll checks the daily index for today and the 3 days before it, in
Eastern time. For each filing it hasn't already handled, it downloads the XML
and posts a `FilingEnvelope`, defined in `edgar-schemas`, to `edgar-parser`.

A filing or index that fails is logged and doesn't stop the others. A missing
index is normal on weekends and holidays, and before SEC publishes the day's
file.

| `edgar-parser` response | What `edgar-fetcher` does |
|---|---|
| 2xx | Marks the filing done |
| 422 | Logs the reason, marks the filing done, and doesn't retry |
| Anything else, or no response | Logs it and retries on later polls, while the filing's index is within the 4 days |

Filings already handled are remembered only in memory, so a restart sends
every filing from the 4 days again.

Never run more than one replica. Each one would send the same filings, and
together they could exceed SEC's request limit.

## Configuration

| Variable | Default | Description |
|---|---|---|
| `EDGAR_USER_AGENT` | Required | Identifies you to SEC. Include a contact email, such as `EdgarPipeline/0.1 (you@example.com)` |
| `PARSER_URL` | `http://edgar-parser-svc:8000/api/v1/filings` | Where filings are sent |
| `POLL_INTERVAL` | `15m` | How long to wait between polls, such as `30s` or `15m` |
| `EDGAR_BASE_URL` | `https://www.sec.gov` | Where index files and filings are downloaded from |

## Run locally

Requires the Go version in `go.mod`, or newer, and `edgar-parser` running on
port 8000. See its README.

This sends real requests to SEC and starts downloading up to 4 days of
filings. Press Ctrl+C to stop it.

```bash
EDGAR_USER_AGENT="EdgarPipeline/0.1 (you@example.com)" \
PARSER_URL=http://localhost:8000/api/v1/filings \
go run .
```

## Test

```bash
go build ./... && go vet ./... && go test ./... -v
```

The tests don't contact SEC.

## Regenerate types

`filing_envelope_generated.go` is generated from the `edgar-schemas` tag set by
`SCHEMA_TAG` in the `Makefile`. Don't edit it by hand. After changing the tag,
run:

```bash
make generate
```
