package catalog

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// Audit log ingestion of AWS AppFabric. The real service calls the API of a
// SaaS application, which the simulator cannot do. The tenants an app
// authorization can connect to, and their audit records, come only from a JSON
// file the operator names at start-up; every record in it is operator-supplied
// synthetic data. An ingestion delivers those records to the native S3 store in
// the transaction of the request that starts it, so its state and the status of
// its destinations never claim a delivery that did not happen.

const (
	// Local bounds of the operator file. They are the simulator's choice.
	appFabricFileLimit  = 1 << 20
	appFabricMaxTenants = 50
	appFabricMaxRecords = 1000
)

// appFabricTenant identifies a tenant of an application.
type appFabricTenant struct{ app, id string }

// appFabricTenantOf is the tenant an app authorization or an ingestion names.
func appFabricTenantOf(r row) appFabricTenant {
	app, _ := r.Document["app"].(string)
	id, ok := r.Document["tenantId"].(string)
	if !ok {
		id, _ = appFlowMap(r.Document, "tenant")["tenantIdentifier"].(string)
	}
	return appFabricTenant{app, id}
}

// AppFabricTenants is the validated content of the operator file: the audit
// records of each tenant as one compact JSON list.
type AppFabricTenants struct {
	logs   map[appFabricTenant][]byte
	digest [sha256.Size]byte
}

// Summary describes the loaded file at start-up.
func (t *AppFabricTenants) Summary() string {
	return fmt.Sprintf("AWS AppFabric: %d synthetic operator-supplied application tenants (not data of a real application); file SHA-256 %x", len(t.logs), t.digest)
}

// log returns the audit records of a tenant the operator declared.
func (t *AppFabricTenants) log(tenant appFabricTenant) ([]byte, error) {
	if t != nil && t.logs[tenant] != nil {
		return t.logs[tenant], nil
	}
	return nil, &fault{kind: "conflict", message: fmt.Sprintf("The simulator operator declared no %s tenant %s, and the simulator contacts no real application.", tenant.app, tenant.id)}
}

// LoadAppFabricTenants reads and validates the operator file. A file with any
// invalid content is refused whole.
func LoadAppFabricTenants(path string) (*AppFabricTenants, error) {
	data, err := readOperatorFile(path, appFabricFileLimit)
	if err != nil {
		return nil, fmt.Errorf("AppFabric tenants file: %w", err)
	}
	return ParseAppFabricTenants(data)
}

// readOperatorFile reads a regular file of at most limit bytes.
func readOperatorFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("it must be a regular file, not a link or device")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("it is larger than %d bytes", limit)
	}
	return data, err
}

// ParseAppFabricTenants validates the document of the operator file.
func ParseAppFabricTenants(data []byte) (*AppFabricTenants, error) {
	tenants, err := parseAppFabricTenants(data)
	if err != nil {
		return nil, fmt.Errorf("AppFabric tenants file is not valid: %w", err)
	}
	return tenants, nil
}

func parseAppFabricTenants(data []byte) (*AppFabricTenants, error) {
	if err := controlCatalogStrict(data); err != nil {
		return nil, err
	}
	var document struct {
		Tenants []struct {
			App              string          `json:"app"`
			TenantIdentifier string          `json:"tenantIdentifier"`
			AuditLogs        json.RawMessage `json:"auditLogs"`
		} `json:"tenants"`
	}
	reader := json.NewDecoder(bytes.NewReader(data))
	reader.DisallowUnknownFields()
	if err := reader.Decode(&document); err != nil {
		return nil, err
	}
	if n := len(document.Tenants); n == 0 || n > appFabricMaxTenants {
		return nil, fmt.Errorf("it must declare 1 to %d tenants", appFabricMaxTenants)
	}
	out := &AppFabricTenants{logs: map[appFabricTenant][]byte{}, digest: sha256.Sum256(data)}
	for i, declared := range document.Tenants {
		tenant := appFabricTenant{declared.App, declared.TenantIdentifier}
		if err := appFabricAppName(map[string]any{"app": tenant.app}); err != nil {
			return nil, fmt.Errorf("tenants[%d]: %w", i, err)
		}
		if tenant.id == "" || out.logs[tenant] != nil {
			return nil, fmt.Errorf("tenants[%d] needs a tenantIdentifier that no other %s tenant has", i, tenant.app)
		}
		var records []map[string]any
		if err := json.Unmarshal(declared.AuditLogs, &records); err != nil || len(records) == 0 || len(records) > appFabricMaxRecords || slices.ContainsFunc(records, func(r map[string]any) bool { return r == nil }) {
			return nil, fmt.Errorf("tenants[%d].auditLogs must be a list of 1 to %d JSON objects", i, appFabricMaxRecords)
		}
		// The records are delivered as they were written, without white space.
		var log bytes.Buffer
		if err := json.Compact(&log, declared.AuditLogs); err != nil {
			return nil, err
		}
		out.logs[tenant] = log.Bytes()
	}
	return out, nil
}

