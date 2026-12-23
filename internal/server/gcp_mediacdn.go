package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	gcpcatalog "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/mediacdn"
	gcpstorage "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// newGCPMediaCDN serves Media CDN for the configured project and owner. Its
// origins read the Cloud Storage buckets of the project, and its operations
// are those of the Network Services API, which the catalog serves.
func newGCPMediaCDN(db *sql.DB, cfg CloudStorageConfig) (*mediacdn.Engine, error) {
	limit := gcpstorage.DefaultLimits().ObjectBytes
	return mediacdn.New(db, mediacdn.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		},
		Object: func(ctx context.Context, bucket, name string) (mediacdn.Object, error) {
			o, err := gcpstorage.ServeProjectObject(ctx, db, cfg.Environment, cfg.GCPProject, bucket, name, limit)
			if errors.Is(err, gcpstorage.ErrObjectNotFound) {
				err = mediacdn.ErrNoObject
			}
			return mediacdn.Object{Data: o.Data, ContentType: o.ContentType, ETag: `"` + o.ETag + `"`, Updated: o.Updated}, err
		},
		Record: func(tx *sql.Tx, name, location string, operation map[string]any) error {
			return gcpcatalog.RecordOperation(tx, "networkservices", name, location, operation)
		}})
}

func addGCPMediaCDNCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpMediaCDN"] = map[string]any{
		"console": true, "project": cfg.GCPProject, "endpoint": "/_simulator/providers/gcp/networkservices/v1",
		"delivery": mediacdn.DataPlanePrefix + "{service}/{host}/{path}", "reference": "/_simulator/docs/gcp-media-cdn.html", "methods": mediacdn.Methods(),
	}
}
