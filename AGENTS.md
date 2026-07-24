# AGENTS.md

## Scope

These instructions apply to the entire repository. A more specific
`AGENTS.md` in a subdirectory takes precedence for files below it.

Before editing:

1. Confirm `pwd` is inside the intended Barks worktree.
2. Read the closest applicable `AGENTS.md`.
3. Preserve unrelated user changes in a dirty worktree.
4. If `.codegraph/` exists, use `codegraph explore "<question>"` before
   `rg`, `find`, or broad file reads when locating or understanding code.

## Project Overview

Barks is a Go daemon that polls notification sources and sends ordered push
notifications through [Bark](https://bark.day.app). It currently supports:

- V2EX notifications with pagination, rate-limit adaptation, and token renewal.
- RSS/Atom subscriptions stored in SQLite and managed through a CLI.
- Optional Bark-compatible AES encryption with a fresh IV per push.
- Per-source SOCKS4, SOCKS5, SOCKS5h, or HTTP proxies.

The repository is a single Go module named `barks`. SQLite uses
`github.com/mattn/go-sqlite3`, so builds require CGO and a working C
compiler.

## Runtime Architecture

```text
main.go
  ├─ parse CLI or load config.yaml
  ├─ open <state_dir>/barks.db
  ├─ initialize Bark client
  └─ start one goroutine per enabled source
       ├─ Fetch(ctx)
       ├─ push each notification with up to 3 attempts
       ├─ acknowledge only after Bark accepts it
       └─ wait for the source interval or a source-specific wake-up
```

SIGINT and SIGTERM cancel the shared context. Cancellation must propagate
through source requests, Bark requests, proxy dialing, retry waits, and polling
waits before the main goroutine exits.

## Repository Map

| Path | Purpose |
|------|---------|
| `main.go` | Daemon lifecycle, source runner, retry, shutdown |
| `rss_cli.go` | `rss list/add/del/import/export` commands |
| `sources/source.go` | Source and optional delivery/wait interfaces |
| `sources/v2ex.go` | V2EX polling, token lifecycle, rate limits |
| `sources/rss.go` | RSS/Atom polling, parsing, deduplication |
| `internal/bark/` | Bark HTTP client and encryption |
| `internal/config/` | YAML loading, defaults, validation |
| `internal/logging/` | Structured `log/slog` configuration and source helpers |
| `internal/store/` | SQLite key/value state and RSS subscriptions |
| `internal/opml/` | OPML import/export |
| `internal/proxy/` | Per-source proxy transports |
| `config.yaml.example` | User-facing configuration reference |
| `contrib/systemd/` | Example `systemd --user` unit |

Tests live beside the code they cover and use the `*_test.go` suffix.

## Setup and Commands

Requirements:

- Go 1.26.4 or newer.
- CGO enabled.
- A C compiler compatible with `go-sqlite3`.

```bash
go mod download
go build -o barks .
cp config.yaml.example config.yaml
```

Common checks:

| Task | Command |
|------|---------|
| Format changed Go files | `gofmt -w <files>` |
| List unformatted Go files | `gofmt -l $(rg --files -g '*.go')` |
| Focused package test | `go test -v -race ./sources` |
| Focused test | `go test -v -race ./sources -run TestFetchPaginatesUntilLastID` |
| Full test suite | `go test -v -race -short ./...` |
| Static analysis | `go vet ./...` |
| Build all packages | `go build -v ./...` |
| Whitespace check | `git diff --check` |

If the configured Go proxy is broken, override it for one command instead of
changing the user's global Go environment:

```bash
GOPROXY=https://proxy.golang.org,direct go test -v -race -short ./...
```

## Development Workflow

1. Use CodeGraph to locate the symbols and call paths affected by the change.
2. Read the implementation and adjacent tests before editing.
3. Make the smallest behavior-focused change.
4. Add or update tests for every new or changed code path.
5. Run the narrowest relevant test immediately after editing.
6. Run the full race-enabled suite when shared code or more than two files
   change.
7. Run `go vet ./...`, `go build -v ./...`, formatting checks, and
   `git diff --check` before committing.
8. Show actual command output before claiming validation succeeded.

Documentation-only changes do not require the Go suite unless they alter
documented behavior or commands. At minimum, run `git diff --check` and
verify referenced files and literal command paths.

Do not add dependencies, change public interfaces, modify CI/CD, run live
external-service tests, or start a repository-wide refactor without asking
first.

## Core Contracts

### Source lifecycle

Every source implements:

```go
type Source interface {
    Name() string
    Interval() time.Duration
    Fetch(context.Context) ([]Notification, error)
}
```

Optional interfaces:

- `DeliveryAcknowledger` advances durable source state after a successful
  Bark push.
- `IntervalWaiter` lets a source wake before its normal interval; RSS uses it
  to react to database subscription changes.

Return notifications oldest-first so the newest push arrives last and appears
at the top of Notification Center. Do not advance delivery state before Bark
accepts a notification. If a push or acknowledgement fails, stop the batch so
the remaining items retain their order on retry.

### Cold starts and persistence

- A missing V2EX `last_id` means cold start. Record the first page's
  high-water mark without pushing history.
- A stored V2EX `last_id` of `0` means initialization already completed
  with no history.
- Each RSS subscription cold-starts independently and records existing entries
  without pushing them.
- RSS entries become durable pending items before `Fetch` returns them and
  move to seen state only in `Acknowledge`.
- Prefer possible duplicate delivery after a failed state write over silently
  losing a notification.

SQLite runs in WAL mode with a five-second busy timeout. The database file is
mode `0600`; its parent directory is mode `0700`. Schema changes must be
forward-only and automatically migrate existing databases. Never delete or
rewrite migration behavior merely to simplify a test.

### RSS/Atom

- SQLite is authoritative for subscriptions; OPML is import/export only.
- Long CLI options require `--`; preserve the standalone `rss export -`
  stdout destination.
- `rss add` accepts an optional title. Missing titles remain automatic and
  are refreshed from feed metadata.
- CLI titles, OPML titles, and migrated legacy titles are user-controlled and
  must not be overwritten by feed metadata.
- Preserve ETag and Last-Modified conditional requests and `304 Not Modified`
  handling.
- Persist each feed's adaptive interval, next-fetch time, and consecutive
  failure count in its existing JSON state. New entries reset to the minimum;
  unchanged feeds and failures back off to `max_interval`.
- Honor `Cache-Control`, `Expires`, and `Retry-After` when they extend the
  local schedule, capped at seven days. Do not delay delivery retries merely
  because the feed itself is not due.
- Keep response-size, text-length, concurrency, and seen-entry bounds.
- Subscription mutations must increment the SQLite revision so a running
  daemon notices committed changes without restart.

### V2EX

- After cold start, paginate until an item reaches `last_id`.
- Refuse a partial batch when the 100-page safety bound is exhausted.
- Parse `X-Rate-Limit-*` headers even on HTTP errors when available.
- At five or fewer requests remaining, wait for reset; at 30% or less, spread
  requests across the remaining window.
- Only `everything` tokens can renew automatically. New tokens receive the
  maximum 180-day lifetime.
- Never log full tokens. Persist renewed-token state with the configured-token
  fingerprint so changing the configured token invalidates stale state.

### Bark encryption

- Generate a fresh alphanumeric IV for every encrypted push.
- Use 12 bytes for GCM and 16 bytes for CBC/ECB.
- Send the IV as the raw form value; base64-encode only the ciphertext.
- GCM output is `ciphertext || authentication tag`.
- The legacy configured `iv` field remains accepted but ignored for
  compatibility.
- Treat both non-2xx HTTP status and Bark JSON responses with `code != 200` as
  failures.

### Proxy behavior

Proxy configuration belongs under each source. Supported types are
`socks4`, `socks5`, `socks5h`, and `http`. Preserve context
cancellation while dialing. Invalid enabled proxy configuration must fail
config validation rather than silently changing the requested route.

## Adding a Source

1. Add `sources/<name>.go` and implement `Source`.
2. Implement `DeliveryAcknowledger` when the source has durable ordered
   delivery state.
3. Implement `IntervalWaiter` only when the source needs an early wake-up.
4. Add and validate the source config in `internal/config/config.go`.
5. Register the source in `runDaemon`.
6. Store private persistence in `internal/store/` or use
   `Store.Get/Set("<service>", ...)` for simple key/value state.
7. Add focused tests for cold start, deduplication, ordering, failures,
   cancellation, and persistence.
8. Update `config.yaml.example` and the user-facing README.

## Go Style

- Follow Go 1.26 idioms and standard-library conventions.
- Keep packages internal unless an exported public package is explicitly
  required.
- Use descriptive names; avoid one-letter identifiers outside conventional
  short loops.
- Wrap errors with operation context using `fmt.Errorf("operation: %w", err)`.
- Use `internal/logging` for structured `log/slog` output. Put the source in
  the `source` attribute and use stable key/value attributes instead of text
  prefixes or interpolated details.
- Pass `context.Context` through blocking network and wait operations.
- Keep comments focused on contracts or non-obvious reasoning.
- Do not edit generated files, `vendor/`, or external dependency trees.

## Security and User Data

- Never commit `config.yaml`, device keys, V2EX tokens, encryption keys,
  exported personal OPML files, or SQLite state.
- Test fixtures must use synthetic credentials and local `httptest` servers.
- Do not send a live Bark notification or contact a real authenticated API
  unless the user explicitly requests it.
- Preserve restrictive database and service permissions. The example systemd
  unit uses `UMask=0077`.

## Commits and Pull Requests

- Use atomic Conventional Commits: `type(scope): imperative summary`.
- Keep the subject at 50 characters when practical and never exceed 72.
- Do not mix unrelated user changes into a commit.
- Do not commit secrets, local tool caches, CodeGraph databases, or generated
  artifacts.
- Do not push directly to `main` or `master`; use a branch and pull request
  when publication is requested.
- For agent-created branches, continue through PR creation, checks and review
  inspection, merge, and local default-branch synchronization unless the user
  asks to stop earlier.
- Default to squash merge after required checks pass and all review threads
  are resolved.
- Use a merge commit only when preserving multiple atomic commits, commit
  signatures, or branch topology is intentional.
- Never use rebase merge unless explicitly requested.
- Force-push only with `--force-with-lease`.
- Do not amend published commits or resolve review threads unless explicitly
  requested.
