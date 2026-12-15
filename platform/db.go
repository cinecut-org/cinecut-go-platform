package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
//   - DB_MAX_CONNS (default 10) and DB_MIN_CONNS (0): every instance of every service shares one Postgres, so the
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
		if err != nil || n < 1 {
			return fmt.Errorf("DB_MAX_CONNS must be a number above 0, not %q", v)
		}
		cfg.MaxConns = int32(n)
	}
	if v := Getenv("DB_MIN_CONNS", ""); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || int32(n) > cfg.MaxConns {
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
// ALTER TYPE ... ADD VALUE). Its statements run one by one, each ending with ";" at the end of a line; if one fails
// the file is not recorded and runs again from the start next time, so write each statement to be safe to repeat
// (IF NOT EXISTS, and DROP INDEX IF EXISTS before a CONCURRENTLY build that may have left an invalid index).
const NoTransaction = "-- migrate: no-transaction"

var statementEnd = regexp.MustCompile(`;[ \t]*\r?\n`)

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
// Migrations are exempt from DB_STATEMENT_TIMEOUT.
func Migrate(ctx context.Context, pool *pgxpool.Pool, dir fs.FS) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SET statement_timeout = 0`); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), `RESET statement_timeout`) //nolint:errcheck

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLock); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, migrationLock) //nolint:errcheck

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
		if strings.HasPrefix(strings.TrimSpace(string(body)), NoTransaction) {
			err = runEach(ctx, conn, string(body))
			if err == nil {
				_, err = conn.Exec(ctx, `INSERT INTO schema_migrations (version, checksum) VALUES ($1, $2)`, version, sum)
			}
		} else {
			err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, string(body)); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version, checksum) VALUES ($1, $2)`, version, sum)
				return err
			})
		}
		if err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	return nil
}

// runEach runs a no-transaction migration's statements one at a time.
func runEach(ctx context.Context, conn *pgxpool.Conn, body string) error {
	for _, stmt := range statementEnd.Split(body+"\n", -1) {
		if strings.TrimSpace(stripComments(stmt)) == "" {
			continue
		}
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func stripComments(s string) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}
