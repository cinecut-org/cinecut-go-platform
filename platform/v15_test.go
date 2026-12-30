package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAnEventThatIsNeverAnsweredDoesNotHoldTheOthersBack(t *testing.T) {
	slow := errors.New("context deadline exceeded")
	send := func(bad ...int) (func([]int) error, *int) {
		calls := 0
		return func(items []int) error {
			calls++
			if slices.Contains(bad, items[0]) {
				return slow
			}
			return nil
		}, &calls
	}
	run := func(bad ...int) (Delivery[int], int) {
		f, calls := send(bad...)
		out := Deliver([]int{1, 2, 3, 4, 5, 6}, true, f)
		slices.Sort(out.Waiting)
		slices.Sort(out.Delivered)
		return out, *calls
	}
	out, _ := run(1)
	if !slices.Equal(out.Waiting, []int{1}) || !slices.Equal(out.Delivered, []int{2, 3, 4, 5, 6}) || !errors.Is(out.Err, slow) {
		t.Fatalf("one: %+v", out)
	}
	// several in a row: the last one shows that the service works
	if out, _ = run(1, 2, 3); !slices.Equal(out.Waiting, []int{1, 2, 3}) || !slices.Equal(out.Delivered, []int{4, 5, 6}) {
		t.Fatalf("three: %+v", out)
	}
	// it answers nothing: three calls, not six
	if out, calls := run(1, 2, 3, 4, 5, 6); len(out.Waiting) != 6 || calls != 3 {
		t.Fatalf("all: %+v after %d", out, calls)
	}
	// every item ends up somewhere, whatever fails
	for mask := range 64 {
		var bad []int
		for i := range 6 {
			if mask>>i&1 == 1 {
				bad = append(bad, i+1)
			}
		}
		out, _ := run(bad...)
		if all := append(slices.Clone(out.Waiting), out.Delivered...); len(all) != 6 || len(slices.Compact(slices.Sorted(slices.Values(all)))) != 6 {
			t.Fatalf("%v: %+v", bad, out)
		}
	}
	// a wrong token ends the pass at once
	calls := 0
	Deliver([]int{1, 2, 3}, true, func([]int) error { calls++; return answer(403) })
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestBackgroundJobsSurviveACrash(t *testing.T) {
	defer func(d time.Duration) { firstRestart = d }(firstRestart)
	firstRestart = time.Millisecond
	runs, done := 0, make(chan struct{})
	Go(context.Background(), "test", func(context.Context) {
		if runs++; runs < 3 {
			panic("boom")
		}
		close(done)
	})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("not started again")
	}
	ctx, stop := context.WithCancel(context.Background())
	KeepRunning(ctx, "stops", func(context.Context) { stop(); panic("boom") }) // returns: the service is stopping
	if Safely("x", func() { panic("boom") }) || !Safely("x", func() {}) {
		t.Fatal("Safely says whether it finished")
	}
}

func counted(m *Metrics) string {
	w := httptest.NewRecorder()
	m.write(w)
	var out []string
	for line := range strings.Lines(w.Body.String()) {
		if strings.HasPrefix(line, "http_requests_total") {
			out = append(out, strings.TrimSpace(line[strings.Index(line, "method"):]))
		}
	}
	return strings.Join(out, "\n")
}

