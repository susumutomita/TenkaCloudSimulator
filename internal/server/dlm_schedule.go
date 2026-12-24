package server

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const dlmSchedulePath = "/_simulator/v1/dlm/schedules"

// dlmSchedules serves the simulator's own read of when each schedule of a
// Data Lifecycle Manager policy is next due and how its last runs ended. It is
// not an AWS API member.
func dlmSchedules(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Use GET.", http.StatusMethodNotAllowed)
			return
		}
		actor, ok := provider.ActorFromContext(r.Context())
		if !ok {
			http.Error(w, "An authenticated local identity is required.", http.StatusForbidden)
			return
		}
		q := r.URL.Query()
		count := 5
		for key, values := range q {
			if len(values) != 1 || key != "region" && key != "policy" && key != "count" {
				http.Error(w, "Supply one region and one policy, and optionally one count.", http.StatusBadRequest)
				return
			}
		}
		if len(q["region"]) == 0 || len(q["policy"]) == 0 {
			http.Error(w, "Supply one region and one policy, and optionally one count.", http.StatusBadRequest)
			return
		}
		if len(q["count"]) == 1 {
			n, err := strconv.Atoi(q.Get("count"))
			if err != nil {
				http.Error(w, "Supply a count of 1 to 24.", http.StatusBadRequest)
				return
			}
			count = n
		}
		view, err := engine.DLMScheduleEvaluation(r.Context(), actor.ExerciseIdentity, q.Get("region"), q.Get("policy"), count)
		if err != nil {
			code := http.StatusInternalServerError
			switch core.Code(err) {
			case "InvalidRequestException":
				code = 400
			case "AccessDeniedException":
				code = 403
			case "ResourceNotFoundException":
				code = 404
			}
			http.Error(w, http.StatusText(code), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(view)
	})
}
