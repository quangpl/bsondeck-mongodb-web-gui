package web

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/explorer"
)

const (
	perfSlowSecs   = 1
	perfMaxSlowOps = 50
)

type perfSlowOp struct {
	OpID        string `json:"opid"`
	Type        string `json:"type"`
	NS          string `json:"ns"`
	Client      string `json:"client"`
	Plan        string `json:"plan"`
	Command     string `json:"command"` // already truncated by explorer.CurrentOps
	SecsRunning int64  `json:"secsRunning"`
}

type perfSample struct {
	Metrics *explorer.Metrics `json:"metrics"`
	SlowOps []perfSlowOp      `json:"slowOps"`
	// SlowOpsError is set when the operations list failed but the metrics did not.
	SlowOpsError string `json:"slowOpsError,omitempty"`
}

func (s *Server) handlePerformance(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	s.render(w, r, http.StatusOK, "performance", View{
		Title:    "Performance",
		Subtitle: "Live activity on " + s.conn(r).Name + ", updated every 2 seconds.",
		Crumbs:   s.adminConnCrumbs(r, "Performance"),
	})
}

func (s *Server) handlePerformanceData(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	ex := s.exp(r)
	m, err := ex.Metrics(r.Context())
	if err != nil {
		if r.Context().Err() != nil {
			return // the browser gave up; nobody reads the answer
		}
		slog.Warn("serverStatus failed", "conn", s.conn(r).Name, "err", err)
		status, msg := perfMetricsError(err)
		writePerfJSON(w, status, map[string]string{"error": msg})
		return
	}
	out := perfSample{Metrics: m}
	if out.SlowOps, err = perfSlowOps(r.Context(), ex); err != nil {
		if r.Context().Err() != nil {
			return
		}
		slog.Warn("currentOp failed", "conn", s.conn(r).Name, "err", err)
		switch {
		case perfDenied(err):
			out.SlowOpsError = "The MongoDB user of this connection is not allowed to list running operations (the inprog privilege)."
		case mongo.IsTimeout(err):
			out.SlowOpsError = "Listing running operations timed out."
		default:
			out.SlowOpsError = "Could not list running operations. Check the server logs."
		}
	}
	writePerfJSON(w, http.StatusOK, out)
}

// perfSlowOps returns the operations running for perfSlowSecs or longer, slowest first.
func perfSlowOps(ctx context.Context, ex *explorer.Explorer) ([]perfSlowOp, error) {
	out := []perfSlowOp{} // encodes as [] rather than null
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ops, err := ex.CurrentOps(ctx, false)
	if err != nil {
		return out, err
	}
	for _, op := range ops {
		if op.SecsRunning < perfSlowSecs || len(out) == perfMaxSlowOps {
			break // sorted by running time, descending
		}
		if perfBackgroundOp(op) {
			continue
		}
		out = append(out, perfSlowOp{
			OpID: op.OpID, Type: op.Type, NS: op.NS, Client: op.Client, Plan: op.Plan,
			Command: op.Command, SecsRunning: op.SecsRunning,
		})
	}
	return out, nil
}

// perfBackgroundOp reports server housekeeping that waits by design and would
// otherwise always look slow: driver heartbeats and replication oplog tailing.
func perfBackgroundOp(op explorer.Op) bool {
	for _, p := range []string{`{"hello":`, `{"isMaster":`, `{"ismaster":`} {
		if strings.HasPrefix(op.Command, p) {
			return true
		}
	}
	return op.NS == "local.oplog.rs" && strings.HasPrefix(op.Command, `{"getMore":`)
}

// perfDenied reports MongoDB's Unauthorized error.
func perfDenied(err error) bool {
	var se mongo.ServerError
	return errors.As(err, &se) && se.HasErrorCode(13)
}

// perfMetricsError maps a serverStatus failure to a status and a message that
// never contains connection details.
func perfMetricsError(err error) (int, string) {
	var ie *explorer.InputError
	switch {
	case perfDenied(err):
		return http.StatusForbidden, "The MongoDB user of this connection is not allowed to run serverStatus, so there are no live metrics. Grant it the clusterMonitor role to use this page."
	case errors.As(err, &ie): // server-side command errors and timeouts
		return http.StatusBadGateway, "serverStatus failed: " + ie.Msg
	}
	return http.StatusBadGateway, "Could not read metrics from MongoDB. Check the server logs."
}

func writePerfJSON(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
