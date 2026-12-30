package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OpenDB connects to DATABASE_URL (postgres://user:pass@host:5432/db?sslmode=disable) and checks the connection.
// The pool is set from the environment:
//   - DB_MAX_CONNS (default 10, at most 1000) and DB_MIN_CONNS (0): every instance of every service shares one Postgres, so the
//     sum of DB_MAX_CONNS must stay under its max_connections;
//   - DB_STATEMENT_TIMEOUT (default 60s; 0 = none): a query running longer is cancelled by Postgres, so one runaway
//     query cannot hold a connection for ever (migrations are exempt, see Migrate);
//   - DB_MAX_CONN_LIFETIME (default 30m): connections are renewed, so a failover or a new DNS answer is picked up.
//
// Values in the URL (pool_max_conns=...) win over the defaults; the variables win over both.
func OpenDB(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL: %w", err)
	}
	if err := poolSettings(cfg, url); err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database not reachable: %w", err)
	}
	return pool, nil
}

func poolSettings(cfg *pgxpool.Config, url string) error {
	cfg.MaxConnIdleTime = 5 * time.Minute
	if !strings.Contains(url, "pool_max_conns") {
		cfg.MaxConns = 10
	}
	if !strings.Contains(url, "pool_max_conn_lifetime") {
		cfg.MaxConnLifetime = 30 * time.Minute
	}
	if v := Getenv("DB_MAX_CONNS", ""); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			return fmt.Errorf("DB_MAX_CONNS must be a number from 1 to 1000, not %q", v)
		}
		cfg.MaxConns = int32(n)
	}
	if v := Getenv("DB_MIN_CONNS", ""); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > int(cfg.MaxConns) {
			return fmt.Errorf("DB_MIN_CONNS must be a number from 0 to DB_MAX_CONNS, not %q", v)
		}
		cfg.MinConns = int32(n)
	}
	if v := Getenv("DB_MAX_CONN_LIFETIME", ""); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("DB_MAX_CONN_LIFETIME must be a duration like 30m, not %q", v)
		}
		cfg.MaxConnLifetime = d
	}
	timeout := Getenv("DB_STATEMENT_TIMEOUT", "60s")
	d, err := time.ParseDuration(timeout)
	if timeout == "0" {
		d, err = 0, nil
	}
	if err != nil || d < 0 {
		return fmt.Errorf("DB_STATEMENT_TIMEOUT must be a duration like 60s (0: none), not %q", timeout)
	}
	if _, set := cfg.ConnConfig.RuntimeParams["statement_timeout"]; !set || Getenv("DB_STATEMENT_TIMEOUT", "") != "" {
		cfg.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(d.Milliseconds(), 10)
	}
	return nil
}

// migrationLock is the advisory lock key held while migrating, so two instances starting together do not race.
const migrationLock = 7_142_031_517

// NoTransaction is the first line of a migration that must run outside a transaction (CREATE INDEX CONCURRENTLY,
// ALTER TYPE ... ADD VALUE). Its statements run one by one, each ending with ";" at the end of a line (one inside
// quotes, $$ quotes or a comment ends nothing, so a function may be among them); if one fails
// the file is not recorded and runs again from the start next time, so write each statement to be safe to repeat
// (IF NOT EXISTS, and DROP INDEX IF EXISTS before a CONCURRENTLY build that may have left an invalid index).
const NoTransaction = "-- migrate: no-transaction"

// Checksum is what Migrate records for a file: SHA-256 of its text with Windows line endings made Unix ones (a
// Windows checkout must not look like an edit).
func Checksum(body []byte) string {
	sum := sha256.Sum256([]byte(strings.ReplaceAll(string(body), "\r\n", "\n")))
	return hex.EncodeToString(sum[:])
}

