package platform

import (
	"net/http"
	"time"
)

// InternalHTTPClient is the client for calls to other CineCut services: X-Request-Id is sent on from the request's
// context (so one request can be followed through every service's log), and a GET or HEAD that could not connect, or
// was answered 502, 503 or 504, is tried again twice (after 100 ms and 300 ms) while its context allows. Other
// methods are never repeated: the service may have acted on them. Services still set X-Internal-Token themselves.
func InternalHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &internalTransport{base: http.DefaultTransport}}
}

// InternalTransport wraps base (nil: http.DefaultTransport) the same way, for a client built elsewhere.
func InternalTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &internalTransport{base: base}
}

type internalTransport struct{ base http.RoundTripper }

var retryPauses = []time.Duration{100 * time.Millisecond, 300 * time.Millisecond}

func (t *internalTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if id := RequestIDFrom(r.Context()); id != "" && r.Header.Get(HeaderRequestID) == "" {
		r = r.Clone(r.Context())
		r.Header.Set(HeaderRequestID, id)
	}
	idempotent := (r.Method == http.MethodGet || r.Method == http.MethodHead) && (r.Body == nil || r.Body == http.NoBody)
	for attempt := 0; ; attempt++ {
		res, err := t.base.RoundTrip(r)
		retry := idempotent && attempt < len(retryPauses) &&
			(err != nil || res.StatusCode == http.StatusBadGateway || res.StatusCode == http.StatusServiceUnavailable ||
				res.StatusCode == http.StatusGatewayTimeout)
		if !retry {
			return res, err
		}
		if res != nil {
			_ = res.Body.Close()
		}
		select {
		case <-r.Context().Done():
			if err == nil {
				err = r.Context().Err()
			}
			return nil, err
		case <-time.After(retryPauses[attempt]):
		}
	}
}
