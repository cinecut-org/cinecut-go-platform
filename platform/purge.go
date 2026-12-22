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
	where := ""
	if p.Where != "" {
		where = " AND (" + p.Where + ")"
	}
	statement := `DELETE FROM ` + p.Table + ` WHERE ctid = ANY(ARRAY(SELECT ctid FROM ` + p.Table + ` WHERE ` + p.Column +
		` < $1` + where + ` LIMIT ` + strconv.Itoa(purgeBatch) + `))`
	before := time.Now().UTC().Add(-p.Keep)
	var total int64
	for {
		done, err := pool.Exec(ctx, statement, before)
		if err != nil {
			return total, err
		}
		total += done.RowsAffected()
		if done.RowsAffected() < purgeBatch {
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
		_, err := RunExclusive(ctx, pool, "purge", func(ctx context.Context) error {
			for _, p := range purges {
				n, err := PurgeOnce(ctx, pool, p)
				if err != nil {
					slog.Warn("could not clean a table", "table", p.Table, "err", err)
				} else if n > 0 {
					slog.Info("old rows deleted", "table", p.Table, "rows", n)
				}
			}
			return nil
		})
		if err != nil {
			slog.Warn("could not start the clean-up of old rows", "err", err)
		}
	}
}
