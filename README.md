# redis-lab

Two ways to learn Redis, in one repository.

**[▶ Open the playground](https://akshayjaitly.github.io/redis-lab/)** — a Redis
command engine that runs entirely in your browser. Real commands, real replies,
real type errors, guided lessons. No install, no server, nothing leaves the tab.

**The explorer** — a Go web app that speaks RESP to a real Redis instance:
browse the keyspace with `SCAN`, inspect every value type, run commands from a
console, and watch memory and throughput on a live dashboard.

Zero third-party dependencies. The RESP codec, the connection pool and the HTTP
API are all in this repo and all tested.

---

## Quick start

Try the explorer with no Redis installed — it starts an in-process fake server
and seeds it:

```bash
go run ./cmd/server -demo
```

Then open <http://localhost:8080>. The browser playground is served alongside it
at <http://localhost:8080/playground/>.

Against a real Redis:

```bash
go run ./cmd/server -redis 127.0.0.1:6379
```

Seed a real instance with one key of every type:

```bash
go run ./cmd/server -redis 127.0.0.1:6379 -seed
```

## With Docker

Redis and the explorer together, no Go toolchain needed:

```bash
docker compose up --build
```

The explorer is on <http://localhost:8080>, the playground on
<http://localhost:8080/playground/>. Write the demo dataset into the
containerised Redis with:

```bash
docker compose run --rm seed
```

The image is a two-stage build: `go vet` and the full test suite run in the
builder, and the result is a static binary on `distroless/static` — no shell,
no package manager, running as `nonroot`. It comes out around **15 MB**, and
because the UI and the playground are embedded in the binary the image contains
exactly one file.

> **Port note.** If Redis is already running on your host (Homebrew, another
> stack), it owns `6379` and Compose's publish of that port is silently
> shadowed. This never affects the app — the explorer reaches Redis over the
> Compose network — but if you want `redis-cli` on your host to reach the
> *container*, copy `.env.example` to `.env` and set `REDIS_PORT=6380`.

### Without Docker Desktop

Docker Desktop needs an administrator password. [Colima](https://github.com/abiosoft/colima)
is a drop-in daemon that does not:

```bash
brew install colima docker docker-compose
mkdir -p ~/.docker/cli-plugins && ln -sfn /opt/homebrew/opt/docker-compose/bin/docker-compose ~/.docker/cli-plugins/docker-compose
colima start --cpu 2 --memory 4
```

The `docker` and `docker compose` commands then work as normal.

## Running a local Redis

```bash
brew install redis
brew services start redis        # or: redis-server --save '' --appendonly no
go run ./cmd/server -redis 127.0.0.1:6379 -seed
go run ./cmd/server -redis 127.0.0.1:6379
```

## Configuration

Every flag has an environment-variable equivalent, so the binary drops into a
container without a wrapper script.

| Flag | Env | Default | Meaning |
|---|---|---|---|
| `-listen` | `LISTEN` | `:8080` | HTTP listen address |
| `-redis` | `REDIS_ADDR` | `127.0.0.1:6379` | Redis address |
| `-user` | `REDIS_USERNAME` | | ACL username |
| `-password` | `REDIS_PASSWORD` | | password |
| `-db` | `REDIS_DB` | `0` | database index |
| `-tls` | `REDIS_TLS` | off | connect with TLS |
| `-mode` | `MODE` | `readwrite` | command policy (see below) |
| `-pool` | `POOL_SIZE` | `8` | max pooled connections |
| `-demo` | | off | run against an in-process fake Redis |
| `-seed` | | off | write a demo dataset, then exit |

### Command policy

The console will not send you off a cliff by accident. Three modes:

- **`readonly`** — only commands that cannot mutate the keyspace. Fails closed:
  anything not on the allow-list is treated as a write.
- **`readwrite`** (default) — writes are fine, but `FLUSHALL`, `SHUTDOWN`,
  `CONFIG SET`, `DEBUG`, `REPLICAOF` and friends are refused.
- **`unrestricted`** — everything except commands that would park a pooled
  connection forever (`BLPOP`, `SUBSCRIBE`, `MONITOR`, …), which are refused in
  every mode because a request/response API cannot serve them.

Point `redis-lab` at production in `readonly` mode and the worst a console
typo can do is read a key.

## HTTP API

The UI is a client of this API; so can anything else be.

| Endpoint | Purpose |
|---|---|
| `GET /api/health` | build version, reachability, round-trip latency |
| `GET /api/keys?cursor=&match=&type=&count=` | one `SCAN` step, decorated with type, TTL, size |
| `GET /api/key?key=&limit=` | a single key's value, rendered per type |
| `DELETE /api/key?key=` | delete a key, subject to the active mode |
| `POST /api/exec` | run one command: `{"command": "GET foo"}` |
| `GET /api/stats` | the `INFO` fields the dashboard charts |
| `GET /api/cache/entries` | which demo records are cached, with TTLs and counters |
| `POST /api/cache/fetch` | read one record through the cache: `{"id":"1","ttl":30}` |
| `DELETE /api/cache/entry?id=` | invalidate one record |
| `POST /api/cache/flush` | invalidate every record the demo owns |
| `GET /api/info?section=` | full parsed `INFO` |

`POST /api/exec` returns a Redis error reply as a `200` with `is_error: true` —
a `WRONGTYPE` is a result worth displaying, not a transport failure. Only a
refused command (`403`), an unparseable one (`400`) or a dead connection
(`502`) is an HTTP error.

## The cache page

The explorer's **Cache** tab demonstrates cache-aside against an origin that
deliberately takes ~320ms to answer — a realistic uncached database read.

Clicking a record reads it through Redis. A miss pays the origin and writes the
result back with a TTL; a hit never touches the origin at all. The request log
shows both paths with their real timings, and the counters track hit rate,
average latency on each path, and how many origin queries the cache absorbed.

In practice the gap is stark: a miss costs a few hundred milliseconds, a hit
costs a fraction of one, and the speedup lands in the hundreds or low thousands.

`-origin-latency` (or `ORIGIN_LATENCY_MS`) tunes the simulated origin. The demo
namespaces every key it writes under `cachedemo:product:`, so "invalidate all"
touches exactly its own keys and nothing else — and in `readonly` mode the page
says so instead of failing, since cache-aside needs to write.

## Layout

```
cmd/server/        entrypoint, flags, demo seeding
internal/resp/     RESP2 + RESP3 codec
internal/redisx/   connection pool, typed key reads, command policy
internal/api/      JSON HTTP handlers
internal/cachedemo/ cache-aside over a deliberately slow origin
internal/fakeredis/ in-process Redis stand-in, for tests and -demo
web/               the explorer SPA, embedded into the binary
docs/              the browser playground, published by GitHub Pages
```

### Why hand-write the protocol?

RESP is a small, well-specified protocol, and writing the codec directly is the
clearest way to show what a Redis client actually does: length-prefixed bulk
strings that may contain `CRLF`, the RESP2/RESP3 null split (`$-1` versus `_`),
verbatim strings carrying a format hint, maps arriving flattened on the wire.
`internal/resp/resp_test.go` pins every one of those cases.

The connection pool is likewise deliberate: a token is held for the whole
command, so the pool doubles as backpressure, and any connection whose round
trip fails is closed rather than returned — a half-read reply would desynchronise
every future command on that socket.

### The fake server

`internal/fakeredis` implements enough of Redis over real TCP to run the client,
the API and the UI against it. It exists so the test suite needs no Docker and
no running server, and so `-demo` gives anyone a working app in one command. It
is a test double, not a Redis: no persistence, no replication, no clustering.

## Development

```bash
make test      # go test ./...
make lint      # gofmt check and go vet
make run       # run in demo mode
make build     # build ./bin/redis-lab

make docker-up     # compose up -d, Redis + explorer
make docker-seed   # write the demo dataset into the container
make docker-logs   # follow the explorer's logs
make docker-down   # stop the stack
```

## The playground

`docs/` is a self-contained static site: a Redis engine in about 700 lines of
JavaScript, a terminal with history and tab completion, a live keyspace
inspector that shows type, TTL and chosen encoding, and seven guided lessons
covering strings and expiry, lists as queues, hashes as records, sets and their
algebra, sorted sets and leaderboards, `SCAN` versus `KEYS`, and two production
patterns end to end.

It models Redis semantics faithfully — arity errors, `WRONGTYPE`, the `-1`/`-2`
`TTL` distinction, `listpack` versus `hashtable` encodings — but it is a
teaching model, not a server.

## Licence

MIT. Not affiliated with Redis Ltd.
