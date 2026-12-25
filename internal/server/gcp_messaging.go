package server

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/pubsub"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// gcpMessaging are the services of the configured project that hand messages on.
type gcpMessaging struct {
	pubsub *pubsub.Engine
}

func newGCPMessaging(db *sql.DB, cfg CloudStorageConfig) (*gcpMessaging, error) {
	subject := func(ctx context.Context) (string, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return actor.ExerciseIdentity, ok
	}
	topics, err := pubsub.New(db, pubsub.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Subject: subject, Stop: cfg.Stop})
	if err != nil {
		return nil, err
	}
	return &gcpMessaging{pubsub: topics}, nil
}

// handler returns the service of a path, nil when it is not one of them.
func (m *gcpMessaging) handler(path string) http.Handler {
	if strings.HasPrefix(path, pubsub.Prefix) {
		return m.pubsub
	}
	return nil
}

func addGCPMessagingCapabilities(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig, m *gcpMessaging) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpPubSub"] = map[string]any{
		"project":  cfg.GCPProject,
		"endpoint": "/_simulator/providers/gcp/pubsub/v1", "reference": "/_simulator/docs/gcp-pubsub.html", "methods": m.pubsub.Methods(),
	}
}
