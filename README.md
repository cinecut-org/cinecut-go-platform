# cinecut-go-platform

Shared Go plumbing for the CineCut services.

```
go get github.com/cinecut-org/cinecut-go-platform@v1.6.0
```

| | |
|---|---|
| `Getenv`, `MustGetenv` | configuration |
| `WriteError`, `WriteJSON`, `DecodeJSON` | the `{"error","message"}` body every service returns, JSON in and out (`DecodeJSON` takes exactly one value: a body of `null`, or anything after the value, is `400 INVALID_INPUT`, and so is a zero character, `\u0000`, which Postgres cannot store; a body over 1 MiB is `413 PAYLOAD_TOO_LARGE`). `DecodeOptionalJSON`: a body that may be left out. `DecodeJSONAnyText`: for a route that deals with zero characters itself |
| `Health`, `Ready`, `PingDB` | `/healthz`; `/readyz` from checks (503 with the problems, or while draining) |
| `Serve`, `Instrument`, `Draining` | the HTTP server: limits (`HTTP_READ_TIMEOUT` 60s, `HTTP_WRITE_TIMEOUT` none), and on SIGTERM `/readyz` answers 503 for `SHUTDOWN_DRAIN` (5s) before the server stops, then `SHUTDOWN_TIMEOUT` (20s) for requests in flight. `Instrument` (Serve adds it) keeps or makes `X-Request-Id`, writes an access log line per request (`ACCESS_LOG=false` turns it off; probes are never logged) and serves `GET /metrics`. A crash in a handler is answered `500`, a request its caller gave up counts as `499`, and a path or query Postgres could not store is `400` |
| `Go`, `KeepRunning`, `Safely` | background work: a panic in a bare `go` statement ends the whole service. `Go(ctx, name, job)` logs it and starts the job again after a pause (1 s, doubling to 1 min); `Safely(name, fn)` runs something once |
| `RequestIDFrom`, `WithRequestID`, `Log` | the request id of the request being served; `Log(ctx)` is slog with it |
| `RegisterPool` | a pool's connections on `/metrics` (`db_pool_connections{state}`, `db_pool_acquire_wait_seconds_total`), next to `http_requests_total{method,status}`, `http_request_duration_seconds` and `http_requests_in_flight` |
| `InternalHTTPClient`, `InternalTransport` | the client for calls to other services: sends `X-Request-Id` on, and tries a GET/HEAD once more (after about 200 ms) when it could not connect or got 502/503/504, unless the service failed the last five requests; never repeats other methods, and never follows a redirect |
| `PostEvents`, `Deliver`, `FinalAnswer` | an outbox's calls to other services, and what becomes of each event |
| `Purge`, `RunPurges` | the clean-up of tables that would only grow |
| `TryLock`, `RunExclusive` | a job lock (a Postgres advisory lock held on one connection): background jobs every instance schedules run on one at a time; freed if the instance dies. `RunExclusive` ends the job's context when the lock is lost with its connection (`ErrLockLost`); it needs a pool of two or more |
| `IdentityFrom`, `RequireUser`, `RequireRole` | the caller as the gateway described it (`X-User-Id`, `X-User-Roles`, `X-Viewer-Country`); 401 / 403 |
| `InternalOnly`, `InternalCaller` | guards `/internal/**` with `X-Internal-Token` (an empty token refuses everything) |
| `OpenDB` | pgx pool from `DATABASE_URL`; `DB_MAX_CONNS` (10, at most 1000), `DB_MIN_CONNS` (0), `DB_STATEMENT_TIMEOUT` (60s, `0` none: Postgres cancels a longer query), `DB_MAX_CONN_LIFETIME` (30m). Every instance of every service shares one Postgres: keep the sum of `DB_MAX_CONNS` under its `max_connections` |
| `Migrate`, `Checksum`, `NoTransaction` | numbered `*.sql` migrations, each applied once, under an advisory lock, exempt from the statement timeout. Each file's checksum is kept: an applied file that was edited stops the start (`MIGRATIONS_ALLOW_CHANGED=true` only logs it; Windows line endings are not an edit). A file whose first line is `-- migrate: no-transaction` runs outside a transaction, statement by statement (each ending with `;` at the end of a line; functions in `$$` quotes too), for `CREATE INDEX CONCURRENTLY`; write those statements to be safe to repeat. Other files wait `MIGRATION_LOCK_TIMEOUT` (3s, `0` for as long as it takes) for a table's lock and are tried again for five minutes, so that a migration does not freeze a table behind one slow query. A file with a lower number than one already applied is applied with a warning |
| `LocalTime`, `ParseLocalTime`, `Now` | times written like the monolith's Java `LocalDateTime` (UTC, no zone) |
| `Page`, `NewPage` | the monolith's paged response |
| `gormdb.Open`, `IsNotFound`, `IsDuplicateKey` | GORM over the service's pool, set up the same way everywhere (UTC clock, no implicit transactions, slow queries logged without values); a separate package, so services without a database do not build GORM |

