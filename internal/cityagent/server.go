package cityagent

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Handler serves the three routes of the city Pod.
//
//	/healthz  liveness: 200 unless a live gc has stopped answering. It never
//	          looks at the store, and it stays 200 while the city is seeded.
//	/readyz   readiness: 200 if and only if the supervisor's route for the city
//	          answers 200 (it answers 404 until the city is open).
//	/state    the document the operator reads.
func (a *Agent) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if ok, why := a.Healthy(); !ok {
			http.Error(w, why, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		open, err := a.gc.CityOpen(ctx, a.cfg.CityName)
		if err != nil || !open {
			http.Error(w, "the city is not open", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.State())
	})
	return mux
}
