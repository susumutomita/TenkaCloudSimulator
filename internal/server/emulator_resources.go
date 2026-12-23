package server

import (
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// addEmulatorResourcesCapability tells the operator's console which services
// it must list from the AWS Emulator. Access serves those lists.
func addEmulatorResourcesCapability(w http.ResponseWriter, r *http.Request, capabilities map[string]any, routes *aws.ServiceRoutes) {
	actor, trusted := provider.ActorFromContext(r.Context())
	if !trusted || w.Header().Get("X-Simulator-Authentication") != "required" || consoleScopeFromRequest(r) != nil || !hostsTheSimulator(actor) {
		return
	}
	if services := routes.EmulatorResources(); len(services) != 0 {
		capabilities["emulatorResources"] = services
	}
}

// hostsTheSimulator excludes a participant, and an operator who tries out an
// exercise identity.
func hostsTheSimulator(actor provider.Actor) bool {
	return actor.CredentialRole == provider.CredentialOperator && actor.ExerciseIdentity == actor.CredentialIdentity
}