Releases are git tags (`v1.0.0`, `v1.1.0`, ...). Services upgrade when they choose to. **Keep this repository public**
so service builds (Docker, CI) can fetch it without credentials; if you make it private, every service build needs a
token and `GOPRIVATE=github.com/cinecut-org/*`.

**v1.6.0** must be tagged and pushed before the services can be built from GitHub (their own Dockerfiles and CI):
`.\commit-all.ps1` does both (its default tag is v1.6.0). Every Go service is on v1.6.0. The local stack builds against
this folder, so it works before the tag exists.

## v1.6.0

- `DecodeJSON`, `DecodeOptionalJSON`: 400 for a body that names a field twice (also as `planId` and `PlanID`), and for text that is
  not UTF-8. Read with `encoding/json/v2`; everything else is read as before. Needs Go 1.27. `DecodeJSONAnyText` stays as it was.

## v1.5.0

- `Deliver`: one event that is never answered no longer holds back the ones behind it (after two failures in a row the last
  one of the batch tells whether it is the service).
- New: `Go`, `KeepRunning`, `Safely`. Every service starts its background work with them.
- `Migrate`: two instances starting together with a `CREATE INDEX CONCURRENTLY` no longer end in a deadlock; a lock is
  waited for only a moment at a time; functions in no-transaction files; a warning for a file that comes late.
- `RunExclusive` stops a job whose lock is lost. `RunPurges` works with a pool of one connection.
- `InternalHTTPClient` tries once more, not twice, and not while a service keeps failing; redirects are not followed.
- `Instrument`: crashes answered and counted as 500, given up requests as 499, made-up methods as `OTHER`; the token in
  `/drm/licenses/...` and `/drm/license/clearkey/...` is not logged.
- `DecodeJSON`: 413 for a body that is too large, 400 for a zero character. `WriteJSON`: 500 for what cannot be written.
- `DB_MAX_CONNS` above 1000 stops the start.

## v1.4.0

- `PostEvents`, `Deliver`, `FinalAnswer`: how an outbox posts events and what an answer means (a refused token is waited
  for, one bad event is set aside alone). Contract: `cinecut-contracts/internal/outbox-events.md`.
- `Purge`, `PurgeOnce`, `RunPurges`: old rows deleted in small steps, every six hours, on one instance.
- `InternalCaller`: the one check of `X-Internal-Token`; it also accepts `INTERNAL_API_TOKEN_PREVIOUS` while the token is
  changed. `InternalOnly` uses it.
- `InternalHTTPClient` keeps up to 64 idle connections to a service (Go's default is 2: under load every other call
  opened a new one).
- The access log leaves the token out of `/stream/{token}/...`.

## v1.3.0

- `DecodeJSON` refuses `null` and anything after the value; `LocalTime` reads `null` as no time.
- `Migrate` keeps checksums (an edited migration stops the start), supports no-transaction files, and is not bound by
  the statement timeout.
- `OpenDB`: pool size, statement timeout and connection lifetime from the environment.
- `Serve`: read limit, optional write limit, draining before shutdown, and `Instrument` (request ids, access log,
  `/metrics`).
- New: `Ready`, `PingDB`, `RegisterPool`, `InternalHTTPClient`, `TryLock`, `RunExclusive`, `RequestIDFrom`, `Log`.
- CI also checks `gofmt` and runs golangci-lint.
