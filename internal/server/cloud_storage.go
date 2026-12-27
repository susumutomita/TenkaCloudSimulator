package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	azureblob "github.com/susumutomita/TenkaCloudSimulator/internal/azure/blob"
	azurequeue "github.com/susumutomita/TenkaCloudSimulator/internal/azure/queue"
	gcpappengine "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/appengine"
	gcpbatch "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/batch"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/bigtable"
	gcpcatalog "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog"
	gcpdataflow "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/dataflow"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/datastudio"
	gcpdns "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/dns"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/earthengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/errorreporting"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/firebasestorage"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/licensemanager"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/mediacdn"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/profiler"
	gcpstorage "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/telcoautomation"
	gcptrace "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/trace"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/universalledger"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// CloudStorageConfig binds local provider scopes and their exercise owners.
// These are host settings, never caller-selected request headers or cloud IAM.
// Changing a persisted owner or scope is not a supported ownership migration.
type CloudStorageConfig struct {
	Environment           string
	GCPProject            string
	GCPProjectNumber      string
	EnableLicenseManager  bool
	EnableTelcoAutomation bool
	LicenseProducts       []string
	EnableFirebaseStorage bool
	DataStudioAssets      *datastudio.AssetsFile // synthetic assets of the operator; nil without a file
	UniversalLedgerKey    []byte                 // public key of the first platform operator; needed only once
	GCPOwner              string
	AzureAccount          string
	AzureOwner            string
	Stop                  context.Context // is done when the process begins to stop; nil never is
}

func DefaultCloudStorageConfig() CloudStorageConfig {
	return CloudStorageConfig{Environment: "local", GCPProject: "tenkacloud-local", GCPProjectNumber: "100000000001", GCPOwner: "simulator-admin", AzureAccount: "tenkacloudlocal", AzureOwner: "simulator-admin"}
}

// gcpLocations are the Google Cloud locations the catalog accepts.
var gcpLocations = []string{"global", "us-central1", "us-east1", "us-west1", "europe-west1", "asia-northeast1"}

