package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const decisionPrefix = "/_simulator/v1/connect-decisions/"

var (
	decisionPath    = regexp.MustCompile(`^([a-z0-9-]{1,64})/instances(?:/([a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12})/insights(?:/([a-zA-Z0-9_-]{1,64}))?)?$`)
	decisionVersion = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

func decisionRequest(r *http.Request) (catalog.DecisionRequest, int) {
	var in catalog.DecisionRequest
	suffix, ok := strings.CutPrefix(r.URL.Path, decisionPrefix)
	parts := decisionPath.FindStringSubmatch(suffix)
	if !ok || parts == nil || r.URL.Path != r.URL.EscapedPath() || r.URL.RawQuery != "" || r.URL.ForceQuery {
		return in, 404
	}
	in.Region, in.InstanceID, in.SKU = parts[1], parts[2], parts[3]
	switch {
	case r.Method == "GET" && in.SKU == "":
		in.Operation = "ListInstances"
		if in.InstanceID != "" {
			in.Operation = "ListInsights"
		}
		if !localTextFields(r, 0, nil) {
			return in, 400
		}
	case r.Method == "POST" && in.SKU != "":
		in.Operation = "UpdateInsight"
		if !localTextFields(r, 1024, map[string]*string{"action": &in.Action, "revision": &in.Revision}) || !decisionVersion.MatchString(in.Revision) {
			return in, 400
		}
	default:
		return in, 404
	}
	return in, 200
}

func connectDecisionsAPI(engine *catalog.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		fail := func(status int, message string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
		}
		if !localActorRequest(r) || !catalog.DecisionOperator(r.Context()) {
			fail(403, catalog.ErrDecisionDenied.Error())
			return
		}
		in, status := decisionRequest(r)
		if status != 200 {
			fail(status, catalog.ErrDecisionInvalid.Error())
			return
		}
		result, err := engine.ConnectDecisions(r.Context(), in)
		switch err {
		case nil:
			_ = json.NewEncoder(w).Encode(result)
		case catalog.ErrDecisionMissing:
			fail(404, err.Error())
		case catalog.ErrDecisionDenied:
			fail(403, err.Error())
		case catalog.ErrDecisionInvalid:
			fail(400, err.Error())
		case catalog.ErrDecisionConflict, catalog.ErrDecisionFixture:
			fail(409, err.Error())
		default:
			fail(500, "Could not read or record the inventory decision.")
		}
	}
}
