package server

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/apigateway"
	gcpappengine "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/appengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/cloudrun"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/container"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// gcpContainers are the services of the configured project that run containers
// whose program is Python, in the interpreter that they share with the others,
// and the gateways in front of them.
type gcpContainers struct {
	run     *cloudrun.Engine
	gateway *apigateway.Engine
}

func gcpSubject(ctx context.Context) (string, bool) {
	actor, ok := provider.ActorFromContext(ctx)
	return actor.ExerciseIdentity, ok
}

func newGCPContainers(db *sql.DB, cfg CloudStorageConfig, python func(context.Context) (*pythonruntime.Runtime, error)) (*gcpContainers, error) {
	runner := func(ctx context.Context) (container.Runner, error) { return python(ctx) }
	run, err := cloudrun.New(db, cloudrun.Config{Project: cfg.GCPProject, ProjectNumber: cfg.GCPProjectNumber, Owner: cfg.GCPOwner, Environment: cfg.Environment, Locations: gcpRegions(), Subject: gcpSubject, Python: runner})
	if err != nil {
		return nil, err
	}
	return &gcpContainers{run: run}, nil
}

// addGateway adds API Gateway, which relays to Cloud Run and to App Engine.
func (c *gcpContainers) addGateway(db *sql.DB, cfg CloudStorageConfig, apps *gcpappengine.Engine) (err error) {
	backend := func(host string) (http.Handler, string) {
		if c.run.Hosts(host) {
			return c.run, cloudrun.ServePrefix + host
		}
		name, ours := strings.CutSuffix(host, ".appspot.com")
		if name, _, _ = strings.Cut(name, "."); ours && (name == cfg.GCPProject || strings.HasSuffix(name, "-dot-"+cfg.GCPProject)) {
			return apps, "/appspot/" + host
		}
		return nil, ""
	}
	c.gateway, err = apigateway.New(db, apigateway.Config{Project: cfg.GCPProject, ProjectNumber: cfg.GCPProjectNumber, Owner: cfg.GCPOwner, Regions: gcpRegions(), Subject: gcpSubject, Backend: backend})
	return err
}

// handler returns the service of a path, nil when it is not one of them.
func (c *gcpContainers) handler(path string) http.Handler {
	switch {
	case strings.HasPrefix(path, cloudrun.Prefix), strings.HasPrefix(path, cloudrun.ServePrefix):
		return c.run
	case strings.HasPrefix(path, apigateway.Prefix), strings.HasPrefix(path, apigateway.ServePrefix):
		return c.gateway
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
	capabilities["gcpAPIGateway"] = map[string]any{"console": false, "project": cfg.GCPProject, "locations": gcpRegions(),
		"endpoint": provider + strings.TrimSuffix(apigateway.Prefix, "/"), "gateways": provider + apigateway.ServePrefix, "reference": "/_simulator/docs/gcp-api-gateway.html", "methods": c.gateway.Methods()}
}
