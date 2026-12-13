package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// A provisioned product is backed by one stack of the local CloudFormation
// engine. Its request runs in three steps: a transaction that reserves the
// provisioned product as UNDER_CHANGE with an IN_PROGRESS record, the stack
// request through the ServiceCatalogStacks bridge with no transaction held,
// and a transaction that records the outcome. Rows left UNDER_CHANGE by a
// stopped process are reported as ERROR on read.

type scProvisioned struct {
	Seq                                          int64
	ID, Name, Owner, Product, Artifact, Path     string
	Status, Message, StackID, Token, Fingerprint string
	Tags                                         []scTag
	Created                                      int64
	LastRecord, LastProvisioning, LastSuccess    string
}

const scProvisionedColumns = "seq,id,name,owner,product,artifact,path_id,status,status_message,stack_id,token,fingerprint,tags,created_ms,last_record,last_provisioning_record,last_success_record"

const scInterrupted = "The request was interrupted before the simulator recorded its outcome; terminate the provisioned product to remove it."

func scScanProvisioned(s scanner) (scProvisioned, error) {
	var p scProvisioned
	var tags string
	err := s.Scan(&p.Seq, &p.ID, &p.Name, &p.Owner, &p.Product, &p.Artifact, &p.Path, &p.Status, &p.Message, &p.StackID, &p.Token, &p.Fingerprint, &tags, &p.Created, &p.LastRecord, &p.LastProvisioning, &p.LastSuccess)
	if err != nil {
		return p, err
	}
	if json.Unmarshal([]byte(tags), &p.Tags) != nil || p.Status != "AVAILABLE" && p.Status != "UNDER_CHANGE" && p.Status != "ERROR" {
		return p, errors.New("invalid stored provisioned product")
	}
	return p, nil
}

func (q *request) scInflightKey(id string) string { return q.region + "/" + id }

func (q *request) scBusy(id string) bool {
	_, busy := q.scInflight().ids.Load(q.scInflightKey(id))
	return busy
}

// effective evaluates a stored row for a reader: an UNDER_CHANGE row whose
// request no longer runs in this process is ERROR.
func (q *request) scEffective(p scProvisioned) scProvisioned {
	if p.Status == "UNDER_CHANGE" && !q.scBusy(p.ID) {
		p.Status, p.Message = "ERROR", scInterrupted
	}
	return p
}

func (q *request) scProvisionedARN(p scProvisioned) string {
	return "arn:aws:servicecatalog:" + q.region + ":" + q.e.cfg.Account + ":stack/" + p.Name + "/" + p.ID
}

func (q *request) scStackName(id string) string { return "SC-" + q.e.cfg.Account + "-" + id }

func (q *request) scProvisionedDetail(p scProvisioned) map[string]any {
	p = q.scEffective(p)
	out := map[string]any{"Name": p.Name, "Arn": q.scProvisionedARN(p), "Type": "CFN_STACK", "Id": p.ID, "Status": p.Status, "CreatedTime": scMillis(p.Created),
		"IdempotencyToken": p.Token, "LastRecordId": p.LastRecord, "LastProvisioningRecordId": p.LastProvisioning, "ProductId": p.Product, "ProvisioningArtifactId": p.Artifact}
	if p.Message != "" {
		out["StatusMessage"] = p.Message
	}
	if p.LastSuccess != "" {
		out["LastSuccessfulProvisioningRecordId"] = p.LastSuccess
	}
	return out
}

// scFindProvisioned resolves Id, or Name, which TerminateProvisionedProduct
// also accepts as the provisioned product ARN.
func (q *request) scFindProvisioned(db querier, id, name string) (scProvisioned, error) {
	var p scProvisioned
	var err error
	switch {
	case id != "":
		p, err = scScanProvisioned(db.QueryRow("SELECT "+scProvisionedColumns+" FROM aws_sc_provisioned WHERE region=? AND id=?", q.region, id))
	case strings.HasPrefix(name, "arn:"):
		p, err = scScanProvisioned(db.QueryRow("SELECT "+scProvisionedColumns+" FROM aws_sc_provisioned WHERE region=? AND ?='arn:aws:servicecatalog:'||region||':"+q.e.cfg.Account+":stack/'||name||'/'||id", q.region, name))
	default:
		p, err = scScanProvisioned(db.QueryRow("SELECT "+scProvisionedColumns+" FROM aws_sc_provisioned WHERE region=? AND name=?", q.region, name))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return p, scNotFound("The provisioned product")
	}
	return p, err
}

