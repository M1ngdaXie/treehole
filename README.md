# 夜话 / treehole

An anonymous "tree hole" chat backend that pairs two random strangers for an ephemeral conversation.

## What it does

- Two users connect and are randomly matched together
- They can chat anonymously — no accounts, no history
- The server **never stores messages**: each message is relayed once between the two paired connections and dropped
- Users can set a gender and who they want to meet (anyone / opposite / same); a pair forms only if **both** sides' preferences are met, and "anyone" never overrides the other side's preference
- Matching prefers someone other than your last partner, but re-pairs you immediately if nobody else fits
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
| Server → client | `S:matched <mine> <theirs>` | you've been paired; the two pets, consistent on both sides |
| Server → client | `S:blocked` | your `/block` was recorded |
| Server → client | `S:waiting` | your `/skip` was accepted, looking for the next person |
| Server → client | `S:partner_left` | your partner disconnected |
| Server → client | `S:rate_limited` | too many requests |
| Server → client | `M:<text>` | message from your partner |

Handshake query: `secret`, `gender` (`male`/`female`), `seeking` (`opposite`/`same`), `pet` (a key of `pets` in main.go), `id` (random per browser tab, used only for `/block`). All but `secret` are optional.

Blocks live in memory for 24 hours and are keyed by the tab's random `id`, so closing the tab resets that person's identity. The `id` is never logged or sent to the partner.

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

Two per-IP token buckets guard match/skip requests and chat messages. Over-limit sends `S:rate_limited` and does not disconnect. Idle IP buckets are evicted after 5 minutes.

## Deployment

Multi-stage [Dockerfile](Dockerfile) (Go 1.23-alpine → alpine:3.20 runtime, static binary) and [fly.toml](fly.toml) targeting Fly.io (`app: yehua-treehole`, region `nrt`).

**In-memory pairing does not survive horizontal scaling** — keep it single-machine.

## Security notes

- The WebSocket handshake is gated on a shared static secret (`secret=Mingda2026`) — a public-scan deterrent only, not real auth.
- `checkOrigin` allows same-host, `*.fly.dev`, localhost, and entries from `ALLOWED_ORIGIN` env var (comma-separated).
- IP-based rate limiting is easily bypassed via NAT/IP rotation. Abuse governance (reporting, ban lists, device fingerprinting) is an open problem.