func registerCloudStorage(db *sql.DB, registry *provider.Registry, cfg CloudStorageConfig, batch *gcpbatch.Engine, dataflow *gcpdataflow.Engine, dataStudio *datastudio.Handler, universalLedger *universalledger.Handler, flow *gcpFlow) (*gcpcatalog.Engine, *gcpappengine.Engine, *licensemanager.Engine, *firebasestorage.Handler, *gcpMessaging, error) {
	gcp, err := gcpstorage.NewProjectHandler(db, gcpstorage.FactoryConfig{
		Environment: cfg.Environment,
		Projects:    []gcpstorage.ProjectBinding{{Project: gcpstorage.Project{ID: cfg.GCPProject, Number: cfg.GCPProjectNumber}, OwnerSubject: cfg.GCPOwner}},
		ExtractSubject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		},
	})
	if err == nil {
		err = flow.events.Watch()
	}
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	// The GCP catalog shares the provider route and the configured project
	// owner; it claims only its registered API names.
	catalog, err := gcpcatalog.New(db, gcpcatalog.Config{Project: cfg.GCPProject, ProjectNumber: cfg.GCPProjectNumber, Owner: cfg.GCPOwner, Locations: gcpLocations,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}}, gcpcatalog.APIs())
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	// DNS uses the same host-configured project and trusted exercise actor.
	dns, err := gcpdns.New(db, gcpdns.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	tables, err := newGCPBigtable(db, cfg)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	trace, err := gcptrace.New(db, gcptrace.Config{
		Project: cfg.GCPProject, Owner: cfg.GCPOwner,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		},
	})
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	profiles, err := profiler.New(db, profiler.Config{
		Project: cfg.GCPProject, Owner: cfg.GCPOwner,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		},
	})
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	cloudSQL, err := newGCPCloudSQL(db, cfg)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	bigQuery, err := newGCPBigQuery(db, cfg)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	earthEngine, err := newGCPEarthEngine(db, cfg)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	mediaCDN, err := newGCPMediaCDN(db, cfg)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	security, err := newGCPSecurity(db, cfg)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	errorReports, err := errorreporting.New(db, errorreporting.Config{
		Project: cfg.GCPProject, Owner: cfg.GCPOwner,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		},
	})
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	// App Engine shares the configured project and owner. Deployments copy
	// Python sources from Cloud Storage objects of that project.
	appEngine, err := gcpappengine.New(db, gcpappengine.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		},
		Source: func(ctx context.Context, bucket, object string, limit int64) ([]byte, error) {
			data, err := gcpstorage.ReadProjectObject(ctx, db, cfg.Environment, cfg.GCPProject, bucket, object, limit)
			switch {
			case errors.Is(err, gcpstorage.ErrObjectNotFound):
				return nil, gcpappengine.ErrSourceNotFound
			case errors.Is(err, gcpstorage.ErrObjectTooLarge):
				return nil, gcpappengine.ErrSourceTooLarge
			}
			return data, err
		}})
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	licenses, err := licensemanager.New(db, licensemanager.Config{Project: cfg.GCPProject, Number: cfg.GCPProjectNumber, Owner: cfg.GCPOwner, Enable: cfg.EnableLicenseManager, Products: cfg.LicenseProducts, Subject: func(ctx context.Context) (string, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return actor.ExerciseIdentity, ok
	}})
	if err != nil {
		_ = appEngine.Close()
		return nil, nil, nil, nil, nil, err
	}
	licenseHandler := &licensemanager.Handler{Engine: licenses}
	telco, err := telcoautomation.New(db, telcoautomation.Config{Project: cfg.GCPProject, Number: cfg.GCPProjectNumber, Owner: cfg.GCPOwner, Enable: cfg.EnableTelcoAutomation, Subject: func(ctx context.Context) (string, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return actor.ExerciseIdentity, ok
	}})
	if err != nil {
		_ = appEngine.Close()
		return nil, nil, nil, nil, nil, err
	}
	// Firebase links hang on the bucket rows of the Cloud Storage provider above.
	firebase, err := firebasestorage.New(db, firebasestorage.Config{Environment: cfg.Environment, Project: cfg.GCPProject, Number: cfg.GCPProjectNumber, Owner: cfg.GCPOwner, Enable: cfg.EnableFirebaseStorage, Subject: func(ctx context.Context) (string, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return actor.ExerciseIdentity, ok
	}})
	if err != nil {
		_ = appEngine.Close()
		return nil, nil, nil, nil, nil, err
	}
	messaging, err := newGCPMessaging(db, cfg, appEngine)
	if err != nil {
		_ = appEngine.Close()
		return nil, nil, nil, nil, nil, err
	}
	storage := gcp
	gcp = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if service := messaging.handler(r.URL.EscapedPath()); service != nil {
			service.ServeHTTP(w, r)
			return
		}
		switch {
		case flow.handler(r.URL.EscapedPath()) != nil:
			flow.handler(r.URL.EscapedPath()).ServeHTTP(w, r)
		// Match literal v1 route syntax only, preserving the escaped tail for
		// the leaf to validate. Lookalike names/versions retain existing routing.
		case strings.HasPrefix(r.URL.EscapedPath(), "/licensemanager/"):
			licenseHandler.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.EscapedPath(), "/telcoautomation/"):
			telco.ServeHTTP(w, r)
		case firebasestorage.Owns(r):
			firebase.ServeHTTP(w, r)
		case r.URL.EscapedPath() == "/dns/v1" || strings.HasPrefix(r.URL.EscapedPath(), "/dns/v1/"):
			dns.ServeHTTP(w, r)
		case r.URL.EscapedPath() == "/cloudtrace" || strings.HasPrefix(r.URL.EscapedPath(), "/cloudtrace/"):
			trace.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.EscapedPath(), "/cloudprofiler/"):
			profiles.ServeHTTP(w, r)
		// The batch path of Cloud Storage lies inside the prefix of the Batch API.
		case r.URL.EscapedPath() == "/batch/storage/v1":
			storage.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.EscapedPath(), "/batch/"):
			batch.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.EscapedPath(), "/dataflow/"):
			dataflow.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.EscapedPath(), "/datastudio/"):
			dataStudio.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.EscapedPath(), "/universalledger/"):
			universalLedger.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.EscapedPath(), "/sqladmin/"):
			cloudSQL.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.EscapedPath(), "/bigquery/"):
			bigQuery.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.EscapedPath(), earthengine.Prefix):
			earthEngine.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.EscapedPath(), bigtable.AdminPrefix) || strings.HasPrefix(r.URL.EscapedPath(), bigtable.DataPrefix):
			tables.ServeHTTP(w, r)
		case mediacdn.Owns(r):
			mediaCDN.ServeHTTP(w, r)
		case security.handler(r) != nil:
			security.handler(r).ServeHTTP(w, r)
		case appEngine.Owns(r):
			appEngine.ServeHTTP(w, r)
		case errorreporting.Owns(r):
			errorReports.ServeHTTP(w, r)
		case catalog.Owns(r):
			catalog.ServeHTTP(w, r)
		default:
			storage.ServeHTTP(w, r)
		}
	})
	azure, err := azureblob.NewOwnedHandler(db, azureblob.Config{Account: cfg.AzureAccount, Owner: cfg.AzureOwner, Environment: cfg.Environment, Others: true}, func(ctx context.Context) (azureblob.AuthenticatedActor, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return azureblob.AuthenticatedActor{ExerciseIdentity: actor.ExerciseIdentity}, ok
	})
	if err != nil {
		_ = appEngine.Close()
		return nil, nil, nil, nil, nil, err
	}
	queue, err := azurequeue.NewOwnedHandler(db, azurequeue.Config{Account: cfg.AzureAccount, Owner: cfg.AzureOwner, Environment: cfg.Environment, Others: azureAccounts(cfg).Exists}, func(ctx context.Context) (azurequeue.AuthenticatedActor, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return azurequeue.AuthenticatedActor{ExerciseIdentity: actor.ExerciseIdentity}, ok
	})
	if err != nil {
		_ = appEngine.Close()
		return nil, nil, nil, nil, nil, err
	}

	for _, entry := range []struct {
		name    string
		handler http.Handler
	}{{"gcp", gcp}, {"azure", azure}, {"azure-queue", queue}} {
		if err = registry.Register(entry.name, entry.handler); err != nil {
			_ = appEngine.Close()
			return nil, nil, nil, nil, nil, err
		}
	}
	return catalog, appEngine, licenses, firebase, messaging, nil
}

