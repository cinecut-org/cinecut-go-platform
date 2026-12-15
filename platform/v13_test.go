package platform

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func decode(body string) (int, string, map[string]any) {
	var v map[string]any
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/", strings.NewReader(body))
	if !DecodeJSON(rec, r, &v) {
		return rec.Code, rec.Body.String(), nil
	}
	return 200, "", v
}

func TestDecodeJSONTakesExactlyOneValue(t *testing.T) {
	if code, _, v := decode(` {"a": 1} `); code != 200 || v["a"] != 1.0 {
		t.Fatalf("%d %v", code, v)
	}
	for body, want := range map[string]string{
		`{"a":1} garbage`:  "must be a single JSON value",
		`{}{}`:             "must be a single JSON value",
		`null`:             "The request body is empty.",
		``:                 "The request body is empty.",
		`{"a":`:            "not valid JSON",
		`[1]`:              "wrong type",
		`{"a":1}` + " \n ": "",
	} {
		code, msg, _ := decode(body)
		if want == "" {
			if code != 200 {
				t.Fatalf("%q: %d %s", body, code, msg)
			}
			continue
		}
		if code != 400 || !strings.Contains(msg, want) {
			t.Fatalf("%q: %d %s (want %q)", body, code, msg, want)
		}
	}
	big := `{"a":"` + strings.Repeat("x", MaxBodyBytes) + `"}`
	if code, msg, _ := decode(big); code != 400 || !strings.Contains(msg, "too large") {
		t.Fatalf("%d %s", code, msg)
	}
	if code, msg, _ := decode(`{"a":1}` + strings.Repeat(" ", MaxBodyBytes)); code != 400 || !strings.Contains(msg, "too large") {
		t.Fatalf("trailing padding past the limit: %d %s", code, msg)
	}
}

func TestLocalTimeReadsNull(t *testing.T) {
	var v struct {
		At  LocalTime  `json:"at"`
		Opt *LocalTime `json:"opt"`
	}
	if err := json.Unmarshal([]byte(`{"at": null, "opt": null}`), &v); err != nil || !v.At.IsZero() || v.Opt != nil {
		t.Fatalf("%v %+v", err, v)
	}
	out, _ := json.Marshal(v)
	if string(out) != `{"at":null,"opt":null}` {
		t.Fatal(string(out))
	}
}

func TestInstrument(t *testing.T) {
	t.Cleanup(func() { draining.Store(false) })
	var seen string
	h := Instrument("demo", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = RequestIDFrom(r.Context()) + "|" + r.Header.Get(HeaderRequestID)
		if r.URL.Path == "/fail" {
			WriteError(w, 500, "X", "y")
			return
		}
		WriteJSON(w, 200, map[string]any{})
	}))
	do := func(method, path, id string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if id != "" {
			r.Header.Set(HeaderRequestID, id)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	// the gateway's id is kept, on the request and the answer
	rec := do("GET", "/titles", "req-1.a:b")
	if rec.Header().Get(HeaderRequestID) != "req-1.a:b" || seen != "req-1.a:b|req-1.a:b" {
		t.Fatalf("%q %q", rec.Header().Get(HeaderRequestID), seen)
	}
	// none, or an unsafe one: a new one
	for _, id := range []string{"", "bad id\n", strings.Repeat("a", 129)} {
		rec = do("GET", "/titles", id)
		got := rec.Header().Get(HeaderRequestID)
		if got == id || len(got) != 36 || !strings.HasSuffix(seen, got) {
			t.Fatalf("%q -> %q (%q)", id, got, seen)
		}
	}
	do("POST", "/fail", "")
	do("GET", "/healthz", "")
	m := do("GET", "/metrics", "").Body.String()
	for _, want := range []string{
		`http_requests_total{service="demo",method="GET",status="200"} 4`,
		`http_requests_total{service="demo",method="POST",status="500"} 1`,
		`http_request_duration_seconds_count{service="demo",method="GET"} 4`,
		`http_request_duration_seconds_bucket{service="demo",method="GET",le="+Inf"} 4`,
		`http_requests_in_flight{service="demo"} 0`,
	} {
		if !strings.Contains(m, want) {
			t.Fatalf("missing %s in\n%s", want, m)
		}
	}
	if strings.Contains(m, "healthz") {
		t.Fatal("probes are not counted")
	}
	// draining: /readyz answers 503 whatever the service says
	if do("GET", "/readyz", "").Code != 200 {
		t.Fatal("ready before draining")
	}
	draining.Store(true)
	if rec := do("GET", "/readyz", ""); rec.Code != 503 || !strings.Contains(rec.Body.String(), "draining") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if do("GET", "/titles", "").Code != 200 {
		t.Fatal("requests are still answered while draining")
	}
}

func TestReady(t *testing.T) {
	t.Cleanup(func() { draining.Store(false) })
	fine := Check{Name: "redis", Fn: func(context.Context) error { return nil }}
	broken := Check{Name: "database", Fn: func(context.Context) error { return errors.New("connection refused") }}
	ask := func(h http.HandlerFunc) (int, string) {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest("GET", "/readyz", nil))
		return rec.Code, rec.Body.String()
	}
	if code, body := ask(Ready("demo", fine)); code != 200 || !strings.Contains(body, `"status":"ok"`) {
		t.Fatal(code, body)
	}
	if code, body := ask(Ready("demo", fine, broken)); code != 503 || !strings.Contains(body, "database: connection refused") {
		t.Fatal(code, body)
	}
	draining.Store(true)
	if code, _ := ask(Ready("demo", fine)); code != 503 {
		t.Fatal(code)
	}
}

