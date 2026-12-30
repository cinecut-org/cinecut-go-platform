package platform

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// latency buckets, seconds
var buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type series struct {
	count  int64
	sum    float64
	counts []int64 // per bucket, not cumulative
}

// Metrics is a service's request counters and pools, written in the Prometheus text format at GET /metrics:
// http_requests_total{method,status}, http_request_duration_seconds (a histogram by method), http_requests_in_flight,
// and for each pool given to RegisterPool db_pool_{total,idle,acquired,max}_connections and
// db_pool_acquire_wait_seconds_total. Labels have no paths (ids would make every request a new series).
type Metrics struct {
	service  string
	mu       sync.Mutex
	requests map[string]int64   // "method status" -> count
	duration map[string]*series // method -> histogram
	inFlight atomic.Int64
	pools    map[string]*pgxpool.Pool
}

var (
	allMetrics   = map[string]*Metrics{}
	allMetricsMu sync.Mutex
)

func metricsFor(service string) *Metrics {
	allMetricsMu.Lock()
	defer allMetricsMu.Unlock()
	if m, ok := allMetrics[service]; ok {
		return m
	}
	m := &Metrics{service: service, requests: map[string]int64{}, duration: map[string]*series{},
		pools: map[string]*pgxpool.Pool{}}
	allMetrics[service] = m
	return m
}

// RegisterPool adds a pool's numbers to the service's /metrics (name: "main" for the service's database).
func RegisterPool(service, name string, pool *pgxpool.Pool) {
	m := metricsFor(service)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pools[name] = pool
}

// methodLabel: a method somebody made up is counted as OTHER, or every one of them would be a series of its own, kept for
// as long as the process runs.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodOptions:
		return method
	}
	return "OTHER"
}

func (m *Metrics) observe(method string, status int, took time.Duration) {
	method = methodLabel(method)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests[method+" "+strconv.Itoa(status)]++
	s := m.duration[method]
	if s == nil {
		s = &series{counts: make([]int64, len(buckets))}
		m.duration[method] = s
	}
	secs := took.Seconds()
	s.count++
	s.sum += secs
	for i, b := range buckets {
		if secs <= b {
			s.counts[i]++
			break
		}
	}
}

func esc(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func (m *Metrics) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	m.mu.Lock()
	defer m.mu.Unlock()
	svc := `service="` + esc(m.service) + `"`
	var b strings.Builder
	b.WriteString("# HELP http_requests_total Requests answered, by method and status.\n# TYPE http_requests_total counter\n")
	keys := make([]string, 0, len(m.requests))
	for k := range m.requests {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		method, status, _ := strings.Cut(k, " ")
		fmt.Fprintf(&b, "http_requests_total{%s,method=\"%s\",status=\"%s\"} %d\n", svc, esc(method), status, m.requests[k])
	}
	b.WriteString("# HELP http_request_duration_seconds How long requests took.\n# TYPE http_request_duration_seconds histogram\n")
	methods := make([]string, 0, len(m.duration))
	for k := range m.duration {
		methods = append(methods, k)
	}
	sort.Strings(methods)
	for _, method := range methods {
		s := m.duration[method]
		labels := fmt.Sprintf("%s,method=\"%s\"", svc, esc(method))
		var cum int64
		for i, le := range buckets {
			cum += s.counts[i]
			fmt.Fprintf(&b, "http_request_duration_seconds_bucket{%s,le=\"%s\"} %d\n", labels, strconv.FormatFloat(le, 'f', -1, 64), cum)
		}
		fmt.Fprintf(&b, "http_request_duration_seconds_bucket{%s,le=\"+Inf\"} %d\n", labels, s.count)
		fmt.Fprintf(&b, "http_request_duration_seconds_sum{%s} %s\n", labels, strconv.FormatFloat(s.sum, 'f', -1, 64))
		fmt.Fprintf(&b, "http_request_duration_seconds_count{%s} %d\n", labels, s.count)
	}
	fmt.Fprintf(&b, "# HELP http_requests_in_flight Requests being answered.\n# TYPE http_requests_in_flight gauge\nhttp_requests_in_flight{%s} %d\n",
		svc, m.inFlight.Load())
	names := make([]string, 0, len(m.pools))
	for k := range m.pools {
		names = append(names, k)
	}
	sort.Strings(names)
	if len(names) > 0 {
		b.WriteString("# HELP db_pool_connections Database pool connections.\n# TYPE db_pool_connections gauge\n")
	}
	for _, name := range names {
		st := m.pools[name].Stat()
		labels := fmt.Sprintf("%s,pool=\"%s\"", svc, esc(name))
		fmt.Fprintf(&b, "db_pool_connections{%s,state=\"total\"} %d\n", labels, st.TotalConns())
		fmt.Fprintf(&b, "db_pool_connections{%s,state=\"idle\"} %d\n", labels, st.IdleConns())
		fmt.Fprintf(&b, "db_pool_connections{%s,state=\"acquired\"} %d\n", labels, st.AcquiredConns())
		fmt.Fprintf(&b, "db_pool_connections{%s,state=\"max\"} %d\n", labels, st.MaxConns())
		fmt.Fprintf(&b, "db_pool_acquire_wait_seconds_total{%s} %s\n", labels,
			strconv.FormatFloat(st.AcquireDuration().Seconds(), 'f', -1, 64))
	}
	_, _ = w.Write([]byte(b.String()))
}
