package server

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/cloudrun"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/container"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// gcpContainers are the services of the configured project that run containers
// whose program is Python, in the interpreter that they share with the others.
type gcpContainers struct {
	run *cloudrun.Engine
}

func newGCPContainers(db *sql.DB, cfg CloudStorageConfig, python func(context.Context) (*pythonruntime.Runtime, error)) (*gcpContainers, error) {
	subject := func(ctx context.Context) (string, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return actor.ExerciseIdentity, ok
	}
	runner := func(ctx context.Context) (container.Runner, error) { return python(ctx) }
	run, err := cloudrun.New(db, cloudrun.Config{Project: cfg.GCPProject, ProjectNumber: cfg.GCPProjectNumber, Owner: cfg.GCPOwner, Environment: cfg.Environment, Locations: gcpRegions(), Subject: subject, Python: runner})
	if err != nil {
		return nil, err
	}
	return &gcpContainers{run: run}, nil
}

// handler returns the service of a path, nil when it is not one of them.
func (c *gcpContainers) handler(path string) http.Handler {
	if strings.HasPrefix(path, cloudrun.Prefix) || strings.HasPrefix(path, cloudrun.ServePrefix) {
		return c.run
	}
	return nil
}

// work runs jobs until ctx ends.
func (c *gcpContainers) work(ctx context.Context) { c.run.Run(ctx) }

func addGCPContainersCapabilities(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig, c *gcpContainers) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	const provider = "/_simulator/providers/gcp"
	capabilities["gcpCloudRun"] = map[string]any{"console": false, "project": cfg.GCPProject, "locations": gcpRegions(),
		"endpoint": provider + strings.TrimSuffix(cloudrun.Prefix, "/"), "services": provider + cloudrun.ServePrefix, "reference": "/_simulator/docs/gcp-cloud-run.html", "methods": c.run.Methods()}
}