// ---- records ----

type scRecord struct {
	ID, Type, Status, PP, PPName, Product, Artifact, Path string
	Errors                                                []map[string]string
	Tags                                                  []scTag
	Created, Updated                                      int64
}

const scRecordColumns = "id,record_type,status,pp_id,pp_name,product,artifact,path_id,errors,tags,created_ms,updated_ms"

func scScanRecord(s scanner) (scRecord, error) {
	var r scRecord
	var errorsText, tags string
	if err := s.Scan(&r.ID, &r.Type, &r.Status, &r.PP, &r.PPName, &r.Product, &r.Artifact, &r.Path, &errorsText, &tags, &r.Created, &r.Updated); err != nil {
		return r, err
	}
	if json.Unmarshal([]byte(errorsText), &r.Errors) != nil || json.Unmarshal([]byte(tags), &r.Tags) != nil {
		return r, errors.New("invalid stored service catalog record")
	}
	return r, nil
}

func (q *request) scRecordByID(db querier, id string) (scRecord, error) {
	r, err := scScanRecord(db.QueryRow("SELECT "+scRecordColumns+" FROM aws_sc_records WHERE region=? AND id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, scNotFound("The record " + id)
	}
	return r, err
}

func (q *request) scRecordDetail(r scRecord) map[string]any {
	if r.Status == "IN_PROGRESS" && !q.scBusy(r.PP) {
		r.Status = "FAILED"
		r.Errors = append(r.Errors, map[string]string{"Code": "Interrupted", "Description": scInterrupted})
	}
	errorsOut := []any{}
	for _, e := range r.Errors {
		errorsOut = append(errorsOut, map[string]any{"Code": e["Code"], "Description": e["Description"]})
	}
	return map[string]any{"RecordId": r.ID, "ProvisionedProductName": r.PPName, "Status": r.Status, "CreatedTime": scMillis(r.Created), "UpdatedTime": scMillis(r.Updated),
		"ProvisionedProductType": "CFN_STACK", "RecordType": r.Type, "ProvisionedProductId": r.PP, "ProductId": r.Product, "ProvisioningArtifactId": r.Artifact,
		"PathId": r.Path, "RecordErrors": errorsOut, "RecordTags": scTagList(r.Tags)}
}

// scMakeRoom keeps at most 1,000 records per Region. When the bound is
// reached, drop the oldest records except those named by live products
// and the original provisioning result needed to replay each live token.
// A failed creation has no last successful record. Its result still has to
// survive a failed termination, which replaces both last record pointers.
func (q *request) scMakeRoom(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_sc_records WHERE region=?", q.region).Scan(&n); err != nil {
		return err
	}
	if n < scRecordsPerRegion {
		return nil
	}
	_, err := tx.ExecContext(q.ctx, `DELETE FROM aws_sc_records WHERE seq IN (SELECT seq FROM aws_sc_records r WHERE region=?
		AND NOT EXISTS(SELECT 1 FROM aws_sc_provisioned p WHERE p.region=r.region AND r.id IN (p.last_record,p.last_provisioning_record,p.last_success_record))
		AND r.seq NOT IN (SELECT max(c.seq) FROM aws_sc_records c JOIN aws_sc_provisioned p
			ON p.region=c.region AND p.id=c.pp_id WHERE c.region=? AND c.record_type='PROVISION_PRODUCT' GROUP BY c.pp_id)
		ORDER BY seq LIMIT ?)`, q.region, q.region, n-scRecordsPerRegion+1)
	return err
}

func (q *request) scInsertRecord(tx *sql.Tx, r scRecord) error {
	if err := q.scMakeRoom(tx); err != nil {
		return err
	}
	tags := r.Tags
	if tags == nil {
		tags = []scTag{}
	}
	encoded, err := json.Marshal(tags)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_sc_records(region,id,record_type,status,pp_id,pp_name,product,artifact,path_id,errors,tags,created_ms,updated_ms) VALUES(?,?,?,?,?,?,?,?,?,'[]',?,?,?)",
		q.region, r.ID, r.Type, r.Status, r.PP, r.PPName, r.Product, r.Artifact, r.Path, string(encoded), r.Created, r.Created)
	return err
}

func (q *request) scFinishRecord(tx *sql.Tx, id, status string, failure map[string]string, now int64) error {
	errorsText := "[]"
	if failure != nil {
		data, err := json.Marshal([]map[string]string{failure})
		if err != nil {
			return err
		}
		errorsText = string(data)
	}
	return exactlyOne(tx.Exec("UPDATE aws_sc_records SET status=?,errors=?,updated_ms=? WHERE region=? AND id=? AND status='IN_PROGRESS'", status, errorsText, now, q.region, id))
}

