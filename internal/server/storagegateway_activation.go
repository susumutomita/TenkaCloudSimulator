package server

import (
	"net/http"
	"net/url"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const storageGatewayActivationPath = "/_simulator/v1/storagegateway/activation"

// storageGatewayActivation is the local gateway appliance's activation
// endpoint. A gateway VM answers an HTTP GET with a redirect whose
// activationKey query parameter is the key for ActivateGateway; this
// endpoint does the same for the simulator's appliance. It is not an AWS API.
func storageGatewayActivation(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Use GET.", http.StatusMethodNotAllowed)
			return
		}
		if _, ok := provider.ActorFromContext(r.Context()); !ok {
			http.Error(w, "An authenticated local identity is required.", http.StatusForbidden)
			return
		}
		q := r.URL.Query()
		if len(q) != 1 || len(q["activationRegion"]) != 1 {
			http.Error(w, "Supply one activationRegion.", http.StatusBadRequest)
			return
		}
		region := q.Get("activationRegion")
		key, err := engine.IssueStorageGatewayActivationKey(r.Context(), region)
		if err != nil {
			code := http.StatusInternalServerError
			if core.Code(err) == "InvalidGatewayRequestException" {
				code = http.StatusBadRequest
			}
			http.Error(w, http.StatusText(code), code)
			return
		}
		target := "/_simulator/console/?" + url.Values{"activationKey": {key}, "activationRegion": {region}}.Encode() + "#/storagegateway"
		http.Redirect(w, r, target, http.StatusFound)
	})
}
