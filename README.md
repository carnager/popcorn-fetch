# popcorn-fetch

A lightweight, single-binary Go daemon that connects [popcornd](https://github.com/carnager/popcorn-server)'s **External Acquisition Bridge** to:

1. **Native Torrent-Syndikat API v2** (JSON, no Prowlarr/Jackett needed) **and generic Torznab XML indexers** — with per-indexer rate limiting and transparent release scoring (including German/DL and freeleech preferences)
2. **qBittorrent WebUI API v2** on your remote seedbox
3. **Atomic `rsync` over SSH** into popcornd's Inbox directory (leaving files on the seedbox completely untouched for seeding)

Zero `.NET`, zero Docker required, static `CGO_ENABLED=0` binary.

## How It Works

```
popcornd (server)                     popcorn-fetch                       Seedbox (remote)
─────────────────                     ───────────────────────             ────────────────
Request approved ──POST /webhook───►  Searches Torznab indexers
                                      Scores & ranks candidates
                                      Submits .torrent ─────────────────► qBittorrent (category: popcorn)
Status updates   ◄─POST /status─────  Polls qBittorrent progress
                                      Torrent finishes ◄──rsync over SSH─ (seedbox untouched)
                                      Stages in Inbox/.popcorn-fetch-tmp/
                                      Atomic rename into Inbox/
Auto-import      ◄─POST /arrived────  Notifies popcornd with exact TMDb ID
```

## Recent releases and availability

Set the native indexer URL to the full API base ending in `/v2/torrents`.
Keep your private path and key in the local configuration. Migrating from
a build that supplied the path internally requires updating this URL.

When popcornd advertises recent releases, the fetcher requests separate newest-first
movie and series listings from the native indexer. A background worker follows each listing back
seven days, honoring the indexer rate limit. Subsequent polls check the
newest page and continue only until the last successful sync. Each pass
starts at most once every five minutes.
Only titles passing the configured quality rules are sent to popcornd.
The payload contains media type, TMDb ID and upload time. This feature
and the read-only search endpoint never submit downloads.

## Delivery and recovery

Cinnamon is the client. Only the popcornd server needs to be reachable from
popcorn-fetch. Upgrade popcornd first for idempotent arrivals. Completed
transfers and pending arrival notifications are stored together locally.
After a restart the daemon retries notifications with the original delivery
ID. Wanted searches, download polling and arrival retries have separate timers.

For optional signed webhooks, configure the same independent random secret in
`POPCORN_WEBHOOK_SECRET` on popcornd first and popcorn-fetch second. Keep
the acquisition token configured. When enabled the receiver requires a valid
HMAC-SHA256 signature and a timestamp within five minutes. It suppresses
duplicate webhook IDs in a bounded in-memory cache. Existing installations
can leave this variable unset.

## Build

```bash
CGO_ENABLED=0 go build -o popcorn-fetch ./cmd/popcorn-fetch
```

## Setup

1. Copy `config.example.toml` to `~/.config/popcorn-fetch/config.toml` and fill in:
   - `[popcorn]` URL (`http://127.0.0.1:8097`) and `api_token` (generate it in Studio → **Settings → Acquisition → popcorn-fetch**)
   - `[qbittorrent]` WebUI URL, credentials, and category (`popcorn`)
   - `[transfer]` SSH host/user/key, optional `remote_path_from` → `remote_path_to`, and local `inbox_dir` (same Inbox folder popcornd watches)
   - One or more `[[indexers]]` Torznab endpoints + API keys
   - `[quality]` preferences (`dry_run = true` first while verifying your rules!)

2. In Studio → **Settings → Acquisition → popcorn-fetch**:
   - Set **Webhook URL** to `http://127.0.0.1:8190/webhook`
   - Paste/generate the **API Token** (same token as `popcorn.api_token`)
   - Click **Test Webhook**

3. Verify connectivity & test quality scoring before enabling grabs:

```bash
./popcorn-fetch -config ~/.config/popcorn-fetch/config.toml -check
./popcorn-fetch -config ~/.config/popcorn-fetch/config.toml -search "Dune Part Two" -year 2024
```

4. Run as a systemd user service:

```bash
install -Dm755 popcorn-fetch ~/.local/bin/popcorn-fetch
install -Dm644 packaging/popcorn-fetch.service ~/.config/systemd/user/popcorn-fetch.service
systemctl --user daemon-reload
systemctl --user enable --now popcorn-fetch
journalctl --user -u popcorn-fetch -f
```

## HTTP Endpoints

- `GET /health` — liveness probe
- `POST /webhook` — popcornd Acquisition Bridge webhook (`Authorization: Bearer <api_token>`)
- `GET /api/status` — recent grabs and indexer status (Bearer auth)
- `POST /api/search` — interactive dry-run Torznab search & scoring (Bearer auth)