// scStackFailure turns a bridge error into a record error. Engine refusals
// keep their code and message; anything else is reported without detail.
func scStackFailure(err error) map[string]string {
	var refused *StackFailure
	if errors.As(err, &refused) {
		return map[string]string{"Code": refused.Code, "Description": scClip(refused.Message)}
	}
	return map[string]string{"Code": "InternalFailure", "Description": "The local CloudFormation engine failed to complete the stack request."}
}

// scStacks returns the CloudFormation bridge and the caller's policy
// snapshot, or refuses on a provider that has neither.
func (q *request) scStacks() (*ServiceCatalogStacks, func(action, resource string) string, error) {
	stacks := q.e.cfg.ServiceCatalogStacks
	if stacks == nil || stacks.Create == nil || stacks.Delete == nil || q.e.cfg.AuthorizeSnapshot == nil {
		return nil, nil, Failure("InvalidParametersException", "This provider has no local CloudFormation engine for provisioned products.")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	return stacks, decide, err
}

func (q *request) scProvision() (map[string]any, error) {
	for _, member := range []string{"ProvisioningPreferences", "NotificationArns"} {
		if _, sent := q.input[member]; sent {
			return nil, Failure("InvalidParametersException", member+" is not supported: stack sets and stack event notifications are not implemented.")
		}
	}
	for _, pair := range [][2]string{{"ProductId", "ProductName"}, {"ProvisioningArtifactId", "ProvisioningArtifactName"}} {
		if err := scOneOf(q.input, pair[0], pair[1], true); err != nil {
			return nil, err
		}
	}
	if err := scOneOf(q.input, "PathId", "PathName", false); err != nil {
		return nil, err
	}
	parameters := map[string]string{}
	items, _ := q.input["ProvisioningParameters"].([]any)
	for _, item := range items {
		object, _ := item.(map[string]any)
		key, keyed := object["Key"].(string)
		if !keyed {
			return nil, Failure("InvalidParametersException", "Each provisioning parameter needs a Key.")
		}
		if _, repeated := parameters[key]; repeated {
			return nil, Failure("InvalidParametersException", "The provisioning parameter "+key+" is repeated.")
		}
		parameters[key] = scString(object, "Value")
	}
	tags, err := scInputTags(q.input, "Tags")
	if err != nil {
		return nil, err
	}
	stacks, decide, err := q.scStacks()
	if err != nil {
		return nil, err
	}
	product, err := q.scResolveProduct("ProductId", "ProductName", func(arn string) error {
		return q.checkDecision(decide("servicecatalog:ProvisionProduct", arn))
	})
	if err != nil {
		return nil, err
	}
	ppID, recordID := scID("pp-"), scID("rec-")
	token, name := scString(q.input, "ProvisionToken"), scString(q.input, "ProvisionedProductName")
	fp := fingerprint(q.input, "ProvisionToken")
	now := q.now().UnixMilli()
	var artifact scArtifact
	var record scRecord
	var replay bool
	q.scInflight().ids.Store(q.scInflightKey(ppID), true)
	defer q.scInflight().ids.Delete(q.scInflightKey(ppID))
	err = q.commit(func(tx *sql.Tx) error {
		prior, err := scScanProvisioned(tx.QueryRowContext(q.ctx, "SELECT "+scProvisionedColumns+" FROM aws_sc_provisioned WHERE region=? AND token=?", q.region, token))
		if err == nil {
			if prior.Fingerprint != fp {
				return Failure("InvalidParametersException", "The provision token was used with a different request.")
			}
			// LastProvisioning can point to a later termination attempt.
			// Read the creation result in the same transaction as its token.
			replay = true
			record, err = scScanRecord(tx.QueryRowContext(q.ctx, "SELECT "+scRecordColumns+" FROM aws_sc_records WHERE region=? AND pp_id=? AND record_type='PROVISION_PRODUCT' ORDER BY seq DESC LIMIT 1", q.region, prior.ID))
			if errors.Is(err, sql.ErrNoRows) {
				return scNotFound("The original provisioning record for " + prior.ID)
			}
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := q.scProductByID(tx, product.ID); err != nil {
			return err
		}
		if artifact, err = q.scArtifactOf(tx, product.ID, scString(q.input, "ProvisioningArtifactId"), scString(q.input, "ProvisioningArtifactName")); err != nil {
			return err
		}
		if !artifact.Active || artifact.Guidance == "DEPRECATED" {
			return Failure("InvalidParametersException", "The provisioning artifact is inactive or deprecated; new provisioned products cannot use it.")
		}
		paths, err := q.scPaths(tx, product.ID)
		if err != nil {
			return err
		}
		var chosen []scPath
		for _, p := range paths {
			if id, sent := q.input["PathId"].(string); sent && p.ID == id || q.input["PathName"] != nil && p.Name == q.input["PathName"] || q.input["PathId"] == nil && q.input["PathName"] == nil {
				chosen = append(chosen, p)
			}
		}
		if len(chosen) == 0 {
			return scNotFound("A launch path to the product for the caller")
		}
		if len(chosen) > 1 {
			return Failure("InvalidParametersException", "The product has several launch paths for the caller; specify PathId.")
		}
		var live int
		var taken bool
		if err := tx.QueryRowContext(q.ctx, "SELECT (SELECT count(*) FROM aws_sc_provisioned WHERE region=?),EXISTS(SELECT 1 FROM aws_sc_provisioned WHERE name=?)", q.region, name).Scan(&live, &taken); err != nil {
			return err
		}
		if taken {
			return &fault{kind: "conflict", code: "DuplicateResourceException", message: "A provisioned product named " + name + " exists in this account."}
		}
		if live >= scProvisionedPerRegion {
			return Failure("InvalidParametersException", "At most 100 provisioned products exist per Region in the simulator.")
		}
		encoded, err := json.Marshal(append([]scTag{}, tags...))
		if err != nil {
			return err
		}
		if err := q.scInsertRecord(tx, scRecord{ID: recordID, Type: "PROVISION_PRODUCT", Status: "IN_PROGRESS", PP: ppID, PPName: name, Product: product.ID, Artifact: artifact.ID, Path: chosen[0].ID, Tags: tags, Created: now}); err != nil {
			return err
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_sc_provisioned(region,id,name,owner,product,artifact,path_id,status,status_message,stack_id,token,fingerprint,tags,created_ms,last_record,last_provisioning_record,last_success_record) VALUES(?,?,?,?,?,?,?,'UNDER_CHANGE','','',?,?,?,?,?,?,'')",
			q.region, ppID, name, q.principal, product.ID, artifact.ID, chosen[0].ID, token, fp, string(encoded), now, recordID, recordID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if !replay {
		stackTags := map[string]string{}
		for _, tag := range tags {
			stackTags[tag.Key] = tag.Value
		}
		stackID, stackErr := stacks.Create(q.ctx, q.region, q.scStackName(ppID), artifact.Body, parameters, stackTags, decide)
		finished := q.now().UnixMilli()
		err = q.scTx(context.WithoutCancel(q.ctx), func(tx *sql.Tx) error {
			if stackErr != nil {
				failure := scStackFailure(stackErr)
				if err := exactlyOne(tx.Exec("UPDATE aws_sc_provisioned SET status='ERROR',status_message=? WHERE region=? AND id=? AND status='UNDER_CHANGE'", failure["Description"], q.region, ppID)); err != nil {
					return err
				}
				return q.scFinishRecord(tx, recordID, "FAILED", failure, finished)
			}
			if err := exactlyOne(tx.Exec("UPDATE aws_sc_provisioned SET status='AVAILABLE',stack_id=?,last_success_record=? WHERE region=? AND id=? AND status='UNDER_CHANGE'", stackID, recordID, q.region, ppID)); err != nil {
				return err
			}
			return q.scFinishRecord(tx, recordID, "SUCCEEDED", nil, finished)
		}, &record, recordID)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"RecordDetail": q.scRecordDetail(record)}, nil
}

func (q *request) scTerminate() (map[string]any, error) {
	if err := scOneOf(q.input, "ProvisionedProductId", "ProvisionedProductName", true); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	retain, _ := q.input["RetainPhysicalResources"].(bool)
	ignore, _ := q.input["IgnoreErrors"].(bool)
	var stacks *ServiceCatalogStacks
	var decide func(string, string) string
	if !retain {
		var err error
		if stacks, decide, err = q.scStacks(); err != nil {
			return nil, err
		}
	}
	recordID := scID("rec-")
	now := q.now().UnixMilli()
	var record scRecord
	var pp scProvisioned
	var key string
	// The provisioned product is resolved and claimed inside the reserving
	// transaction, so a concurrent request cannot replace it in between.
	err := q.commit(func(tx *sql.Tx) error {
		var err error
		if pp, err = q.scFindProvisioned(tx, scString(q.input, "ProvisionedProductId"), scString(q.input, "ProvisionedProductName")); err != nil {
			return err
		}
		key = q.scInflightKey(pp.ID)
		if _, running := q.scInflight().ids.LoadOrStore(key, true); running {
			key = ""
			return Failure("InvalidParametersException", "The provisioned product is UNDER_CHANGE; wait for the running request to finish.")
		}
		if err := q.scInsertRecord(tx, scRecord{ID: recordID, Type: "TERMINATE_PROVISIONED_PRODUCT", Status: "IN_PROGRESS", PP: pp.ID, PPName: pp.Name, Product: pp.Product, Artifact: pp.Artifact, Path: pp.Path, Tags: pp.Tags, Created: now}); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_sc_provisioned SET status='UNDER_CHANGE',status_message='',last_record=?,last_provisioning_record=? WHERE seq=?", recordID, recordID, pp.Seq))
	})
	if key != "" {
		defer q.scInflight().ids.Delete(key)
	}
	if err != nil {
		return nil, err
	}
	var stackErr error
	if !retain {
		target := pp.StackID
		if target == "" {
			// A failed or interrupted creation may still have left a stack of the reserved name.
			target = q.scStackName(pp.ID)
		}
		stackErr = stacks.Delete(q.ctx, q.region, target, decide)
	}
	finished := q.now().UnixMilli()
	err = q.scTx(context.WithoutCancel(q.ctx), func(tx *sql.Tx) error {
		if stackErr != nil && !ignore {
			failure := scStackFailure(stackErr)
			if err := exactlyOne(tx.Exec("UPDATE aws_sc_provisioned SET status='ERROR',status_message=? WHERE seq=? AND status='UNDER_CHANGE'", failure["Description"], pp.Seq)); err != nil {
				return err
			}
			return q.scFinishRecord(tx, recordID, "FAILED", failure, finished)
		}
		if err := exactlyOne(tx.Exec("DELETE FROM aws_sc_provisioned WHERE seq=? AND status='UNDER_CHANGE'", pp.Seq)); err != nil {
			return err
		}
		var failure map[string]string
		if stackErr != nil {
			failure = scStackFailure(stackErr)
		}
		return q.scFinishRecord(tx, recordID, "SUCCEEDED", failure, finished)
	}, &record, recordID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"RecordDetail": q.scRecordDetail(record)}, nil
}

func (q *request) scDescribeProvisioned() (map[string]any, error) {
	if err := scOneOf(q.input, "Id", "Name", true); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	pp, err := q.scFindProvisioned(q.e.store.db, scString(q.input, "Id"), scString(q.input, "Name"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"ProvisionedProductDetail": q.scProvisionedDetail(pp), "CloudWatchDashboards": []any{}}, nil
}

func (q *request) scScanProvisioned() (map[string]any, error) {
	level := "User"
	if filter, sent := q.input["AccessLevelFilter"].(map[string]any); sent {
		level = scString(filter, "Key")
		if level != "Account" && level != "User" || scString(filter, "Value") != "self" {
			return nil, Failure("InvalidParametersException", "AccessLevelFilter supports Key Account or User with Value self.")
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	size, after, err := q.scPage(level)
	if err != nil {
		return nil, err
	}
	owner := q.principal
	if level == "Account" {
		owner = ""
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+scProvisionedColumns+" FROM aws_sc_provisioned WHERE region=? AND (?='' OR owner=?) AND seq>? ORDER BY seq LIMIT ?", q.region, owner, owner, after, size+1)
	if err != nil {
		return nil, err
	}
	var found []scProvisioned
	for rows.Next() {
		p, err := scScanProvisioned(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		found = append(found, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out, details := map[string]any{}, []any{}
	for i, p := range found {
		if i == size {
			q.scNextToken(out, level, true, found[i-1].Seq)
			break
		}
		details = append(details, q.scProvisionedDetail(p))
	}
	out["ProvisionedProducts"] = details
	return out, nil
}

func (q *request) scDescribeRecord() (map[string]any, error) {
	if token, _ := q.input["PageToken"].(string); token != "" {
		return nil, Failure("InvalidParametersException", "The page token is not valid: records carry no outputs to page through.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	record, err := q.scRecordByID(q.e.store.db, scString(q.input, "Id"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"RecordDetail": q.scRecordDetail(record), "RecordOutputs": []any{}}, nil
}
