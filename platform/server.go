package platform

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"
)

// draining is set when the process has been told to stop: /readyz answers 503 from then on (see Instrument), so the
// load balancer stops sending requests before the server stops taking them.
var draining atomic.Bool

// Draining reports whether the process is shutting down.
func Draining() bool { return draining.Load() }

// ServerSettings are Serve's limits, from the environment.
type ServerSettings struct {
	// HTTP_READ_TIMEOUT (default 60s): the whole request, body included, must arrive within it
	ReadTimeout time.Duration
	// HTTP_WRITE_TIMEOUT (default 0: none, as exports stream): the whole answer must be written within it
	WriteTimeout time.Duration
	// SHUTDOWN_DRAIN (default 5s): how long /readyz answers 503 before the server stops taking requests
	Drain time.Duration
	// SHUTDOWN_TIMEOUT (default 20s): how long requests in flight get to finish
	ShutdownTimeout time.Duration
}

func duration(name, def string) (time.Duration, error) {
	v := Getenv(name, def)
	if v == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s must be a duration like 30s, not %q", name, v)
	}
	return d, nil
}

// ServerSettingsFromEnv reads ServerSettings.
func ServerSettingsFromEnv() (ServerSettings, error) {
	var s ServerSettings
	var err error
	for _, f := range []struct {
		into      *time.Duration
		name, def string
	}{
		{&s.ReadTimeout, "HTTP_READ_TIMEOUT", "60s"},
		{&s.WriteTimeout, "HTTP_WRITE_TIMEOUT", "0"},
		{&s.Drain, "SHUTDOWN_DRAIN", "5s"},
		{&s.ShutdownTimeout, "SHUTDOWN_TIMEOUT", "20s"},
	} {
		if *f.into, err = duration(f.name, f.def); err != nil {
			return s, err
		}
	}
	return s, nil
}

// Serve runs handler on :PORT (default 8080) until SIGINT/SIGTERM, with Instrument around it (request ids, access
// log, /metrics, /readyz answering 503 while draining). On a signal: /readyz turns 503 for SHUTDOWN_DRAIN, then the
// server stops taking requests and gives those in flight SHUTDOWN_TIMEOUT.
func Serve(service string, handler http.Handler) error {
	settings, err := ServerSettingsFromEnv()
	if err != nil {
		return err
	}
	addr := ":" + Getenv("PORT", "8080")
	srv := &http.Server{
		Addr:              addr,
		Handler:           Instrument(service, handler),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       settings.ReadTimeout,
		WriteTimeout:      settings.WriteTimeout,
		IdleTimeout:       2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errs := make(chan error, 1)
	go func() {
		slog.Info("listening", "service", service, "addr", addr)
		errs <- srv.ListenAndServe()
	}()
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	draining.Store(true)
	slog.Info("draining", "service", service, "for", settings.Drain.String())
	time.Sleep(settings.Drain)
	slog.Info("shutting down", "service", service)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), settings.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
