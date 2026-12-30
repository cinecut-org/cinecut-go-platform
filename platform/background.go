package platform

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"
)

// Background work. A panic in a goroutine ends the whole process, with every request it was answering: Go's servers
// catch it for requests only. So background work is started with Go or KeepRunning (a job that runs as long as the
// service does) or Safely (something done once), never with a bare go statement.

// the pauses before a job that crashed is started again: they double, and begin small again after a quiet while
var (
	firstRestart = time.Second
	lastRestart  = time.Minute
	quietFor     = 10 * time.Minute
)

// Go runs a job in the background until it returns or ctx ends. When it panics, that is logged and it is started again
// after a pause.
func Go(ctx context.Context, name string, job func(ctx context.Context)) {
	go KeepRunning(ctx, name, job)
}

// KeepRunning is Go for a caller that has its own goroutine: it returns when the job does.
func KeepRunning(ctx context.Context, name string, job func(ctx context.Context)) {
	pause := firstRestart
	for {
		started := time.Now()
		if Safely(name, func() { job(ctx) }) || ctx.Err() != nil {
			return
		}
		if time.Since(started) > quietFor {
			pause = firstRestart
		}
		slog.Warn("a background job starts again after a crash", "job", name, "in", pause.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		pause = min(pause*2, lastRestart)
	}
}

// Safely runs fn here and now, and says whether it came to its end: a panic in it is logged, not passed on.
func Safely(name string, fn func()) (finished bool) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("a background job crashed", "job", name, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
		}
	}()
	fn()
	return true
}