// addFirebaseStorageCapability shows the registered project to its owner. As
// with the other Google services, this grants no authority.
func addFirebaseStorageCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig, firebase *firebasestorage.Handler) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil || !firebase.Enabled() {
		return
	}
	capabilities["gcpFirebaseStorage"] = map[string]any{
		"console": true, "project": cfg.GCPProject, "projectNumber": cfg.GCPProjectNumber,
		"endpoint": "/_simulator/providers/gcp/firebasestorage/v1beta", "methods": firebasestorage.Methods,
		"reference": "/_simulator/docs/gcp-firebase-storage.html",
	}
}

// gcpAppEngineCapabilities advertises the native App Engine subset.
func gcpAppEngineCapabilities(engine *gcpappengine.Engine, cfg CloudStorageConfig) map[string]any {
	locations := []map[string]any{}
	for _, l := range gcpappengine.Locations {
		locations = append(locations, map[string]any{"locationId": l.ID, "regionId": l.RegionID, "region": l.Region, "displayName": l.Display})
	}
	return map[string]any{"service": "App Engine", "api": "appengine.v1", "project": cfg.GCPProject, "endpoint": "/_simulator/providers/gcp/appengine/",
		"methods": engine.Methods(), "officialMethods": engine.OfficialMethods(), "dataPlane": gcpappengine.DataPlanePrefix + "{hostname}/",
		"runtimes": []string{"python312"}, "environments": []string{"standard"}, "locations": locations, "requestTimeoutSeconds": int(engine.RequestTimeout().Seconds()),
		"requestBodyBytes": 64 << 10, "deploymentSources": "deployment.zip or deployment.files of Cloud Storage objects in the configured project",
		"reference": "/_simulator/docs/gcp-appengine.html", "bounds": gcpappengine.Bounds,
		"authorization": "Admin API: local configured project owner only; not Google IAM. Data plane: any authenticated local session, then the App Engine firewall"}
}

