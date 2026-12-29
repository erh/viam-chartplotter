package render

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/x/mongo/driver/topology"
)

// errChartDBDown is what chart requests answer while the chart database can't
// be reached.
var errChartDBDown = errors.New("the chart database (MongoDB) is down or unreachable")

// dbPingTimeout is how long the database gets to show it is there, and
// dbHealthTTL how long that answer is reused. Without the check every query a
// request makes waits out its own 10-30 s timeout, and a route makes many.
const (
	dbPingTimeout = 3 * time.Second
	dbHealthTTL   = 5 * time.Second
)

// dbHealth remembers whether the chart database answered its last ping.
type dbHealth struct {
	mu      sync.Mutex
	checked time.Time
	err     error
}

// check returns errChartDBDown when ping finds no server. Concurrent callers
// share one ping.
func (d *dbHealth) check(ping func(context.Context) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Since(d.checked) < dbHealthTTL {
		return d.err
	}
	// Not the request's context: the answer is shared, so one client hanging up
	// must not decide it.
	ctx, cancel := context.WithTimeout(context.Background(), dbPingTimeout)
	defer cancel()
	d.err = nil
	// Only "no server to talk to" counts. A server that is merely slow to
	// answer may still serve the query.
	var noServer topology.ServerSelectionError
	if errors.As(ping(ctx), &noServer) {
		d.err = errChartDBDown
	}
	d.checked = time.Now()
	return d.err
}

// chartDBError reports errChartDBDown when the attached chart database is
// unreachable, and nil when it is fine or there is none attached.
func (r *ENCRenderer) chartDBError() error {
	if r.noaaColl == nil {
		return nil
	}
	client := r.noaaColl.Database().Client()
	return r.dbHealth.check(func(ctx context.Context) error { return client.Ping(ctx, nil) })
}

// chartDBDown answers 503 and returns true when the chart database is down.
func (h *ENCHandlers) chartDBDown(w http.ResponseWriter) bool {
	err := h.renderer.chartDBError()
	if err == nil {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	return true
}

// needsDB wraps a handler that can't answer anything without the database. The
// tile handlers check for themselves, after looking in the tile cache.
func (h *ENCHandlers) needsDB(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.chartDBDown(w) {
			return
		}
		fn(w, r)
	}
}
