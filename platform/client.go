package platform

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// InternalHTTPClient is the client for calls to other CineCut services: X-Request-Id is sent on from the request's
// context (so one request can be followed through every service's log), and a GET or HEAD that could not connect, or
// was answered 502, 503 or 504, is tried once more after about 200 ms, while its context allows. A service that failed
// the last few requests is not asked twice until it answers again: repeating every call, in each service of a chain,
// multiplies the load on the one that is already in trouble. Other methods are never repeated: the service may have
// acted on them. A redirect is not followed (it is the answer): the internal token would go to wherever it points, and a
// POST would become a GET without its body. Services still set X-Internal-Token themselves.
func InternalHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &internalTransport{base: internalBase},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// internalBase keeps more idle connections to a service than Go's two: these clients call a handful of hosts many
// times at once, and every connection over the limit was closed after one use and opened again for the next call.
var internalBase = func() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok { // replaced by the program
		return http.DefaultTransport
	}
	t := base.Clone()
	t.MaxIdleConns, t.MaxIdleConnsPerHost = 256, 64
	return t
}()

// InternalTransport wraps base (nil: the one InternalHTTPClient uses) the same way, for a client built elsewhere.
func InternalTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = internalBase
	}
	return &internalTransport{base: base}
}

type internalTransport struct{ base http.RoundTripper }

// retryPause is waited before the second try, half of it more or less, so that callers do not come back all at once.
const retryPause = 200 * time.Millisecond

// failingAfter: a service that failed this many requests in a row is not asked twice until it answers again.
const failingAfter = 5

// failures: per host, the requests in a row that failed (*atomic.Int32). A service calls a handful of hosts.
var failures sync.Map

func failuresOf(host string) *atomic.Int32 {
	if n, ok := failures.Load(host); ok {
		return n.(*atomic.Int32)
	}
	n, _ := failures.LoadOrStore(host, new(atomic.Int32))
	return n.(*atomic.Int32)
}

func overloaded(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

func (t *internalTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if id := RequestIDFrom(r.Context()); id != "" && r.Header.Get(HeaderRequestID) == "" {
		r = r.Clone(r.Context())
		r.Header.Set(HeaderRequestID, id)
	}
	idempotent := (r.Method == http.MethodGet || r.Method == http.MethodHead) && (r.Body == nil || r.Body == http.NoBody)
	failed := failuresOf(r.URL.Host)
	for again := idempotent; ; again = false {
		res, err := t.base.RoundTrip(r)
		switch {
		case err == nil && !overloaded(res.StatusCode):
			failed.Store(0)
			return res, nil
		case errors.Is(r.Context().Err(), context.Canceled): // the caller gave up: that says nothing about the service
			return res, err
		}
		if n := failed.Add(1); !again || n >= failingAfter {
			return res, err
		}
		pause := time.NewTimer(retryPause/2 + rand.N(retryPause))
		select {
		case <-r.Context().Done(): // no time for another try: what there is, is the answer
			pause.Stop()
			return res, err
		case <-pause.C:
		}
		if res != nil {
			_ = res.Body.Close()
		}
	}
}
