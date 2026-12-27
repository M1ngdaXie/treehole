# 夜话 / treehole

An anonymous "tree hole" chat backend that pairs two random strangers for an ephemeral conversation.

## What it does

- Two users connect and are randomly matched together
- They can chat anonymously — no accounts, no history
- The server **never stores messages**: each message is relayed once between the two paired connections and dropped
- Users can set a gender and who they want to meet (anyone / opposite / same); a pair forms only if **both** sides' preferences are met, and "anyone" never overrides the other side's preference
- Matching prefers someone other than your last partner, then a talker with a listener, then whoever waited longest. These are preferences only: nobody waits because of them
- Either user can `/skip` to leave and be re-queued for a new match
- No database, no Redis — all pairing state lives in memory

## Architecture

The whole backend is a single file ([main.go](main.go)) with one dependency: `github.com/gorilla/websocket`.

The design uses an **actor model** to avoid locks on hot paths:

- **Per connection**: three goroutines (`readPump`, `writePump`, `loop`) + two channels (`in`, `out`) + a priority control channel (`ctrl`). `loop` is the sole owner of connection state — no locks needed.
- **One global matchmaker goroutine**: the single owner of all pairing topology (`waiting`, `partners` map, stats). All connections talk to it only via the `matchbox` channel. Lock-free by construction.

### Wire protocol (prefix-based, not JSON)

| Direction | Message | Meaning |
|-----------|---------|---------|
| Client → server | plain text | chat message |
| Client → server | `/skip` (exact) | leave current partner and re-queue |
| Client → server | `/leave` (exact) | leave current partner, stay connected without queueing |
| Client → server | `/block` (exact) | never match the most recent partner again |
| Server → client | `S:matched <mine> <theirs> <mood>` | you've been paired: the two pets (consistent on both sides) and what your partner wants tonight (`talk`/`listen`/`any`) |
| Server → client | `S:blocked` | your `/block` was recorded |
| Client → server | `/away` (exact) | the phone put the page in the background: hold my seat |
| Client → server | `/bye` (exact) | end the session now, no seat held |
| Client → server | `/typing` (exact) | tell the partner you are typing (no content); throttled silently |
| Server → client | `S:partner_away` / `S:partner_back` | your partner dropped off or returned |
| Server → client | `S:resumed` / `S:expired` | reply to a reconnect: seat kept, or gone |
| Server → client | `S:typing` | your partner is typing; clients hide it after 4 s without another |
| Server → client | `S:waiting` | your `/skip` was accepted, looking for the next person |
| Server → client | `S:partner_left` | your partner disconnected |
| Server → client | `S:rate_limited` | too many requests |
| Server → client | `M:<text>` | message from your partner |

Handshake query: `secret`, `gender` (`male`/`female`), `seeking` (`opposite`/`same`), `mood` (`talk`/`listen`), `pet` (a key of `pets` in main.go), `id` (random per browser tab, used only for `/block`). All but `secret` are optional.

Blocks live in memory for 24 hours and are keyed by the tab's random `id`, so closing the tab resets that person's identity. The `id` is never logged or sent to the partner.

### Holding a seat

Phones cut a page's connection when it goes to the background. If the handshake carried a random `session` code (16 to 64 characters), a dropped connection holds the seat for one minute (`graceTime`): the partner is told, messages for the absent person are kept in memory (at most 100 or 16 KB, cleared when the chat ends), and someone waiting is skipped by matching but keeps their place. Reconnect with the same `session` plus `resume=1` to pick up again.

### Frontend (`static/`, no build step)

| File | What |
|------|------|
| `index.html`, `style.css` | the four stages: home, wait, chat, after |
| `app.js` | connection, chat, timer, settings |
| `scene.js` | pixel scene on one canvas: blinking, breathing, walking in and out |
| `pets.js` | pixel art as text grids; edit characters to redraw |
| `fonts/` | [Fusion Pixel](https://github.com/TakWolf/fusion-pixel-font) (OFL). `pixel-ui.woff2` holds only the glyphs the UI uses; anything missing falls back to `pixel-full.woff2` (730 KB, fetched only when needed) |

After changing UI text, regenerate the small font (`pip install fonttools brotli`):

```bash
cat static/index.html static/app.js static/pets.js > /tmp/ui.txt
pyftsubset static/fonts/pixel-full.woff2 --text-file=/tmp/ui.txt --flavor=woff2 --output-file=static/fonts/pixel-ui.woff2
```

## Running locally

```bash
go run .        # listens on :8888
```

Open `http://localhost:8888` in two browser tabs and click "找个人说说" in each — they pair up.

The WebSocket endpoint requires `?secret=Mingda2026` (the page appends this automatically).

## Other commands

```bash
go build .          # build ./treehole binary
go vet ./...        # static analysis
go run -race .      # run under the race detector
go mod tidy         # sync dependencies
```

## Rate limiting

Chat messages (3/s, burst 10) and `/skip` (0.5/s, burst 5) are limited per connection; going over sends `S:rate_limited` without disconnecting. New connections are limited per IP (1/s, burst 20; 30 at once), and the whole server takes at most `MAX_CONNS`. Refused connections get HTTP 429 or 503.

| Env var | Default | |
|---|---|---|
| `CLIENT_IP_HEADER` | none | Header your proxy sets to the real client IP: `Fly-Client-IP` on Fly.io, usually `X-Real-IP` behind nginx. Must be one the proxy overwrites; never `X-Forwarded-For`. Behind a proxy without it, per-IP limits are off |
| `MAX_CONNS` | 4000 | Sized for 256 MB (about 25 KB per connection, plus headroom) |
| `BARK_KEY` | none | Pushes a notification to the owner's iPhone via [Bark](https://github.com/Finb/Bark) when someone has waited 5 seconds alone (at most one every 3 minutes, no visitor data). It is a credential: set it with `fly secrets set`, never commit it |
| `WS_SECRET` | `Mingda2026` | Must match `SECRET` in `static/app.js` |

## Logs and privacy

Refused connections (wrong secret, too frequent, over a limit) are logged with the full IP. Ordinary visitors are logged with a masked one (`123.45.*.*`). Pairing and chat logs never contain an IP.

## Failure isolation

A panic in one connection drops only that connection, and a panic while matching drops only that message. The matchmaker never blocks on a client, so a frozen phone cannot stall others. Someone who loses signal is detected within 45 seconds and their partner is told.

## Deployment

Multi-stage [Dockerfile](Dockerfile) (Go 1.27-alpine → alpine:3.23 runtime, static binary) and [fly.toml](fly.toml) targeting Fly.io (`app: yehua-treehole`, region `nrt`).

**In-memory pairing does not survive horizontal scaling** — keep it single-machine.

## Security notes

- The WebSocket handshake is gated on a shared static secret (`secret=Mingda2026`) — a public-scan deterrent only, not real auth.
- `checkOrigin` allows same-host, `*.fly.dev`, localhost, and entries from `ALLOWED_ORIGIN` env var (comma-separated).
- Per-IP limits can still be bypassed by rotating IPs. Abuse governance (reporting, ban lists, device fingerprinting) is an open problem.
