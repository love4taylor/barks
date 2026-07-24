# Barks

[![Go](https://img.shields.io/badge/Go-1.26.4-00ADD8?logo=go)](https://go.dev)
[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

> A personal notification aggregator daemon — poll APIs, push to [Bark](https://bark.day.app).

Barks watches APIs and RSS/Atom feeds and delivers real-time push notifications to your iPhone through Bark. Designed as a lightweight, single-binary daemon that respects API rate limits and keeps your credentials encrypted.

## Features

- **V2EX notifications** — polls your V2EX notification feed and pushes replies/references in real time
- **RSS/Atom subscriptions** — imports OPML, auto-detects feed formats, and conditionally polls with ETag/Last-Modified
- **End-to-end encryption** — AES-128/192/256 with CBC, ECB, or GCM, matching the Bark app's built-in encryption
- **Per-source proxy** — each notification source can route through its own SOCKS4/5/5h or HTTP proxy
- **Rate-limit aware** — reads `X-Rate-Limit-*` headers and dynamically backs off to stay under quotas
- **Auto token renewal** — detects expiring V2EX tokens and rotates them before they go stale
- **SQLite persistence** — acknowledges delivered notifications and persists token state across restarts
- **Extensible** — add a new notification source by implementing one Go interface

## Installation

```bash
git clone https://github.com/love4taylor/barks.git
cd barks
go build -o barks .
```

Requires Go 1.26.4 or newer.

## Quick Start

1. Copy the example config and fill in your credentials:

```bash
cp config.yaml.example config.yaml
```

2. Edit `config.yaml` with your Bark device key and V2EX token:

```yaml
bark:
  key: "your_bark_device_key"

sources:
  v2ex:
    enabled: true
    token: "your_v2ex_api_token"
    interval: 120
```

3. Run:

```bash
./barks
```

On first launch, Barks records your existing notifications as "seen" without pushing them — only genuinely new notifications will trigger a push.

To enable RSS/Atom, set `sources.rss.enabled: true`, then add or import subscriptions before or while the daemon is running:

```bash
./barks rss import subscriptions.opml
./barks rss add --title "Example" https://example.com/feed.xml
./barks rss list
```

Subscription commands update the SQLite database in `state_dir`. A running daemon detects committed subscription changes within about one second; no restart is required.

## Running as a systemd User Service

The example user service runs Barks from `~/.local/bin` and loads its configuration from `$XDG_CONFIG_HOME/barks/config.yaml` (`~/.config/barks/config.yaml` when `XDG_CONFIG_HOME` is unset). Install it with:

```bash
export XDG_CONFIG_HOME="${XDG_CONFIG_HOME:-$HOME/.config}"

install -Dm755 barks "$HOME/.local/bin/barks"
install -Dm600 config.yaml.example "$XDG_CONFIG_HOME/barks/config.yaml"
install -Dm644 contrib/systemd/barks.service \
  "$XDG_CONFIG_HOME/systemd/user/barks.service"

systemctl --user daemon-reload
systemctl --user enable --now barks.service
```

Inspect service status and logs with:

```bash
systemctl --user status barks.service
journalctl --user -u barks.service -f
```

The service uses systemd's `%E` specifier for the user configuration directory, so RSS/Atom management commands should use the same configuration path:

```bash
barks -config "$XDG_CONFIG_HOME/barks/config.yaml" rss list
barks -config "$XDG_CONFIG_HOME/barks/config.yaml" rss import subscriptions.opml
```

To keep the user service running after logout, optionally enable lingering (this may require administrator authorization):

```bash
loginctl enable-linger "$USER"
```

## Encryption

Barks supports the same AES encryption as the Bark app. To enable:

1. Generate a key:

```bash
# AES128 + GCM
openssl rand 256 | LC_ALL=C tr -dc 'A-Za-z0-9' | head -c 16  # key
```

2. Enter the same key in the Bark app (Settings → Encryption) and `config.yaml`:

```yaml
bark:
  key: "your_bark_device_key"
  encryption:
    enabled: true
    algorithm: "AES128"
    mode: "GCM"
    key: "generated_16_char_key"
```

> [!TIP]
> GCM is recommended. Barks generates a fresh 12-byte GCM IV or 16-byte CBC/ECB IV for every push and sends the raw IV in the request. The key must match the Bark app exactly.

## Proxy

Each source can route through its own proxy:

```yaml
sources:
  v2ex:
    token: "..."
    proxy:
      enabled: true
      type: "socks5"      # socks4 / socks5 / socks5h / http
      host: "127.0.0.1"
      port: 1080
      # username: ""      # optional
      # password: ""      # optional
```

## RSS/Atom subscriptions

SQLite is the source of truth for RSS/Atom subscriptions. OPML is only an import/export format, so the daemon does not depend on an OPML file remaining in place.

```bash
# List subscriptions and their numeric IDs
./barks rss list

# Add a subscription
./barks rss add --title "Project releases" https://example.com/releases.atom

# Title is optional; the feed title is detected and stored after the first successful fetch
./barks rss add https://example.com/feed.xml

# Optional metadata and OPML folder path
./barks rss add --title "News" --site-url https://example.com/ --folder "Tech/News" https://example.com/feed.xml

# Delete by the ID shown by list
./barks rss del 3

# Incrementally import OPML (add new feeds, update existing metadata, delete nothing)
./barks rss import subscriptions.opml

# Export all database subscriptions; use - for stdout
./barks rss export subscriptions.opml
./barks rss export -
```

Place the global config option before the command when using a non-default config path:

```bash
./barks -config /etc/barks/config.yaml rss list
```

Each feed performs a cold start independently: existing entries are recorded without being pushed, including feeds added while the daemon is running. Newly discovered entries are durably staged in SQLite before Bark delivery and acknowledged one by one after Bark accepts them. Pending entries therefore survive Bark failures, HTTP `304 Not Modified` responses, and daemon restarts. Feed bodies are converted from HTML to plain text and truncated for notification delivery.

`--title` is optional. A subscription added without it is shown as `(auto)` until the first successful fetch, when Barks stores the feed-provided title and fills an empty site URL. Automatic titles may follow later feed-title changes. A title explicitly supplied with `--title`, or supplied by an imported OPML outline, is marked as user-controlled and is never overwritten by feed metadata. Existing databases are migrated automatically; pre-migration titles are preserved as user-controlled titles.

## Configuration

| Field | Description | Default |
|-------|-------------|---------|
| `bark.key` | Bark device key (required) | — |
| `bark.encryption.enabled` | Enable AES encryption | `false` |
| `bark.encryption.algorithm` | `AES128`, `AES192`, or `AES256` | — |
| `bark.encryption.mode` | `CBC`, `ECB`, or `GCM` | — |
| `bark.encryption.key` | Encryption key (must match Bark app) | — |
| `bark.encryption.iv` | Deprecated and ignored; IV is generated per push | — |
| `sources.v2ex.enabled` | Enable V2EX polling | `false` |
| `sources.v2ex.token` | V2EX API token (everything scope for auto-renew) | — |
| `sources.v2ex.interval` | Polling interval in seconds | `120` |
| `sources.v2ex.token_renew_before` | Days before expiry to auto-renew | `7` |
| `sources.v2ex.proxy` | Per-source SOCKS/HTTP proxy | — |
| `sources.rss.enabled` | Enable RSS/Atom polling for subscriptions stored in SQLite | `false` |
| `sources.rss.interval` | Base polling interval in seconds | `300` |
| `sources.rss.proxy` | Per-source SOCKS/HTTP proxy | — |
| `state_dir` | SQLite database directory | Platform default |

State directory defaults by platform:
- **macOS:** `~/Library/Application Support/barks/`
- **Linux:** `$XDG_CONFIG_HOME/barks/`
- **Windows:** `%AppData%/barks/`

Override with the `BARKS_STATE_DIR` environment variable or `state_dir` in config.

## Testing

```bash
go test -v -race -short ./...
```

Tests cover AES encryption round-trips (CBC/ECB/GCM), GCM interop with Bark's JS reference, SQLite persistence and concurrency, RSS/Atom parsing and durable delivery, OPML import/export, CLI subscription management, config validation, rate-limit interval adjustment, and URL extraction.

## Architecture

```
config.yaml  →  config.Load()
                    ↓
main.go  →  Store (SQLite)  →  Bark client (HTTP)
                ↓                    ↓
           V2EX source  →  Fetch()  →  Push()  →  acknowledge
           RSS source      dedup       retry×3    advance durable state
```

Each source runs in its own goroutine with a dynamic interval. V2EX follows additional pages until it reaches the stored `last_id`; if the backlog exceeds the 100-page safety limit, it refuses to deliver a partial batch rather than skip older unseen notifications. RSS manages all database subscriptions as one source with bounded concurrent fetching, conditional requests, per-feed cold starts, and durable pending entries. SQLite triggers increment a subscription revision, allowing the running RSS source to wake within about one second after CLI or direct database changes. Sources that implement delivery acknowledgement advance their state only after Bark accepts a push; a failed push or acknowledgement stops the current batch so it can be retried in order. Shutdown cancellation propagates through source requests, Bark requests, proxy dialing, retry delays, and polling waits. The Bark client supports both plain JSON (`POST /push`) and encrypted form-encoded (`POST /{deviceKey}`) delivery. Sources can optionally route through per-source SOCKS/HTTP proxies.

## Adding a Source

Implement the `Source` interface in `sources/source.go`:

```go
type Source interface {
    Name() string
    Interval() time.Duration
    Fetch(context.Context) ([]Notification, error)
}
```

Then register it in `main.go`. Each source gets its own SQLite table automatically — no schema changes needed. Per-source proxy is handled by adding a `proxy` block to the source's config struct.

See `sources/v2ex.go` for a complete example with rate limiting, deduplication, proxy support, and token lifecycle management.