func TestCrashesAndGivenUpRequestsAreNoSuccess(t *testing.T) {
	served := make(chan struct{}, 10)
	h := Instrument("v15", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { served <- struct{}{} }()
		switch r.URL.Path {
		case "/crash":
			panic("boom")
		case "/half":
			_, _ = io.WriteString(w, "half")
			_ = http.NewResponseController(w).Flush()
			panic("boom")
		case "/slow":
			<-r.Context().Done()
			w.WriteHeader(503)
		}
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	res, err := http.Get(srv.URL + "/crash")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 500 || !strings.Contains(string(b), "INTERNAL_ERROR") || res.Header.Get(HeaderRequestID) == "" {
		t.Fatalf("%d %s", res.StatusCode, b)
	}
	if res, err = http.Get(srv.URL + "/half"); err == nil {
		if _, err = io.ReadAll(res.Body); err == nil {
			t.Fatal("the caller must see that the answer is cut off")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/slow", nil)
	if _, err := http.DefaultClient.Do(req); err == nil {
		t.Fatal("expected to give up")
	}
	req, _ = http.NewRequest("BREW", srv.URL+"/", nil)
	if _, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		<-served
	}
	time.Sleep(50 * time.Millisecond)
	want := `method="GET",status="499"} 1
method="GET",status="500"} 2
method="OTHER",status="200"} 1`
	if got := counted(metricsFor("v15")); got != want {
		t.Fatalf("%s", got)
	}
	if n := metricsFor("v15").inFlight.Load(); n != 0 {
		t.Fatal(n)
	}
}

func TestTextPostgresCannotStore(t *testing.T) {
	for body, ok := range map[string]bool{
		`{"a":"x\u0000y"}`:     false,
		`{"a":"x\\u0000y"}`:    true, // a backslash and u0000
		`{"a":"x\\\u0000y"}`:   false,
		`{"a\u0000":"y"}`:      false,
		`{"a":"\u0001\u000a"}`: true,
	} {
		var v any
		w := httptest.NewRecorder()
		if got := DecodeJSON(w, httptest.NewRequest("POST", "/", strings.NewReader(body)), &v); got != ok || !ok && w.Code != 400 {
			t.Errorf("%s: %v %d", body, got, w.Code)
		}
		if !DecodeJSONAnyText(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(body)), &v) {
			t.Errorf("%s: any text", body)
		}
	}
	h := Instrument("v15t", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	for address, want := range map[string]int{
		"/x?q=a%00b": 400, "/x?a%00=b": 400, "/x?q=%ff": 400, "/x/a%00b": 400, "/x?q=caf%C3%A9+%E0%A4%95": 204, "/x?q=100%": 204,
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/x", nil)
		path, query, _ := strings.Cut(address, "?")
		r.URL.Path = strings.ReplaceAll(path, "%00", "\x00")
		r.URL.RawQuery = query
		if h.ServeHTTP(w, r); w.Code != want {
			t.Errorf("%s: %d", address, w.Code)
		}
	}
}

func TestDecodeOptionalJSON(t *testing.T) {
	for body, want := range map[string]int{"": 200, "  ": 200, "null": 200, `{"a":1}`: 200, "{": 400} {
		var v map[string]any
		w := httptest.NewRecorder()
		if ok := DecodeOptionalJSON(w, httptest.NewRequest("DELETE", "/", strings.NewReader(body)), &v); ok != (want == 200) || w.Code != want {
			t.Errorf("%q: %v %d", body, ok, w.Code)
		}
		if body == `{"a":1}` && v["a"] != 1.0 {
			t.Error(v)
		}
	}
}

func TestWriteJSONSaysWhenItCannot(t *testing.T) {
	w := httptest.NewRecorder()
	WriteJSON(w, 200, map[string]any{"a": make(chan int)})
	if w.Code != 500 || !strings.Contains(w.Body.String(), "INTERNAL_ERROR") {
		t.Fatal(w.Code, w.Body)
	}
}

func TestAFailingServiceIsNotAskedTwice(t *testing.T) {
	var calls atomic.Int32
	status := http.StatusServiceUnavailable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	c := InternalHTTPClient(5 * time.Second)
	get := func() {
		res, err := c.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	for range 20 {
		get()
	}
	if n := calls.Load(); n > 23 {
		t.Fatalf("%d requests for 20 calls", n)
	}
	status = 200
	get()
	status = 503
	calls.Store(0)
	get()
	if calls.Load() != 2 {
		t.Fatal("it answered again, so a failure is tried once more:", calls.Load())
	}
}

func TestInternalCallsDoNotFollowRedirects(t *testing.T) {
	var asked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusMovedPermanently))
	defer srv.Close()
	err := PostEvents(context.Background(), InternalHTTPClient(time.Second), srv.URL, "tok", map[string]any{}, 0)
	var a *Answered
	if !errors.As(err, &a) || a.Status != 301 || a.Final || asked.Load() != 0 {
		t.Fatal(err, asked.Load())
	}
}

func TestStatements(t *testing.T) {
	file := NoTransaction + `
-- it's a comment; with a semicolon;
CREATE INDEX CONCURRENTLY a ON t(x); -- why
CREATE FUNCTION f() RETURNS int LANGUAGE plpgsql AS $fn$
BEGIN
  PERFORM ';
';
  RETURN $1;
END $fn$;
/* a block;
*/
INSERT INTO t VALUES ('it''s;
here', E'a\';
b', "c;
d", a$b$c);
SELECT 1`
	got := statements(file)
	if len(got) != 4 {
		t.Fatalf("%d: %q", len(got), got)
	}
	for i, end := range []string{"ON t(x);", "END $fn$;", "a$b$c);", "SELECT 1"} {
		if !strings.HasSuffix(got[i], end) {
			t.Errorf("%d: %q", i, got[i])
		}
	}
	if got := statements("-- only\n/* comments */\n\n"); len(got) != 0 {
		t.Fatalf("%q", got)
	}
	if got := statements("SELECT 1;\r\nSELECT 2;\r\n"); len(got) != 2 {
		t.Fatalf("%q", got)
	}
}

func fresh(t *testing.T, tables string) (*pgxpool.Pool, *pgxpool.Pool) {
	a, b := testPool(t), testPool(t)
	drop := func() {
		_, _ = a.Exec(context.Background(), `DROP TABLE IF EXISTS schema_migrations, `+tables+` CASCADE`)
	}
	drop()
	t.Cleanup(drop)
	return a, b
}

func TestTwoInstancesAndAConcurrentIndex(t *testing.T) {
	a, b := fresh(t, "v15_big")
	ctx := context.Background()
	if _, err := a.Exec(ctx, `CREATE TABLE v15_big AS SELECT g AS id FROM generate_series(1, 1500000) g`); err != nil {
		t.Fatal(err)
	}
	files := fstest.MapFS{"0001_i.sql": {Data: []byte(NoTransaction + "\nCREATE INDEX CONCURRENTLY IF NOT EXISTS v15_i ON v15_big(id);\n" +
		"CREATE OR REPLACE FUNCTION v15_f() RETURNS int LANGUAGE plpgsql AS $$\nBEGIN\n  RETURN 1;\nEND $$;\n")}}
	errs := make(chan error, 2)
	for _, pool := range []*pgxpool.Pool{a, b} {
		go func() { errs <- Migrate(ctx, pool, files) }()
	}
	if err := errors.Join(<-errs, <-errs); err != nil {
		t.Fatal(err)
	}
	var valid bool
	var one int
	if err := a.QueryRow(ctx, `SELECT indisvalid, v15_f() FROM pg_index WHERE indexrelid = 'v15_i'::regclass`).Scan(&valid, &one); err != nil || !valid {
		t.Fatal(err, valid)
	}
	_, _ = a.Exec(ctx, `DROP FUNCTION v15_f()`)
	// the connection goes back with its time limit, and without the lock
	var limit string
	if err := a.QueryRow(ctx, `SHOW statement_timeout`).Scan(&limit); err != nil || limit != "1min" {
		t.Fatal(limit, err)
	}
	var locks int
	if err := a.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&locks); err != nil || locks != 0 {
		t.Fatal(locks, err)
	}
}

