package platform

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Check is one thing /readyz needs (the database, Redis, ...): nil when it answers.
type Check struct {
	Name string
	Fn   func(ctx context.Context) error
}

// PingDB checks the pool answers.
func PingDB(pool *pgxpool.Pool) Check {
	return Check{Name: "database", Fn: pool.Ping}
}

// Ready is GET /readyz: 200 {"status":"ok","service"} when every check answers within 2 seconds, else 503 with
// {"status":"down","service","problems":["database: ..."]}; 503 "draining" while the process shuts down.
func Ready(service string, checks ...Check) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if Draining() {
			WriteJSON(w, http.StatusServiceUnavailable, Status{Status: "draining", Service: service})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		var problems []string
		for _, c := range checks {
			if err := c.Fn(ctx); err != nil {
				problems = append(problems, c.Name+": "+err.Error())
			}
		}
		if len(problems) > 0 {
			WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "down", "service": service, "problems": problems})
			return
		}
		WriteJSON(w, http.StatusOK, HealthStatus(service))
	}
}