// gcpCatalogDescriptorsPath serves the full descriptors of every reviewed
// Google API, apart from the bounded capability document.
const gcpCatalogDescriptorsPath = "/_simulator/v1/catalog/gcp"

// gcpCatalogDescriptors serves the full Google API catalog descriptors that
// first-party clients use to build native requests.
func gcpCatalogDescriptors(engine *gcpcatalog.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"apis": engine.Describe()})
	}
}

// gcpCatalogCapabilities advertises the reviewed Google APIs. Every other
// official method of these APIs returns UNIMPLEMENTED. The capability
// document carries compact summaries; full descriptors (methods,
// collections, fields) are served by gcpCatalogDescriptorsPath so the
// capability document stays bounded as APIs are added.
func gcpCatalogCapabilities(engine *gcpcatalog.Engine, cfg CloudStorageConfig) map[string]any {
	summaries := []map[string]any{}
	for _, d := range engine.Describe() {
		summaries = append(summaries, map[string]any{"name": d.Name, "version": d.Version, "title": d.Title, "issues": d.Issues,
			"methods": len(d.Methods), "officialMethods": d.Official, "endpoint": d.Endpoint, "reference": "/_simulator/docs/gcp-catalog/" + d.Name + "." + d.Version + ".json"})
	}
	return map[string]any{"apis": summaries, "descriptors": gcpCatalogDescriptorsPath, "project": cfg.GCPProject, "projectNumber": cfg.GCPProjectNumber,
		"locations": gcpLocations, "zones": gcpcatalog.Zones(gcpLocations),
		"endpoint": "/_simulator/providers/gcp/{api}/", "reference": "/_simulator/docs/gcp-catalog.html",
		"authorization": "Local configured project owner only; not Google IAM", "operations": "long-running operations complete synchronously, except the creation of a Managed Lustre instance, which never finishes; all stay readable through operations.get/list",
		"state": "configuration metadata in provider-owned SQLite; no workload, network, data plane or real Google Cloud call"}
}

// Keep provider scopes separate from AWS service/action metadata.
func cloudStorageCapabilities(cfg CloudStorageConfig) map[string]any {
	return map[string]any{
		"azure-queue": map[string]any{"service": "Queue Storage", "account": cfg.AzureAccount, "endpoint": "/_simulator/providers/azure-queue/" + cfg.AzureAccount, "apiVersion": "2023-11-03", "operations": []string{"CreateQueue", "DeleteQueue", "PutMessage", "GetMessages", "PeekMessages", "UpdateMessage", "DeleteMessage", "ClearMessages"}, "authorization": "Local configured account owner only; not Azure RBAC", "unsupported": []string{"Azure credentials/Entra/SharedKey/SAS", "queue metadata", "list queues"}},
		"gcp":         map[string]any{"service": "Cloud Storage", "project": cfg.GCPProject, "projectNumber": cfg.GCPProjectNumber, "endpoint": "/_simulator/providers/gcp", "operations": []string{"buckets.insert", "buckets.list", "buckets.get", "buckets.delete", "objects.insert", "objects.list", "objects.get", "objects.patch", "objects.copy", "objects.rewrite", "objects.delete"}, "authorization": "Local configured project owner only; not Google IAM", "unsupported": []string{"Google credentials/OAuth", "ACLs and IAM policies", "changes of buckets", "objects.update, compose and move", "batch requests", "cloud project provisioning"}},
		"azure":       map[string]any{"service": "Blob Storage", "account": cfg.AzureAccount, "endpoint": "/_simulator/providers/azure/" + cfg.AzureAccount, "apiVersion": azureblob.APIVersion, "operations": []string{"CreateContainer", "ListContainers", "GetContainerProperties", "DeleteContainer", "PutBlob", "GetBlob", "GetBlobProperties", "ListBlobs", "DeleteBlob"}, "authorization": "Local configured account owner only; not Azure RBAC", "unsupported": []string{"Azure credentials/Entra/SharedKey/SAS", "block staging/commit", "asynchronous container deletion"}},
	}
}
