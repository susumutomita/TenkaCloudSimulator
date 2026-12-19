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
	"App bundles, app authorizations, ingestions and ingestion destinations are configuration metadata. No SaaS application, Amazon S3 bucket or Amazon Data Firehose stream is contacted, no audit log is collected or delivered, and destination bucket and stream names are not resolved.",
	"An app authorization stays in PendingConnect: ConnectAppAuthorization, which would exchange OAuth2 codes or validate keys against the application, is not implemented. Credentials are checked against authType and then discarded; they are not stored in the resource and never returned, but the idempotency record keeps an unsalted SHA-256 of the whole create request, credentials included. UpdateAppAuthorization sets the status back to PendingConnect as documented. The OAuth2 authUrl and the persona are not reported.",
	"Ingestions stay disabled and an ingestion destination reports no status: StartIngestion, StopIngestion, StartUserAccessTasks and BatchGetUserAccessTasks are not implemented and return UnknownOperationException with HTTP 501. An ingestion needs no matching app authorization to be created.",
	"The app name must be one of the values the official documentation lists. The simulator limits one account to the published quotas of one app bundle, 50 app authorizations and 50 ingestions per Region (counted across bundles) and 5 ingestion destinations per ingestion, and does not restrict Regions. Deleting an app bundle needs every authorization and ingestion deleted first, deleting an authorization, or moving it to another tenant identifier, needs every ingestion of the same app and tenant deleted first, and deleting an ingestion needs its destinations deleted first; the refusals of DeleteAppAuthorization, of UpdateAppAuthorization (a tenant change) and of DeleteIngestion are ValidationException because those official operations model no ConflictException, while DeleteAppBundle returns ConflictException. Creating a child and listing children are authorized against the parent ARNs, and reads, updates and deletes against the ancestors and the resource, so a deny on any of them wins.",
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
	app, _ := auth.Document["app"].(string)
	tenant, _ := auth.Document["tenant"].(map[string]any)
	tenantID, _ := tenant["tenantIdentifier"].(string)
	ingestions, err := list(tx, auth.Service, auth.Region, "ingestion", auth.Parent)
	if err != nil {
		return err
	}
	for _, ingestion := range ingestions {
		if ingestion.Document["app"] == app && ingestion.Document["tenantId"] == tenantID {
			return &fault{kind: "dependents", message: "An ingestion of this app and tenant still exists; delete it first."}
		}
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
	old, _ := previous.Document["tenant"].(map[string]any)
	now, _ := next.Document["tenant"].(map[string]any)
	if old["tenantIdentifier"] == now["tenantIdentifier"] {
		return nil
	}
	return appFabricAuthorizationDelete(tx, previous)
}