func TestServerSettings(t *testing.T) {
	s, err := ServerSettingsFromEnv()
	if err != nil || s.ReadTimeout != time.Minute || s.WriteTimeout != 0 || s.Drain != 5*time.Second || s.ShutdownTimeout != 20*time.Second {
		t.Fatalf("%+v %v", s, err)
	}
	t.Setenv("HTTP_WRITE_TIMEOUT", "2m")
	t.Setenv("SHUTDOWN_DRAIN", "0")
	if s, err = ServerSettingsFromEnv(); err != nil || s.WriteTimeout != 2*time.Minute || s.Drain != 0 {
		t.Fatalf("%+v %v", s, err)
	}
	t.Setenv("HTTP_READ_TIMEOUT", "soon")
	if _, err := ServerSettingsFromEnv(); err == nil || !strings.Contains(err.Error(), "HTTP_READ_TIMEOUT") {
		t.Fatal(err)
	}
}

func TestPoolSettings(t *testing.T) {
	url := "postgres://u:p@localhost:5432/db"
	cfg, _ := pgxpool.ParseConfig(url)
	if err := poolSettings(cfg, url); err != nil || cfg.MaxConns != 10 || cfg.MaxConnLifetime != 30*time.Minute ||
		cfg.ConnConfig.RuntimeParams["statement_timeout"] != "60000" {
		t.Fatalf("%v %d %v %v", err, cfg.MaxConns, cfg.MaxConnLifetime, cfg.ConnConfig.RuntimeParams)
	}
	t.Setenv("DB_MAX_CONNS", "4")
	t.Setenv("DB_MIN_CONNS", "1")
	t.Setenv("DB_STATEMENT_TIMEOUT", "0")
	t.Setenv("DB_MAX_CONN_LIFETIME", "5m")
	cfg, _ = pgxpool.ParseConfig(url)
	if err := poolSettings(cfg, url); err != nil || cfg.MaxConns != 4 || cfg.MinConns != 1 || cfg.MaxConnLifetime != 5*time.Minute ||
		cfg.ConnConfig.RuntimeParams["statement_timeout"] != "0" {
		t.Fatalf("%v %+v", err, cfg)
	}
	t.Setenv("DB_MIN_CONNS", "9")
	cfg, _ = pgxpool.ParseConfig(url)
	if err := poolSettings(cfg, url); err == nil {
		t.Fatal("more minimum than maximum connections")
	}
	// the URL's own pool size stands when no variable is set
	t.Setenv("DB_MAX_CONNS", "")
	t.Setenv("DB_MIN_CONNS", "")
	withSize := url + "?pool_max_conns=3"
	cfg, _ = pgxpool.ParseConfig(withSize)
	if err := poolSettings(cfg, withSize); err != nil || cfg.MaxConns != 3 {
		t.Fatalf("%v %d", err, cfg.MaxConns)
	}
}

