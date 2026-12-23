package catalog

import (
	"fmt"
	"strings"
)

// Quotas published on https://docs.aws.amazon.com/general/latest/gr/appfabric.html
// (none is adjustable): application bundles per account and Region, application
// authorizations and ingestions per account and Region, and ingestion
// destinations per ingestion. The simulator holds one account; authorizations
// and ingestions are counted per Region across bundles (a database of an earlier
// release can hold several), destinations per ingestion.
const (
	appFabricBundleQuota        = 1
	appFabricAuthorizationQuota = 50
	appFabricIngestionQuota     = 50
	appFabricDestinationQuota   = 5
)

// appFabricApps are the application names the official CreateAppAuthorization
// and CreateIngestion documentation lists as valid values of "app".
var appFabricApps = []string{"SLACK", "ASANA", "JIRA", "M365", "M365AUDITLOGS", "ZOOM", "ZENDESK", "OKTA", "GOOGLE", "DROPBOX", "SMARTSHEET", "CISCO"}

var appFabricBounds = []string{
	"No SaaS application is contacted. The tenants an app authorization can connect to, and their audit records, come only from a JSON file the operator names with --appfabric-tenants-file; every record in it is operator-supplied synthetic data, not data of a real application. The file is validated whole at start-up, is read once and cannot be changed while the process runs. Without it no app authorization can be connected and no ingestion can be started.",
	"ConnectAppAuthorization sets Connected when the operator declared the app and tenant identifier of the authorization, and otherwise refuses with ValidationException and changes nothing. It validates no credential. It performs no OAuth2 exchange: an oauth2 authorization, and the member authRequest, are refused. ConnectionValidationFailed and TokenAutoRotationFailed never occur. Credentials are checked against authType and then discarded; they are not stored in the resource and never returned, but the idempotency record keeps an unsalted SHA-256 of the whole create request, credentials included. UpdateAppAuthorization sets the status back to PendingConnect as documented. The OAuth2 authUrl and the persona are not reported.",
	"StartIngestion needs a Connected app authorization of the same app and tenant in the bundle (otherwise ConflictException, the simulator's rule) and delivers the declared audit records in the same request: one JSON list per destination, written to the local Amazon S3 bucket of the Region as <prefix>/appfabric/<app>/<ingestion ID>/<destination ID>/<digest of the records>.json, a layout of the simulator. The destination then reads Active, or Failed with a statusReason when the bucket is missing or refuses the object, when it is a Firehose stream, or when it asks for OCSF or Parquet: only the raw schema in JSON is delivered, because the simulator has no OCSF mapping (the AppFabric guide gives none) and writes no Parquet. A destination created or changed while the ingestion is enabled receives the records at once; until a delivery was attempted no status is reported. Starting an enabled ingestion repeats the delivery and rewrites the same object. Nothing is collected in the background. StopIngestion disables the ingestion and leaves delivered objects in place.",
	"Delivery needs no Amazon S3 permission of the caller, because AppFabric writes with its service-linked role AWSServiceRoleForAppFabric; the simulator does not create that role and evaluates no bucket policy for it. StartUserAccessTasks and BatchGetUserAccessTasks are not implemented and return UnknownOperationException with HTTP 501. An ingestion needs no matching app authorization to be created.",
	"The app name must be one of the values the official documentation lists. The simulator limits one account to the published quotas of one app bundle, 50 app authorizations and 50 ingestions per Region (counted across bundles) and 5 ingestion destinations per ingestion, and does not restrict Regions. Deleting an app bundle needs every authorization and ingestion deleted first, deleting an authorization, or moving it to another tenant identifier, needs every ingestion of the same app and tenant deleted first, and deleting an ingestion needs it stopped and its destinations deleted first; the refusals of DeleteAppAuthorization, of UpdateAppAuthorization (a tenant change) and of DeleteIngestion are ValidationException because those official operations model no ConflictException, while DeleteAppBundle returns ConflictException. Creating a child and listing children are authorized against the parent ARNs, and reads, updates, connects, starts, stops and deletes against the ancestors and the resource, so a deny on any of them wins.",
	"Customer managed keys must be given as key ARNs; no encryption is performed.",
}

func appFabricAppName(input map[string]any) error {
	app, _ := input["app"].(string)
	for _, known := range appFabricApps {
		if app == known {
			return nil
		}
	}
	return Failure("ValidationException", fmt.Sprintf("The app must be one of %s.", strings.Join(appFabricApps, ", ")))
}

// appFabricCredential requires the credential union to hold the member of the
// authorization type, as the official documentation asks.
func appFabricCredential(authType string, credential map[string]any) error {
	member := map[string]string{"oauth2": "oauth2Credential", "apiKey": "apiKeyCredential"}[authType]
	if _, ok := credential[member]; !ok {
		return Failure("ValidationException", fmt.Sprintf("An app authorization of type %s requires %s.", authType, member))
	}
	return nil
}

func appFabricAuthorizationCreate(input map[string]any) error {
	if err := appFabricAppName(input); err != nil {
		return err
	}
	authType, _ := input["authType"].(string)
	credential, _ := input["credential"].(map[string]any)
	return appFabricCredential(authType, credential)
}

func appFabricIngestionCreate(input map[string]any) error { return appFabricAppName(input) }

func appFabricAuthorizationUpdate(document, supplied map[string]any) error {
	credential, ok := supplied["credential"].(map[string]any)
	if !ok {
		return nil
	}
	authType, _ := document["authType"].(string)
	return appFabricCredential(authType, credential)
}

// appFabricAuthorizationDelete refuses while an ingestion of the same bundle
// names the app and tenant of the authorization.
func appFabricAuthorizationDelete(tx querier, auth row) error {
	ingestions, err := list(tx, auth.Service, auth.Region, "ingestion", auth.Parent)
	if err != nil {
		return err
	}
	for _, ingestion := range ingestions {
		if appFabricTenantOf(ingestion) == appFabricTenantOf(auth) {
			return &fault{kind: "dependents", message: "An ingestion of this app and tenant still exists; delete it first."}
		}
	}
	return nil
}

// appFabricIngestionDelete refuses while the ingestion is enabled, as the
// DeleteIngestion documentation asks to stop it first.
func appFabricIngestionDelete(_ querier, ingestion row) error {
	if ingestion.Document["state"] == "enabled" {
		return &fault{kind: "dependents", message: "The ingestion is enabled; stop it first."}
	}
	return nil
}

// appFabricRegionQuota counts a kind across every bundle of the Region.
func appFabricRegionQuota(limit int) func(querier, row) error {
	return func(tx querier, r row) error {
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=?", r.Service, r.Region, r.Kind).Scan(&n); err != nil {
			return err
		}
		if n >= limit {
			return &fault{kind: "limit", message: fmt.Sprintf("The Region already holds %d resources of this kind.", limit)}
		}
		return nil
	}
}

// appFabricTenantChange keeps the dependency of an ingestion on its app
// authorization intact: the tenant identifier cannot move away from an
// ingestion of the same app that still names it.
func appFabricTenantChange(tx querier, previous, next row) error {
	if appFabricTenantOf(previous) == appFabricTenantOf(next) {
		return nil
	}
	return appFabricAuthorizationDelete(tx, previous)
}