// Migrate applies the *.sql files of dir in name order (0001_x.sql, 0002_y.sql ...), each once, each in its own
// transaction (or none, see NoTransaction), and records them in schema_migrations with their checksum. A file that
// was applied is never run again, so never edit one: add a new file instead. An applied file whose text changed
// stops the start ("was changed after it was applied"), unless MIGRATIONS_ALLOW_CHANGED=true, which only logs it.
// Migrations are exempt from DB_STATEMENT_TIMEOUT. A file with a lower number than one already applied (two branches
// merged) is applied too, with a warning.
//
// While a statement waits for its lock on a table, everything that asks for the table after it waits behind it, reads
// too. So a migration waits MIGRATION_LOCK_TIMEOUT (default 3s; 0: for as long as it takes) for a lock, is undone then,
// and tried again after a pause, for five minutes. No-transaction files have no such limit: a CREATE INDEX CONCURRENTLY
// holds nobody up, and would leave an invalid index.
func Migrate(ctx context.Context, pool *pgxpool.Pool, dir fs.FS) error {
	lockTimeout, err := duration("MIGRATION_LOCK_TIMEOUT", "3s")
	if err != nil {
		return err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer func() {
		// what was set on the connection goes before the pool has it back; if that fails, the connection goes
		tidyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tidyUp)
		defer cancel()
		_, err := conn.Exec(tidyCtx, `SELECT pg_advisory_unlock_all()`)
		if err == nil {
			_, err = conn.Exec(tidyCtx, `RESET statement_timeout`)
		}
		if err != nil {
			_ = conn.Conn().Close(tidyCtx)
		}
		conn.Release()
	}()

	if _, err := conn.Exec(ctx, `SET statement_timeout = 0`); err != nil {
		return err
	}
	if err := waitForMigrations(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version text PRIMARY KEY, applied_at timestamp NOT NULL DEFAULT (now() at time zone 'utc'))`); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `ALTER TABLE schema_migrations ADD COLUMN IF NOT EXISTS checksum text`); err != nil {
		return err
	}
	allowChanged := Getenv("MIGRATIONS_ALLOW_CHANGED", "") == "true"

	names, err := fs.Glob(dir, "*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	var newest string
	if err := conn.QueryRow(ctx, `SELECT coalesce(max(version COLLATE "C"), '') FROM schema_migrations`).Scan(&newest); err != nil {
		return err
	}
	for _, name := range names {
		version := strings.TrimSuffix(name, ".sql")
		body, err := fs.ReadFile(dir, name)
		if err != nil {
			return err
		}
		sum := Checksum(body)
		var recorded *string
		err = conn.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version = $1`, version).Scan(&recorded)
		switch {
		case err == nil && recorded == nil:
			// applied before checksums were kept: this text is taken as the one applied
			if _, err := conn.Exec(ctx, `UPDATE schema_migrations SET checksum = $2 WHERE version = $1`, version, sum); err != nil {
				return err
			}
			continue
		case err == nil && *recorded != sum:
			if !allowChanged {
				return fmt.Errorf("migration %s was changed after it was applied: put the change in a new file "+
					"(MIGRATIONS_ALLOW_CHANGED=true starts anyway)", name)
			}
			slog.Warn("migration changed after it was applied; not run again", "migration", name)
			continue
		case err == nil:
			continue
		case err != pgx.ErrNoRows:
			return err
		}
		if version < newest {
			slog.Warn("this migration has a lower number than one already applied; it is applied now", "migration", name,
				"applied", newest)
		}
		if strings.HasPrefix(strings.TrimSpace(string(body)), NoTransaction) {
			err = runEach(ctx, conn, string(body))
			if err == nil {
				_, err = conn.Exec(ctx, `INSERT INTO schema_migrations (version, checksum) VALUES ($1, $2)`, version, sum)
			}
		} else {
			err = whenFree(ctx, name, func() error {
				return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = `+strconv.FormatInt(lockTimeout.Milliseconds(), 10)); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, string(body)); err != nil {
						return err
					}
					_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version, checksum) VALUES ($1, $2)`, version, sum)
					return err
				})
			})
		}
		if err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	return nil
}

// waitForMigrations takes the lock that lets one instance migrate at a time. It asks again and again rather than wait
// inside Postgres: a statement that waits there is an old snapshot, which a CREATE INDEX CONCURRENTLY of the instance
// that has the lock would wait for in turn (a deadlock).
func waitForMigrations(ctx context.Context, conn *pgxpool.Conn) error {
	for waited := 0; ; waited++ {
		var got bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, migrationLock).Scan(&got); err != nil || got {
			return err
		}
		if waited%60 == 10 {
			slog.Info("waiting for another instance to finish the migrations")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// how long a migration is tried again that could not get a table's lock in time
var keepTrying = 5 * time.Minute

// whenFree runs a migration, and again after a pause (1 to 10 seconds) when it could not get a lock in time.
func whenFree(ctx context.Context, name string, migrate func() error) error {
	until := time.Now().Add(keepTrying)
	for pause := time.Second; ; pause = min(pause*2, 10*time.Second) {
		err := migrate()
		if err == nil || !lockNotFree(err) || time.Now().Add(pause).After(until) {
			return err
		}
		slog.Warn("a table is in use; the migration is tried again", "migration", name, "in", pause.String(), "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
	}
}

// lockNotFree: lock_not_available (MIGRATION_LOCK_TIMEOUT passed) or deadlock_detected.
func lockNotFree(err error) bool {
	var pg interface{ SQLState() string }
	return errors.As(err, &pg) && (pg.SQLState() == "55P03" || pg.SQLState() == "40P01")
}

// runEach runs a no-transaction migration's statements one at a time.
func runEach(ctx context.Context, conn *pgxpool.Conn, body string) error {
	for _, stmt := range statements(body) {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// dollarQuote matches the start of a $$ or $name$ quoted text.
var dollarQuote = regexp.MustCompile(`^\$([\pL_][\pL\pN_]*)?\$`)

// statements splits a file where a ";" ends a line, outside of quotes, $$ quotes and comments. Statements that are only
// comments are left out.
func statements(body string) []string {
	var out []string
	start, code := 0, false // code: the statement has something besides comments and spaces
	add := func(end int) {
		if code {
			out = append(out, body[start:end])
		}
		start, code = end, false
	}
	// skip: from i to just behind the next end mark (or the end of the file)
	skip := func(i int, end string) int {
		if j := strings.Index(body[i:], end); j >= 0 {
			return i + j + len(end)
		}
		return len(body)
	}
	for i := 0; i < len(body); {
		rest := body[i:]
		c := body[i]
		switch {
		case strings.HasPrefix(rest, "--"):
			i = skip(i, "\n")
			continue
		case strings.HasPrefix(rest, "/*"):
			i = skip(i+2, "*/")
			continue
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
			continue
		case c == ';':
			line, _, _ := strings.Cut(rest[1:], "\n")
			i++
			if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "--") {
				add(i)
			}
			continue
		}
		code = true
		switch {
		case c == '\'' && i > 0 && (body[i-1] == 'E' || body[i-1] == 'e') && (i < 2 || !wordCharacter(body[i-2])):
			for i++; i < len(body) && body[i] != '\''; i++ { // E'...': a backslash escapes
				if body[i] == '\\' {
					i++
				}
			}
			i = min(i+1, len(body))
		case c == '\'' || c == '"':
			i = skip(i+1, string(c)) // a doubled quote ends one text and begins the next
		case c == '$' && (i == 0 || !wordCharacter(body[i-1])):
			if mark := dollarQuote.FindString(rest); mark != "" {
				i = skip(i+len(mark), mark)
			} else {
				i++
			}
		default:
			i++
		}
	}
	add(len(body))
	return out
}

func wordCharacter(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}
