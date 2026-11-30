package catalog

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// CURDelivery is trusted composition data for the bounded S3 report writer.
// The same transaction commits the native catalog definition and all its files.
type CURDelivery struct {
	Name, Bucket, Prefix, BucketRegion, Compression, Versioning, TimeUnit string
	Account                                                               string
	DefinitionSeq                                                         int64
	IncludeResources                                                      bool
	At                                                                    time.Time
	Authorize                                                             func(action, resource string) error
}

func (q *request) prepareCUR() error {
	if q.e.cfg.DeliverCURReport == nil {
		return nil // Standalone metadata catalog without native S3 composition.
	}
	if q.region != "us-east-1" {
		// Older state files permitted regional definitions. Retain read and
		// retirement access to these rows without starting regional delivery.
		if q.op.Kind != List && q.op.Kind != Delete {
			return invalid("The local CUR delivery control plane is in us-east-1.")
		}
		target := "*"
		if q.op.Kind == Delete {
			target = q.formatARN(q.resource(), q.identifier(), q.identifier(), nil)
		}
		if err := q.authorize(target); err != nil {
			return err
		}
		var legacy bool
		var queryErr error
		if q.op.Kind == Delete {
			queryErr = q.e.store.db.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='cur' AND region=? AND arn=?)", q.region, target).Scan(&legacy)
		} else {
			queryErr = q.e.store.db.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='cur' AND region=?)", q.region).Scan(&legacy)
		}
		if queryErr != nil {
			return queryErr
		}
		if !legacy {
			return invalid("The local CUR control plane is in us-east-1.")
		}
	}
	if q.op.Kind != Create && q.op.Kind != Update {
		return nil
	}
	if q.e.cfg.AuthorizeSnapshot == nil {
		return errors.New("CUR delivery requires a caller policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return err
	}
	if decide == nil {
		return errors.New("CUR delivery received an empty caller policy snapshot")
	}
	m, _ := q.input["ReportDefinition"].(map[string]any)
	get := func(key string) string { v, _ := m[key].(string); return v }
	d := &CURDelivery{
		Name: get("ReportName"), Bucket: get("S3Bucket"), BucketRegion: get("S3Region"),
		Prefix: strings.TrimSuffix(get("S3Prefix"), "/"), TimeUnit: get("TimeUnit"),
		Compression: get("Compression"), Versioning: get("ReportVersioning"),
		Account: q.e.cfg.Account, At: q.now(),
	}
	d.Authorize = func(action, resource string) error { return q.checkDecision(decide(action, resource)) }
	arn := q.formatARN(q.resource(), d.Name, d.Name, nil)
	if err := d.Authorize("cur:"+q.op.Name, arn); err != nil {
		return err
	}
	if tags, ok := q.input["Tags"].([]any); ok && len(tags) > 0 {
		if err := d.Authorize("cur:TagResource", arn); err != nil {
			return err
		}
	}
	artifacts, _ := m["AdditionalArtifacts"].([]any)
	refresh, _ := m["RefreshClosedReports"].(bool)
	if get("Format") != "textORcsv" || len(artifacts) != 0 || refresh {
		return invalid("Local delivery supports CSV, GZIP or ZIP, the open month and no external integration artifacts.")
	}
	elements, _ := m["AdditionalSchemaElements"].([]any)
	for _, v := range elements {
		if v != "RESOURCES" || d.IncludeResources {
			return invalid("Use an empty AdditionalSchemaElements list or one RESOURCES element.")
		}
		d.IncludeResources = true
	}
	if d.Versioning == "" {
		d.Versioning = "CREATE_NEW_REPORT"
	}
	if d.Name == "." || d.Name == ".." || strings.HasPrefix(get("S3Prefix"), "/") {
		return invalid("Use a relative S3 report prefix and ordinary report name.")
	}
	if d.Prefix != "" {
		for _, part := range strings.Split(d.Prefix, "/") {
			if part == "" || part == "." || part == ".." {
				return invalid("The S3 report prefix has an empty or relative segment.")
			}
		}
	}
	if err := d.Authorize("s3:ListAllMyBuckets", "*"); err != nil {
		return err
	}
	if err := d.Authorize("s3:GetBucketLocation", "arn:aws:s3:::"+d.Bucket); err != nil {
		return err
	}
	q.curDelivery = d
	return nil
}

func (q *request) curDocument(r row) {
	if q.curDelivery == nil {
		return
	}
	input := q.input["ReportDefinition"].(map[string]any)
	for _, field := range []string{"AdditionalArtifacts", "RefreshClosedReports", "ReportVersioning"} {
		if _, supplied := input[field]; !supplied {
			delete(r.Document, field)
		}
	}
	r.Document["ReportStatus"] = map[string]any{"lastDelivery": q.curDelivery.At.Format("20060102T150405Z"), "lastStatus": "SUCCESS"}
}

func (q *request) deliverCUR(tx *sql.Tx, r row) error {
	if q.curDelivery == nil {
		return nil
	}
	q.curDelivery.DefinitionSeq = r.Seq
	if err := q.e.cfg.DeliverCURReport(q.ctx, tx, *q.curDelivery); err != nil {
		return err
	}
	if q.e.cfg.CostExplorerMicrosPerByteDay > 0 {
		if err := q.recordCostObservation(tx); err != nil {
			return err
		}
	}
	document, tags, err := encodeRow(r)
	if err != nil {
		return err
	}
	var acknowledged bool
	err = tx.QueryRowContext(q.ctx, `SELECT EXISTS(SELECT 1 FROM aws_catalog_resources
		WHERE service='cur' AND arn=? AND seq=? AND generation=? AND document=? AND tags=?)`,
		r.ARN, r.Seq, r.Generation+1, document, tags).Scan(&acknowledged)
	if err != nil {
		return err
	}
	if !acknowledged {
		return errors.New("CUR definition and delivered files did not commit together")
	}
	return nil
}
