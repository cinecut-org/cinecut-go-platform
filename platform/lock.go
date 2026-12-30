package platform

import (
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// lockKey: the advisory lock key of a job name (FNV-1a, 64 bits). Postgres advisory locks are per database, so two
// services never compete; keep names unique within a service.
func lockKey(name string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("cinecut-job:" + name))
	return int64(h.Sum64())
}

// tidyUp: how long giving a lock back, or asking whether it is still held, may take.
const tidyUp = 5 * time.Second

// takeLock takes the named job lock on a connection of the pool; nil when another instance holds it.
func takeLock(ctx context.Context, pool *pgxpool.Pool, name string) (*pgxpool.Conn, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, lockKey(name)).Scan(&ok); err != nil || !ok {
		conn.Release()
		return nil, err
	}
	return conn, nil
}

// freeLock gives the lock and its connection back.
func freeLock(conn *pgxpool.Conn, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), tidyUp)
	defer cancel()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, lockKey(name)); err != nil {
		// a broken connection: drop it, which frees the lock
		_ = conn.Conn().Close(ctx)
	}
	conn.Release()
}

// TryLock takes the named job lock for as long as the returned release is not called (it holds one connection of
// the pool meanwhile): ok is false when another instance holds it. The lock goes with the connection, so an instance
// that dies frees it; so does a connection that breaks, and the holder is not told: use RunExclusive for one pass of a
// job, which stops the job then.
func TryLock(ctx context.Context, pool *pgxpool.Pool, name string) (release func(), ok bool, err error) {
	conn, err := takeLock(ctx, pool, name)
	if err != nil || conn == nil {
		return nil, false, err
	}
	return func() { freeLock(conn, name) }, true, nil
}

// ErrLockLost: the connection that held a job's lock broke while the job ran, so another instance may run it by now.
var ErrLockLost = errors.New("the job's lock was lost with its database connection")

// lockCheck is how often RunExclusive looks whether it still has its lock.
var lockCheck = 5 * time.Second

// RunExclusive runs fn on the one instance that takes the named lock: ran is false (and fn not called) when another
// instance is running it. For background jobs every instance schedules (sweeps, reminders, purges, refreshes).
// When the lock is lost, fn's context ends, with ErrLockLost as its cause: fn must stop when its context does.
// It holds one connection of the pool beside those fn uses, so the pool needs at least two.
func RunExclusive(ctx context.Context, pool *pgxpool.Pool, name string, fn func(ctx context.Context) error) (ran bool, err error) {
	if pool.Config().MaxConns < 2 {
		return false, errors.New("the job " + name + " needs a pool of at least two connections (DB_MAX_CONNS)")
	}
	conn, err := takeLock(ctx, pool, name)
	if err != nil || conn == nil {
		return false, err
	}
	defer freeLock(conn, name)
	jobCtx, end := context.WithCancelCause(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-jobCtx.Done():
				return
			case <-time.After(lockCheck):
			}
			askCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tidyUp)
			_, err := conn.Exec(askCtx, `SELECT 1`)
			cancel()
			if err != nil {
				slog.Warn("a background job lost its lock and is stopped", "job", name, "err", err)
				end(ErrLockLost)
				return
			}
		}
	}()
	defer func() { // before the lock is given back: the connection can only do one thing at a time
		end(nil)
		<-watched
	}()
	err = fn(jobCtx)
	if errors.Is(context.Cause(jobCtx), ErrLockLost) {
		err = ErrLockLost
	}
	return true, err
}
