# cinecut-go-platform

Shared Go plumbing for the CineCut services.

```
go get github.com/cinecut-org/cinecut-go-platform@v1.4.0
```

| | |
|---|---|
| `Getenv`, `MustGetenv` | configuration |
| `WriteError`, `WriteJSON`, `DecodeJSON` | the `{"error","message"}` body every service returns, JSON in and out (`DecodeJSON` takes exactly one value: a body of `null`, or anything after the value, is `400 INVALID_INPUT`) |
| `Health`, `Ready`, `PingDB` | `/healthz`; `/readyz` from checks (503 with the problems, or while draining) |
| `Serve`, `Instrument`, `Draining` | the HTTP server: limits (`HTTP_READ_TIMEOUT` 60s, `HTTP_WRITE_TIMEOUT` none), and on SIGTERM `/readyz` answers 503 for `SHUTDOWN_DRAIN` (5s) before the server stops, then `SHUTDOWN_TIMEOUT` (20s) for requests in flight. `Instrument` (Serve adds it) keeps or makes `X-Request-Id`, writes an access log line per request (`ACCESS_LOG=false` turns it off; probes are never logged) and serves `GET /metrics` |
| `RequestIDFrom`, `WithRequestID`, `Log` | the request id of the request being served; `Log(ctx)` is slog with it |
| `RegisterPool` | a pool's connections on `/metrics` (`db_pool_connections{state}`, `db_pool_acquire_wait_seconds_total`), next to `http_requests_total{method,status}`, `http_request_duration_seconds` and `http_requests_in_flight` |
| `InternalHTTPClient`, `InternalTransport` | the client for calls to other services: sends `X-Request-Id` on, and tries a GET/HEAD again twice (100 ms, 300 ms) when it could not connect or got 502/503/504; never repeats other methods |
| `PostEvents`, `Deliver`, `FinalAnswer` | an outbox's calls to other services, and what becomes of each event |
| `Purge`, `RunPurges` | the clean-up of tables that would only grow |
| `TryLock`, `RunExclusive` | a job lock (a Postgres advisory lock held on one connection): background jobs every instance schedules run on one at a time; freed if the instance dies |
| `IdentityFrom`, `RequireUser`, `RequireRole` | the caller as the gateway described it (`X-User-Id`, `X-User-Roles`, `X-Viewer-Country`); 401 / 403 |
| `InternalOnly`, `InternalCaller` | guards `/internal/**` with `X-Internal-Token` (an empty token refuses everything) |
| `OpenDB` | pgx pool from `DATABASE_URL`; `DB_MAX_CONNS` (10), `DB_MIN_CONNS` (0), `DB_STATEMENT_TIMEOUT` (60s, `0` none: Postgres cancels a longer query), `DB_MAX_CONN_LIFETIME` (30m). Every instance of every service shares one Postgres: keep the sum of `DB_MAX_CONNS` under its `max_connections` |
| `Migrate`, `Checksum`, `NoTransaction` | numbered `*.sql` migrations, each applied once, under an advisory lock, exempt from the statement timeout. Each file's checksum is kept: an applied file that was edited stops the start (`MIGRATIONS_ALLOW_CHANGED=true` only logs it; Windows line endings are not an edit). A file whose first line is `-- migrate: no-transaction` runs outside a transaction, statement by statement (each ending with `;` at the end of a line), for `CREATE INDEX CONCURRENTLY`; write those statements to be safe to repeat |
| `LocalTime`, `ParseLocalTime`, `Now` | times written like the monolith's Java `LocalDateTime` (UTC, no zone) |
| `Page`, `NewPage` | the monolith's paged response |
| `gormdb.Open`, `IsNotFound`, `IsDuplicateKey` | GORM over the service's pool, set up the same way everywhere (UTC clock, no implicit transactions, slow queries logged without values); a separate package, so services without a database do not build GORM |

Releases are git tags (`v1.0.0`, `v1.1.0`, ...). Services upgrade when they choose to. **Keep this repository public**
so service builds (Docker, CI) can fetch it without credentials; if you make it private, every service build needs a
token and `GOPRIVATE=github.com/cinecut-org/*`.

**v1.4.0** must be tagged and pushed before the services can be built from GitHub (their own Dockerfiles and CI):
`.\commit-all.ps1` does both (its default tag is v1.4.0). Every Go service is on v1.4.0. The local stack builds against
this folder, so it works before the tag exists.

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
