package platform

import (
	"context"
	"hash/fnv"

	"github.com/jackc/pgx/v5/pgxpool"
)

// lockKey: the advisory lock key of a job name (FNV-1a, 64 bits). Postgres advisory locks are per database, so two
// services never compete; keep names unique within a service.
func lockKey(name string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("cinecut-job:" + name))
	return int64(h.Sum64())
}

// TryLock takes the named job lock for as long as the returned release is not called (it holds one connection of
// the pool meanwhile): ok is false when another instance holds it. The lock goes with the connection, so an instance
// that dies frees it. Use RunExclusive for one pass of a job.
func TryLock(ctx context.Context, pool *pgxpool.Pool, name string) (release func(), ok bool, err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	key := lockKey(name)
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&ok); err != nil {
		conn.Release()
		return nil, false, err
	}
	if !ok {
		conn.Release()
		return nil, false, nil
	}
	return func() {
		if _, err := conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, key); err != nil {
			// a broken connection: drop it, which frees the lock
			_ = conn.Conn().Close(context.Background())
		}
		conn.Release()
	}, true, nil
}

// RunExclusive runs fn on the one instance that takes the named lock: ran is false (and fn not called) when another
// instance is running it. For background jobs every instance schedules (sweeps, reminders, purges, refreshes).
func RunExclusive(ctx context.Context, pool *pgxpool.Pool, name string, fn func(ctx context.Context) error) (ran bool, err error) {
	release, ok, err := TryLock(ctx, pool, name)
	if err != nil || !ok {
		return false, err
	}
	defer release()
	return true, fn(ctx)
}
