package server

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	gcpappengine "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/appengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/cloudtasks"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/pubsub"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// gcpMessaging are the services of the configured project that hand messages
// on: Pub/Sub to its subscribers, Cloud Tasks to the App Engine application.
type gcpMessaging struct {
	pubsub *pubsub.Engine
	tasks  *cloudtasks.Engine
}

func newGCPMessaging(db *sql.DB, cfg CloudStorageConfig, app *gcpappengine.Engine) (*gcpMessaging, error) {
	subject := func(ctx context.Context) (string, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return actor.ExerciseIdentity, ok
	}
	topics, err := pubsub.New(db, pubsub.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Subject: subject, Stop: cfg.Stop})
	if err != nil {
		return nil, err
	}
	tasks, err := cloudtasks.New(db, cloudtasks.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Locations: gcpRegions(), Subject: subject, Route: app.Route, Send: app.Send})
	if err != nil {
		return nil, err
	}
	return &gcpMessaging{pubsub: topics, tasks: tasks}, nil
}

// handler returns the service of a path, nil when it is not one of them.
func (m *gcpMessaging) handler(path string) http.Handler {
	switch {
	case strings.HasPrefix(path, pubsub.Prefix):
		return m.pubsub
	case strings.HasPrefix(path, cloudtasks.Prefix):
		return m.tasks
	}
	return nil
}

// run sends tasks until ctx ends.
func (m *gcpMessaging) run(ctx context.Context) { m.tasks.Run(ctx) }

func addGCPMessagingCapabilities(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig, m *gcpMessaging) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpPubSub"] = map[string]any{"project": cfg.GCPProject,
		"endpoint": "/_simulator/providers/gcp" + strings.TrimSuffix(pubsub.Prefix, "/"), "reference": "/_simulator/docs/gcp-pubsub.html", "methods": m.pubsub.Methods()}
	capabilities["gcpCloudTasks"] = map[string]any{"project": cfg.GCPProject, "locations": gcpRegions(),
		"endpoint": "/_simulator/providers/gcp" + strings.TrimSuffix(cloudtasks.Prefix, "/"), "reference": "/_simulator/docs/gcp-cloud-tasks.html", "methods": m.tasks.Methods()}
}
