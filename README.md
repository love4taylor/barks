<div align="center">

# Barks

**Poll notifications and feeds. Deliver them reliably through
[Bark](https://bark.day.app).**

[![Go](https://img.shields.io/badge/Go-1.26.4-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

[Quick start](#quick-start) · [RSS/Atom](#rssatom-subscriptions) ·
[Configuration](#configuration) · [systemd](#run-as-a-systemd-user-service)

</div>

Barks is a lightweight Go daemon that turns V2EX notifications and RSS/Atom
entries into near-real-time iPhone notifications. It keeps delivery state in
SQLite, respects upstream rate limits, and can use Bark-compatible end-to-end
payload encryption.

## Features

- **V2EX notifications** with pagination, adaptive polling, and token renewal.
- **RSS and Atom feeds** with per-feed adaptive polling, OPML import/export,
  and automatic format detection.
- **Reliable ordered delivery** with durable pending state and per-item
  acknowledgement.
- **Live subscription updates** without restarting the daemon.
- **Bark encryption** using AES-128/192/256 with GCM, CBC, or ECB.
- **Per-source proxies** using SOCKS4, SOCKS5, SOCKS5h, or HTTP.

## Requirements

- Go 1.26.4 or newer.
- CGO enabled and a C compiler available for
  [go-sqlite3](https://github.com/mattn/go-sqlite3).
- One or more Bark device keys.
- A V2EX token only when the V2EX source is enabled.

## Quick Start

Build the binary and create a local configuration:

```bash
git clone https://github.com/love4taylor/barks.git
cd barks
go build -o barks .
cp config.yaml.example config.yaml
```

Edit `config.yaml`:

```yaml
bark:
  device_keys:
    - "your_primary_bark_device_key"
    - "your_second_bark_device_key"
  is_archive: true

sources:
  v2ex:
    enabled: true
    token: "your_v2ex_api_token"
    interval: 120

  rss:
    enabled: false
    interval: 300
    max_interval: 21600
```

Start the daemon:

```bash
./barks
```

> [!IMPORTANT]
> Each source performs a cold start. Existing V2EX notifications and existing
> entries in a newly added feed are recorded as seen but are not pushed. Only
> entries discovered afterward generate notifications.

By default Barks reads `config.yaml` from the current directory. Use
`--config` before a command to select another file:

```bash
./barks --config /path/to/config.yaml
./barks --config /path/to/config.yaml rss list
```

Built-in help is available without a configuration file:

```bash
./barks --help
./barks rss --help
./barks rss add --help
```

Barks accepts long options only with `--`; single-dash forms such as
`-config` and `-title` are rejected. The standalone `-` in `rss export -` is
an output filename meaning stdout, not an option.

## Sources

### V2EX

Enable `sources.v2ex` and provide a V2EX API token. Barks follows
notification pages until it reaches the saved high-water mark, then pushes
new entries oldest-first.

An `everything` token allows automatic renewal before expiry. A
`regular` token continues to work for polling, but Barks logs a warning
because it cannot renew that token.

Polling adapts to `X-Rate-Limit-*` response headers:

- At five or fewer requests remaining, Barks waits for the reset time.
- At 30% or less remaining, it spreads requests across the remaining window.
- Otherwise it uses `sources.v2ex.interval`, which defaults to 120 seconds.

### RSS/Atom subscriptions

Enable the source first:

```yaml
sources:
  rss:
    enabled: true
    interval: 300
    max_interval: 21600
```

Subscriptions live in the SQLite state database. OPML files are used only for
import and export.

```bash
# List subscriptions and their numeric IDs
./barks rss list

# Add a feed; the title is optional
./barks rss add https://example.com/feed.xml
./barks rss add --title "Project releases" https://example.com/releases.atom

# Add optional website and OPML folder metadata
./barks rss add \
  --title "News" \
  --site-url https://example.com/ \
  --folder "Tech/News" \
  https://example.com/feed.xml

# Delete by the ID printed by rss list
./barks rss del 3

# Incrementally import OPML: add or update feeds, delete nothing
./barks rss import subscriptions.opml

# Export to a file or stdout
./barks rss export subscriptions.opml
./barks rss export -
```

A missing `--title` is shown as `(auto)` until the first successful fetch.
Barks then stores the feed title and website URL from feed metadata when
available.
Automatic titles can follow future feed-title changes. Titles supplied through
`--title`, OPML, or an existing migrated database remain user-controlled and
are never overwritten.

The running daemon notices committed subscription changes within about one
second. Feed polling uses ETag and Last-Modified validators, and handles
`304 Not Modified` without losing pending notifications.

Scheduling is adaptive per feed and survives restarts. `interval` is the
minimum interval. A feed with no new entries or a fetch failure backs off
exponentially up to `max_interval`; finding a new entry resets it to the
minimum. HTTP `Cache-Control`, `Expires`, and `Retry-After` can extend the next
poll (with a seven-day safety cap). Feeds that are not due make no HTTP
request, while durable pending notifications are still retried promptly. Set
`max_interval` equal to `interval` for a fixed local polling interval.

## Configuration

See [`config.yaml.example`](config.yaml.example) for a complete annotated
configuration.

| Field | Description | Default |
|-------|-------------|---------|
| `bark.device_keys` | Preferred list of Bark device keys | — |
| `bark.key` | Legacy single-device alternative; do not combine with `device_keys` | — |
| `bark.is_archive` | Keep notifications in Bark's in-app history | `false` |
| `bark.encryption.enabled` | Enable encrypted Bark payloads | `false` |
| `bark.encryption.algorithm` | `AES128`, `AES192`, or `AES256` | — |
| `bark.encryption.mode` | `GCM`, `CBC`, or `ECB` | — |
| `bark.encryption.key` | Key matching the selected algorithm | — |
| `bark.encryption.iv` | Deprecated and ignored | — |
| `sources.v2ex.enabled` | Enable V2EX polling | `false` |
| `sources.v2ex.token` | V2EX API token | — |
| `sources.v2ex.interval` | Healthy-rate polling interval, seconds | `120` |
| `sources.v2ex.token_renew_before` | Renew this many days before expiry | `7` |
| `sources.v2ex.proxy` | V2EX-specific proxy block | — |
| `sources.rss.enabled` | Enable RSS/Atom polling | `false` |
| `sources.rss.interval` | Minimum adaptive feed interval, seconds | `300` |
| `sources.rss.max_interval` | Maximum local adaptive feed interval, seconds | `21600` |
| `sources.rss.proxy` | RSS-specific proxy block | — |
| `state_dir` | Directory containing `barks.db` | Platform default |

Default state directories:

| Platform | Directory |
|----------|-----------|
| Linux | `$XDG_CONFIG_HOME/barks`, or `~/.config/barks` |
| macOS | `~/Library/Application Support/barks` |
| Windows | `%AppData%\barks` |

Set `BARKS_STATE_DIR` or `state_dir` to override the platform default.
The database is created with mode `0600` inside a mode `0700` directory.

## Encryption

Barks supports the encryption settings built into the Bark app. GCM is
recommended.

Generate a key:

```bash
# AES128
openssl rand 256 | LC_ALL=C tr -dc 'A-Za-z0-9' | head -c 16
```

Enter the same algorithm, mode, and key in the Bark app and `config.yaml`:

```yaml
bark:
  device_keys:
    - "your_primary_bark_device_key"
    - "your_second_bark_device_key"
  encryption:
    enabled: true
    algorithm: "AES128"
    mode: "GCM"
    key: "your_16_character_key"
```

> [!NOTE]
> Barks generates a fresh alphanumeric IV for every push: 12 bytes for GCM and
> 16 bytes for CBC/ECB. The IV is sent as a raw JSON value; only the ciphertext
> is base64-encoded. A configured legacy `iv` value is ignored. All target
> devices in one configuration must use the same encryption algorithm, mode,
> and key because they receive the same encrypted payload.

## Per-Source Proxy

Add a `proxy` block under the source that should use it:

```yaml
sources:
  rss:
    enabled: true
    proxy:
      enabled: true
      type: "socks5h"       # socks4, socks5, socks5h, or http
      host: "127.0.0.1"
      port: 1080
      # username: ""        # optional
      # password: ""        # optional
```

Proxy configuration is independent for V2EX and RSS. Invalid enabled proxy
settings fail configuration validation instead of silently falling back to a
different network path.

## Run as a systemd User Service

The example unit runs `~/.local/bin/barks` and reads
`$XDG_CONFIG_HOME/barks/config.yaml`. When `XDG_CONFIG_HOME` is unset,
systemd uses `~/.config`.

```bash
export XDG_CONFIG_HOME="${XDG_CONFIG_HOME:-$HOME/.config}"

install -Dm755 barks "$HOME/.local/bin/barks"
install -Dm600 config.yaml.example "$XDG_CONFIG_HOME/barks/config.yaml"
install -Dm644 contrib/systemd/barks.service \
  "$XDG_CONFIG_HOME/systemd/user/barks.service"

${EDITOR:-vi} "$XDG_CONFIG_HOME/barks/config.yaml"

systemctl --user daemon-reload
systemctl --user enable --now barks.service
```

Inspect status and logs:

```bash
systemctl --user status barks.service
journalctl --user -u barks.service -f
```

The unit uses systemd's `%E` specifier because `ExecStart` does not perform
shell expansion of `$XDG_CONFIG_HOME`:

```ini
ExecStart=%h/.local/bin/barks --config %E/barks/config.yaml
```

Use the same config path for subscription management:

```bash
"$HOME/.local/bin/barks" \
  --config "$XDG_CONFIG_HOME/barks/config.yaml" \
  rss list
```

To keep the user service running after logout, optionally enable lingering.
This may require administrator authorization:

```bash
loginctl enable-linger "$USER"
```

## Reliability

- Sources return notifications oldest-first.
- Bark pushes are retried up to three times with cancellation-aware delays;
  after a partial batch failure, only failed devices are retried.
- Durable source state advances only after Bark accepts each push.
- A failed push or acknowledgement stops the current batch so later entries
  keep their order on retry.
- RSS entries are written to pending state before delivery and survive Bark
  failures, `304` responses, and daemon restarts.
- Logs use RFC3339 timestamps, explicit levels, source names, and structured
  `key=value` fields suitable for `journalctl` and text processing.
- SIGINT and SIGTERM cancel source requests, Bark requests, proxy dialing,
  waits, and retries before shutdown completes.

## Development

```bash
go test -v -race -short ./...
go vet ./...
go build -v ./...
```

Tests cover Bark encryption interoperability and random IVs, SQLite
persistence, RSS/Atom parsing and delivery, OPML round trips, subscription CLI
operations, proxy cancellation, V2EX pagination and rate limits, and graceful
shutdown behavior.
