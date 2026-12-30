package platform

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func answer(status int) error {
	return &Answered{Status: status, Final: FinalAnswer(status, time.Minute)}
}

func TestWhichAnswersAreFinal(t *testing.T) {
	for status, want := range map[int]bool{400: true, 409: true, 413: true, 422: true, 401: false, 403: false, 404: false,
		405: false, 408: false, 429: false, 500: false, 503: false, 302: false} {
		if got := FinalAnswer(status, time.Hour); got != want {
			t.Errorf("%d: %v", status, got)
		}
	}
	if !FinalAnswer(404, 73*time.Hour) || FinalAnswer(403, 1000*time.Hour) {
		t.Error("an address that stays wrong is given up after three days, a wrong token never")
	}
}

func TestOneBadEventDoesNotTakeTheOthersWithIt(t *testing.T) {
	calls := 0
	send := func(bad int, status int) func([]int) error {
		return func(items []int) error {
			calls++
			if slices.Contains(items, bad) {
				return answer(status)
			}
			return nil
		}
	}
	out := Deliver([]int{1, 2, 3}, false, send(2, 400))
	if !slices.Equal(out.Delivered, []int{1, 3}) || len(out.Refused) != 1 || out.Refused[0].Item != 2 || out.Err != nil || calls != 4 {
		t.Fatalf("%+v after %d calls", out, calls)
	}
	// a wrong token: nothing is set aside, and the others are not tried one by one
	calls = 0
	out = Deliver([]int{1, 2, 3}, false, send(2, 403))
	if len(out.Waiting) != 3 || out.Err == nil || calls != 1 {
		t.Fatalf("%+v after %d calls", out, calls)
	}
	// a batch that keeps failing with a 500: sent one by one, the good ones go through and the bad one waits
	out = Deliver([]int{1, 2, 3}, true, send(2, 500))
	if !slices.Equal(out.Delivered, []int{1, 3}) || !slices.Equal(out.Waiting, []int{2}) || out.Err == nil {
		t.Fatalf("%+v", out)
	}
	// the service cannot be reached: the rest is not tried
	calls = 0
	out = Deliver([]int{1, 2, 3}, true, func([]int) error {
		calls++
		return &url.Error{Op: "Post", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}
	})
	if len(out.Waiting) != 3 || calls != 1 {
		t.Fatalf("%+v after %d calls", out, calls)
	}
	if out = Deliver(nil, false, send(0, 500)); out.Err != nil {
		t.Fatal(out.Err)
	}
}

func TestPostEvents(t *testing.T) {
	status := http.StatusOK
	var token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token = r.Header.Get(HeaderInternalToken)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	post := func() error {
		return PostEvents(context.Background(), InternalHTTPClient(time.Second), srv.URL, "tok", map[string]any{"events": []int{}}, 0)
	}
	if err := post(); err != nil || token != "tok" {
		t.Fatal(err, token)
	}
	status = http.StatusBadRequest
	var a *Answered
	if err := post(); !errors.As(err, &a) || !a.Final {
		t.Fatal(err)
	}
}

func TestTheOldTokenWorksWhileItIsChanged(t *testing.T) {
	if !InternalCaller("new", "new") || InternalCaller("old", "new") || InternalCaller("", "") {
		t.Fatal("only the token, and never an empty one")
	}
	t.Setenv("INTERNAL_API_TOKEN_PREVIOUS", "old")
	if !InternalCaller("new", "new") || !InternalCaller("old", "new") || InternalCaller("other", "new") {
		t.Fatal("both tokens while the token is changed")
	}
	if InternalCaller("old", "") {
		t.Fatal("no token configured: nobody")
	}
}

func TestPlaybackLinksAreNotLogged(t *testing.T) {
	for path, want := range map[string]string{
		"/stream/abc.def/movies/1/manifests/master.m3u8": "/stream/***/movies/1/manifests/master.m3u8",
		"/stream/abc":                            "/stream/***",
		"/drm/licenses/abc.def/movies/1":         "/drm/licenses/***/movies/1",
		"/drm/license/clearkey/abc.def/movies/1": "/drm/license/clearkey/***/movies/1",
		"/movies/1":                              "/movies/1",
		"/api/v1/stream/a/b":                     "/api/v1/stream/***/b",
	} {
		if got := loggable(path); got != want {
			t.Errorf("%s: %s", path, got)
		}
	}
}

// A burst of calls to one service: the connections are kept for the next burst.
func TestInternalCallsKeepTheirConnections(t *testing.T) {
	var opened atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	client := InternalHTTPClient(5 * time.Second)
	burst := func() {
		done := make(chan struct{}, 20)
		for range 20 {
			go func() {
				if res, err := client.Get(srv.URL); err == nil {
					_, _ = io.Copy(io.Discard, res.Body)
					_ = res.Body.Close()
				}
				done <- struct{}{}
			}()
		}
		for range 20 {
			<-done
		}
	}
	burst()
	first := opened.Load()
	burst()
	if again := opened.Load() - first; again > 2 {
		t.Fatalf("%d connections opened for a second burst (%d for the first)", again, first)
	}
}

func TestPurge(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS purge_test; CREATE TABLE purge_test (id int, at timestamp(6), done boolean);
		INSERT INTO purge_test SELECT i, (now() AT TIME ZONE 'utc') - interval '40 days', i > 0 FROM generate_series(0, 12000) i;
		INSERT INTO purge_test VALUES (-1, now() AT TIME ZONE 'utc', true)`); err != nil {
		t.Fatal(err)
	}
	n, err := PurgeOnce(ctx, pool, Purge{Table: "purge_test", Column: "at", Keep: 30 * 24 * time.Hour, Where: "done"})
	if err != nil || n != 12000 {
		t.Fatal(n, err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM purge_test WHERE id IN (0, -1)`).Scan(&left); err != nil || left != 2 {
		t.Fatal(left, err)
	}
}