// appFabricConnect lets an app authorization connect only to a tenant the
// operator declared, and only where no OAuth2 code would have to be exchanged.
func appFabricConnect(q *request, _ *sql.Tx, authorization *row) error {
	if authorization.Document["authType"] != "apiKey" {
		return invalid("Connecting an oauth2 app authorization exchanges an authorization code with the application, which the simulator does not do. Only an apiKey app authorization can be connected.")
	}
	_, err := q.e.cfg.AppFabric.log(appFabricTenantOf(*authorization))
	return err
}

// appFabricLog returns the audit records an ingestion can collect: its bundle
// must hold a connected app authorization of the same app and tenant.
func (q *request) appFabricLog(tx *sql.Tx, ingestion row) ([]byte, error) {
	authorizations, err := list(tx, ingestion.Service, ingestion.Region, "appAuthorization", ingestion.Parent)
	if err != nil {
		return nil, err
	}
	tenant := appFabricTenantOf(ingestion)
	if !slices.ContainsFunc(authorizations, func(a row) bool {
		return a.Document["status"] == "Connected" && appFabricTenantOf(a) == tenant
	}) {
		return nil, &fault{kind: "conflict", message: "No app authorization of this app and tenant is Connected. Connect one first."}
	}
	return q.e.cfg.AppFabric.log(tenant)
}

// appFabricCollect delivers the audit records of a started ingestion to every
// destination it has. Starting an enabled ingestion again repeats the delivery,
// which rewrites the same object when the records are the same.
func appFabricCollect(q *request, tx *sql.Tx, ingestion *row) error {
	log, err := q.appFabricLog(tx, *ingestion)
	if err != nil {
		return err
	}
	destinations, err := list(tx, ingestion.Service, ingestion.Region, "ingestionDestination", ingestion.ID)
	if err != nil {
		return err
	}
	for _, destination := range destinations {
		if err := q.appFabricDeliver(tx, *ingestion, &destination, log); err != nil {
			return err
		}
		if err := updateRow(tx, destination); err != nil {
			return err
		}
	}
	return nil
}

// appFabricDestinationWritten runs when a destination is created or changed.
// The status of an earlier configuration no longer applies; an enabled
// ingestion with a connected authorization delivers to the new one at once.
func appFabricDestinationWritten(q *request, tx *sql.Tx, destination *row) error {
	delete(destination.Document, "status")
	delete(destination.Document, "statusReason")
	parent, _ := destination.Document["ingestionArn"].(string)
	ingestion, err := findARN(tx, destination.Service, parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // The insertion that follows reports the vanished parent.
	}
	if err != nil || ingestion.Document["state"] != "enabled" {
		return err
	}
	log, err := q.appFabricLog(tx, ingestion)
	var unavailable *fault
	if errors.As(err, &unavailable) {
		return nil // Nothing can be collected, so no status is claimed.
	}
	if err != nil {
		return err
	}
	return q.appFabricDeliver(tx, ingestion, destination, log)
}

// appFabricDeliver writes the audit log to one destination and records in its
// status what happened.
func (q *request) appFabricDeliver(tx *sql.Tx, ingestion row, destination *row, log []byte) error {
	processing := appFlowMap(destination.Document, "processingConfiguration", "auditLog")
	bucket := appFlowMap(destination.Document, "destinationConfiguration", "auditLog", "destination", "s3Bucket")
	name, _ := bucket["bucketName"].(string)
	var refusal string
	switch {
	case name == "":
		refusal = "The simulator delivers audit logs to Amazon S3 only."
	case processing["schema"] != "raw" || processing["format"] != "json":
		refusal = "The simulator delivers audit logs as raw JSON only: it does not normalize records to OCSF and writes no Parquet."
	default:
		sum := sha256.Sum256(log)
		key := fmt.Sprintf("appfabric/%s/%s/%s/%x.json", appFabricTenantOf(ingestion).app, ingestion.ID, destination.ID, sum[:8])
		if prefix, _ := bucket["prefix"].(string); prefix != "" {
			key = strings.TrimSuffix(prefix, "/") + "/" + key
		}
		var err error
		if refusal, err = q.e.cfg.AppFabricS3.store(q.ctx, tx, q.region, name, key, log); err != nil {
			return err
		}
	}
	destination.Document["status"] = "Active"
	delete(destination.Document, "statusReason")
	if refusal != "" {
		destination.Document["status"], destination.Document["statusReason"] = "Failed", refusal
	}
	return nil
}