func TestAMigrationDoesNotFreezeATable(t *testing.T) {
	a, b := fresh(t, "v15_busy")
	ctx := context.Background()
	if _, err := a.Exec(ctx, `CREATE TABLE v15_busy (id int)`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MIGRATION_LOCK_TIMEOUT", "300ms")
	long := make(chan struct{})
	go func() { defer close(long); _, _ = b.Exec(ctx, `SELECT count(*), pg_sleep(2.5) FROM v15_busy`) }()
	time.Sleep(200 * time.Millisecond)
	migrated := make(chan error, 1)
	go func() {
		migrated <- Migrate(ctx, a, fstest.MapFS{"0001_a.sql": {Data: []byte("ALTER TABLE v15_busy ADD COLUMN x int;")}})
	}()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	if _, err := b.Exec(ctx, `SELECT 1 FROM v15_busy`); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatal("a read waited", took)
	}
	<-long
	if err := <-migrated; err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec(ctx, `SELECT x FROM v15_busy`); err != nil {
		t.Fatal(err)
	}
}

func TestAJobStopsWhenItsLockIsLost(t *testing.T) {
	a, b := testPool(t), testPool(t)
	defer func(d time.Duration) { lockCheck = d }(lockCheck)
	lockCheck = 20 * time.Millisecond
	ctx := context.Background()
	name := fmt.Sprint("v15-", os.Getpid())
	ran, err := RunExclusive(ctx, a, name, func(job context.Context) error {
		if _, err := b.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`); err != nil {
			t.Error(err)
		}
		select {
		case <-job.Done():
		case <-time.After(5 * time.Second):
			t.Error("the job was not told")
		}
		return job.Err()
	})
	if !ran || !errors.Is(err, ErrLockLost) {
		t.Fatal(ran, err)
	}
	// a normal pass: watched all along, and the lock is free afterwards
	for range 2 {
		if ran, err := RunExclusive(ctx, a, name, func(context.Context) error { time.Sleep(100 * time.Millisecond); return nil }); !ran || err != nil {
			t.Fatal(ran, err)
		}
	}
}

func TestOneConnectionIsEnoughToPurge(t *testing.T) {
	t.Setenv("DB_MAX_CONNS", "1")
	pool := testPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS v15_old (at timestamp)`); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(context.Background(), `DROP TABLE v15_old`) //nolint:errcheck
	if _, err := pool.Exec(ctx, `INSERT INTO v15_old VALUES ('2020-01-01'), (now() at time zone 'utc')`); err != nil {
		t.Fatal(err)
	}
	if err := purgeAll(ctx, pool, []Purge{{Table: "v15_old", Column: "at", Keep: time.Hour}}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM v15_old`).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err := RunExclusive(ctx, pool, "x", func(context.Context) error { return nil }); err == nil {
		t.Fatal("a job beside its lock needs two connections")
	}
	for _, v := range []string{"0", "4294967297", "1001", "x"} {
		t.Setenv("DB_MAX_CONNS", v)
		if _, err := OpenDB(ctx, "postgres://a:b@127.0.0.1:1/x"); err == nil || !strings.Contains(err.Error(), "DB_MAX_CONNS") {
			t.Errorf("%s: %v", v, err)
		}
	}
}
