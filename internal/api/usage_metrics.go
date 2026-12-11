package api

import (
	"fmt"
	"net/http"
	"time"
)

// handleMetrics serves the admin-only Prometheus endpoint (api.md §1, §3).
// It aggregates platform state; it never carries a Sandbox id, Node id, owner
// or any other high-cardinality label.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request, _ *principal) {
	nodes, err := s.q.ListAllNodes(r.Context())
	if err != nil {
		s.internal(w, "metrics nodes", err)
		return
	}
	queued, err := s.q.CountQueuedAdmissions(r.Context())
	if err != nil {
		s.internal(w, "metrics queue", err)
		return
	}
	counts := map[string]int{}
	for _, node := range nodes {
		status, _ := deriveNodeStatus(node, time.Now())
		counts[status]++
	}
	fresh, stale := s.usage.counts(time.Now())

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprint(w, "# HELP orrery_nodes Nodes by derived platform status.\n# TYPE orrery_nodes gauge\n")
	for _, status := range []string{"ready", "paused", "outdated", "unavailable", "lost"} {
		fmt.Fprintf(w, "orrery_nodes{status=%q} %d\n", status, counts[status])
	}
	fmt.Fprint(w, "# HELP orrery_sandboxes_queued Sandboxes waiting in the admission queue.\n# TYPE orrery_sandboxes_queued gauge\n")
	fmt.Fprintf(w, "orrery_sandboxes_queued %d\n", queued)
	fmt.Fprint(w, "# HELP orrery_usage_samples Latest runtime samples by freshness.\n# TYPE orrery_usage_samples gauge\n")
	fmt.Fprintf(w, "orrery_usage_samples{status=\"fresh\"} %d\n", fresh)
	fmt.Fprintf(w, "orrery_usage_samples{status=\"stale\"} %d\n", stale)
}