func TestInternalHTTPClient(t *testing.T) {
	var calls atomic.Int32
	var gotID atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		gotID.Store(r.Header.Get(HeaderRequestID))
		if r.URL.Path == "/flaky" && n < 3 {
			w.WriteHeader(503)
			return
		}
		if r.URL.Path == "/down" {
			w.WriteHeader(502)
			return
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := InternalHTTPClient(5 * time.Second)
	ctx := WithRequestID(context.Background(), "req-42")
	get := func(path, method string) int {
		calls.Store(0)
		r, _ := http.NewRequestWithContext(ctx, method, srv.URL+path, nil)
		res, err := c.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if code := get("/flaky", "GET"); code != 200 || calls.Load() != 3 || gotID.Load() != "req-42" {
		t.Fatalf("%d after %d calls, id %v", code, calls.Load(), gotID.Load())
	}
	if code := get("/down", "GET"); code != 502 || calls.Load() != 3 {
		t.Fatalf("gives up after three tries: %d %d", code, calls.Load())
	}
	if code := get("/down", "POST"); code != 502 || calls.Load() != 1 {
		t.Fatalf("a POST is never repeated: %d %d", code, calls.Load())
	}
	// nothing listens: GET is tried three times, then the error
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	r, _ := http.NewRequestWithContext(ctx, "GET", dead.URL, nil)
	if _, err := c.Do(r); err == nil {
		t.Fatal("expected an error")
	}
}

func testPool(t *testing.T) *pgxpool.Pool {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	pool, err := OpenDB(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestMigrateKeepsChecksumsAndRunsWithoutATransaction(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	pool.Exec(ctx, `DROP TABLE IF EXISTS schema_migrations, mig13`)                       //nolint:errcheck
	t.Cleanup(func() { pool.Exec(ctx, `DROP TABLE IF EXISTS schema_migrations, mig13`) }) //nolint:errcheck
	files := fstest.MapFS{
		"0001_a.sql": {Data: []byte("CREATE TABLE mig13 (n int);\r\nINSERT INTO mig13 VALUES (1);\r\n")},
		"0002_index.sql": {Data: []byte(NoTransaction + "\n-- built without locking the table\n" +
			"DROP INDEX IF EXISTS mig13_n;\nCREATE INDEX CONCURRENTLY IF NOT EXISTS mig13_n ON mig13 (n);\n")},
	}
	if err := Migrate(ctx, pool, files); err != nil {
		t.Fatal(err)
	}
	var valid bool
	if err := pool.QueryRow(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = 'mig13_n'::regclass`).Scan(&valid); err != nil || !valid {
		t.Fatalf("index: %v %v", valid, err)
	}
	// the same text with Unix line endings (another checkout) is the same file
	files["0001_a.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE mig13 (n int);\nINSERT INTO mig13 VALUES (1);\n")}
	if err := Migrate(ctx, pool, files); err != nil {
		t.Fatal(err)
	}
	// an edit is refused, or only logged when allowed
	files["0001_a.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE mig13 (n bigint);")}
	if err := Migrate(ctx, pool, files); err == nil || !strings.Contains(err.Error(), "changed after it was applied") {
		t.Fatal(err)
	}
	t.Setenv("MIGRATIONS_ALLOW_CHANGED", "true")
	if err := Migrate(ctx, pool, files); err != nil {
		t.Fatal(err)
	}
	// a database migrated before checksums: the column is filled in, nothing runs again
	pool.Exec(ctx, `UPDATE schema_migrations SET checksum = NULL`) //nolint:errcheck
	t.Setenv("MIGRATIONS_ALLOW_CHANGED", "")
	if err := Migrate(ctx, pool, files); err != nil {
		t.Fatal(err)
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE checksum IS NOT NULL`).Scan(&n) //nolint:errcheck
	if n != 2 {
		t.Fatalf("%d checksums", n)
	}
	// migrations are not bound by the pool's statement timeout
	t.Setenv("DB_STATEMENT_TIMEOUT", "100ms")
	short, err := OpenDB(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer short.Close()
	if _, err := short.Exec(ctx, `SELECT pg_sleep(0.3)`); err == nil {
		t.Fatal("the statement timeout should have cancelled it")
	}
	files["0003_slow.sql"] = &fstest.MapFile{Data: []byte(`SELECT pg_sleep(0.3)`)}
	if err := Migrate(ctx, short, files); err != nil {
		t.Fatal(err)
	}
	if _, err := short.Exec(ctx, `SELECT pg_sleep(0.3)`); err == nil {
		t.Fatal("the timeout is back after migrating")
	}
}

func TestJobLock(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	release, ok, err := TryLock(ctx, pool, "sweep")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, again, _ := TryLock(ctx, pool, "sweep"); again {
		t.Fatal("held by the first")
	}
	ran, err := RunExclusive(ctx, pool, "sweep", func(context.Context) error { return nil })
	if ran || err != nil {
		t.Fatal("another instance holds it", ran, err)
	}
	if ran, _ := RunExclusive(ctx, pool, "other-job", func(context.Context) error { return nil }); !ran {
		t.Fatal("another name is another lock")
	}
	release()
	boom := errors.New("boom")
	ran, err = RunExclusive(ctx, pool, "sweep", func(context.Context) error { return boom })
	if !ran || !errors.Is(err, boom) {
		t.Fatal(ran, err)
	}
	release, ok, _ = TryLock(ctx, pool, "sweep")
	if !ok {
		t.Fatal("released after the run")
	}
	release()
}
