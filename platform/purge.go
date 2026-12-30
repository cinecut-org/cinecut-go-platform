package platform

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Purge is a table whose old rows are of no use any more: delivered outbox rows, ids of events already seen, expired
// tokens. Table, Column and Where are written in the program, never taken from a request.
type Purge struct {
	Table  string
	Column string        // the row's time (UTC)
	Keep   time.Duration // rows older than this go
	Where  string        // and only these, when set
}

const purgeBatch = 5000

// PurgeOnce deletes the rows that are too old, a few thousand at a time (short locks, whatever has piled up).
func PurgeOnce(ctx context.Context, pool *pgxpool.Pool, p Purge) (int64, error) {
	return purge(ctx, p, func(ctx context.Context, statement string, before time.Time) (int64, error) {
		done, err := pool.Exec(ctx, statement, before)
		return done.RowsAffected(), err
	})
}

func purge(ctx context.Context, p Purge, exec func(context.Context, string, time.Time) (int64, error)) (int64, error) {
	where := ""
	if p.Where != "" {
		where = " AND (" + p.Where + ")"
	}
	statement := `DELETE FROM ` + p.Table + ` WHERE ctid = ANY(ARRAY(SELECT ctid FROM ` + p.Table + ` WHERE ` + p.Column +
		` < $1` + where + ` LIMIT ` + strconv.Itoa(purgeBatch) + `))`
	before := time.Now().UTC().Add(-p.Keep)
	var total int64
	for {
		n, err := exec(ctx, statement, before)
		if err != nil {
			return total, err
		}
		total += n
		if n < purgeBatch {
			return total, nil
		}
	}
}

// RunPurges cleans the tables once every six hours, on one instance at a time, until ctx ends. The first time is a
// minute after the start.
func RunPurges(ctx context.Context, pool *pgxpool.Pool, purges ...Purge) {
	wait := time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = 6 * time.Hour
		if err := purgeAll(ctx, pool, purges); err != nil && ctx.Err() == nil {
			slog.Warn("could not start the clean-up of old rows", "err", err)
		}
	}
}

// purgeAll cleans the tables once, unless another instance is at it. It deletes on the connection that holds the lock:
// one is enough, and when it breaks the deleting ends with the lock.
func purgeAll(ctx context.Context, pool *pgxpool.Pool, purges []Purge) error {
	conn, err := takeLock(ctx, pool, "purge")
	if err != nil || conn == nil {
		return err
	}
	defer freeLock(conn, "purge")
	for _, p := range purges {
		n, err := purge(ctx, p, func(ctx context.Context, statement string, before time.Time) (int64, error) {
			done, err := conn.Exec(ctx, statement, before)
			return done.RowsAffected(), err
		})
		if err != nil && ctx.Err() == nil {
			slog.Warn("could not clean a table", "table", p.Table, "err", err)
		} else if n > 0 {
			slog.Info("old rows deleted", "table", p.Table, "rows", n)
		}
	}
	return nil
}
