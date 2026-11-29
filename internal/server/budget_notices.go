package server

import (
	"encoding/json"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const budgetNoticesPath = "/_simulator/v1/budgets/notifications"

func budgetNotices(engine *catalog.Engine) http.Handler {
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
		if len(q) != 1 || len(q["budget"]) != 1 {
			http.Error(w, "Supply one budget name.", http.StatusBadRequest)
			return
		}
		items, err := engine.BudgetNotices(r.Context(), actor.ExerciseIdentity, q.Get("budget"))
		if err != nil {
			code := http.StatusInternalServerError
			switch core.Code(err) {
			case "InvalidParameterException":
				code = 400
			case "AccessDeniedException":
				code = 403
			case "NotFoundException":
				code = 404
			}
			http.Error(w, http.StatusText(code), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"notifications": items})
	})
}
