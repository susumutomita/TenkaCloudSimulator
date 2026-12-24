package catalog

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// Amazon Inspector scans the functions of the simulator's own Lambda with
// Lambda standard scanning, and nothing else. A row of kind scanning exists
// while the scan type is enabled in a Region. Then every ListCoverage and
// ListFindings first brings coverage and findings up to date with the functions
// as they are, so an answer never rests on an older state.

const (
	inspectorModel  = "inspector2"
	inspectorLambda = "LAMBDA"

	// https://docs.aws.amazon.com/inspector/latest/user/findings-understanding.html
	inspectorReopen           = 7 * 24 * time.Hour
	inspectorRemediated       = 30 * 24 * time.Hour
	inspectorIneligible       = 3 * 24 * time.Hour
	inspectorNoFile           = "Lambda standard scanning is enabled, but the operator supplied no vulnerability file (--inspector-vulnerability-file). Functions wait for their initial scan and nothing is found."
	inspectorEnabled          = "Lambda standard scanning is enabled."
	inspectorDisabled         = "This scan type is not enabled. The simulator can enable Lambda standard scanning (LAMBDA) only."
	inspectorOtherAccount     = "The simulator has one account and no Amazon Inspector member accounts."
	inspectorExclusionTag     = "InspectorExclusion"
	inspectorExclusionTagText = "LambdaStandardScanning"
)

// inspectorScanning is the enabled scan type of a Region. It is no resource of
// the service, so the specification does not list it.
var inspectorScanning = &Resource{Kind: "scanning", ARN: "arn:{partition}:inspector2:{region}:{account}:scanning/{id}", Limit: 1}

// inspectorScanTypes maps the members of ResourceStatus and ResourceState onto
// the scan types of the requests.
var inspectorScanTypes = map[string]string{"ec2": "EC2", "ecr": "ECR", "lambda": inspectorLambda, "lambdaCode": "LAMBDA_CODE", "codeRepository": "CODE_REPOSITORY"}

// InspectorFunction is one function of the simulator's own Lambda.
type InspectorFunction struct {
	Name, ARN, Role string
	// Runtime is the Amazon Inspector name of the function's runtime.
	Runtime, CodeSHA256 string
	Modified            time.Time
	Tags                map[string]string
	Code                []byte
}

// inspectorScanners refuses, by name, the scan types that have no local scanner.
func inspectorScanners(input map[string]any) error {
	types := input["resourceTypes"].([]any)
	if len(types) == 0 {
		return invalid("resourceTypes must name at least one scan type.")
	}
	for _, scan := range types {
		if scan != inspectorLambda {
			return invalid("The simulator cannot scan %s. Only Lambda standard scanning (LAMBDA) of the functions in the simulator's own Lambda exists; nothing was enabled.", scan)
		}
	}
	return nil
}

// inspectorTaggable limits the tag operations to filters: coverage and findings
// are rows as well, but Amazon Inspector has no tags for them.
func inspectorTaggable(input map[string]any) error {
	if arn := dataText(input["resourceArn"]); !strings.Contains(arn, ":owner/") {
		return invalid("%s is not the ARN of a filter, the only Amazon Inspector resource that the simulator can tag.", arn)
	}
	return nil
}

// inspectorAccounts answers an account operation with the scan state of the
// simulator's account, and names every other account of the request as failed.
func inspectorAccounts(change func(q *request, tx *sql.Tx) error, describe func(q *request, enabled bool) map[string]any) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		if err := q.rejectUnconsumed(map[string]bool{"accountIds": true, "resourceTypes": true, "clientToken": true}); err != nil {
			return nil, err
		}
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		ids, _ := q.input["accountIds"].([]any)
		if len(ids) == 0 {
			ids = []any{q.e.cfg.Account}
		}
		accounts, failed := []any{}, []any{}
		err := q.commit(func(tx *sql.Tx) error {
			for i, id := range ids {
				if slices.Contains(ids[:i], id) {
					continue
				}
				if id != q.e.cfg.Account {
					failed = append(failed, map[string]any{"accountId": id, "errorCode": "ACCESS_DENIED", "errorMessage": inspectorOtherAccount})
					continue
				}
				if change != nil {
					if err := change(q, tx); err != nil {
						return err
					}
				}
				enabled, err := q.inspectorEnabled(tx)
				if err != nil {
					return err
				}
				account := describe(q, enabled)
				account["accountId"] = id
				accounts = append(accounts, account)
			}
			return nil
		})
		return map[string]any{"accounts": accounts, "failedAccounts": failed}, err
	}
}

func inspectorStatus(q *request, enabled bool) map[string]any {
	status := map[string]any{}
	for member, scan := range inspectorScanTypes {
		status[member] = inspectorStatusOf(enabled && scan == inspectorLambda)
	}
	return map[string]any{"status": inspectorStatusOf(enabled), "resourceStatus": status}
}

func inspectorStatusOf(enabled bool) string {
	if enabled {
		return "ENABLED"
	}
	return "DISABLED"
}

// inspectorState describes the scan state. State requires an error code, and
// the official ErrorCode has no value for a state without an error, so the
// message says what the state is.
func inspectorState(q *request, enabled bool) map[string]any {
	state := func(enabled bool) map[string]any {
		out := map[string]any{"status": inspectorStatusOf(enabled), "errorCode": "RESOURCE_NOT_FOUND", "errorMessage": inspectorDisabled}
		if enabled {
			out["errorCode"], out["errorMessage"] = "ALREADY_ENABLED", inspectorEnabled
			if q.e.cfg.InspectorVulnerabilities == nil {
				out["errorMessage"] = inspectorNoFile
			}
		}
		return out
	}
	scans := map[string]any{}
	for member, scan := range inspectorScanTypes {
		scans[member] = state(enabled && scan == inspectorLambda)
	}
	return map[string]any{"state": state(enabled), "resourceState": scans}
}

func (q *request) inspectorEnabled(tx *sql.Tx) (bool, error) {
	n, err := countKind(tx, inspectorModel, q.region, inspectorScanning.Kind, "")
	return n != 0, err
}

func inspectorEnable(q *request, tx *sql.Tx) error {
	enabled, err := q.inspectorEnabled(tx)
	if err != nil || enabled {
		return err
	}
	if err := insertNewResource(tx, inspectorScanning, &row{Service: inspectorModel, Region: q.region, Kind: inspectorScanning.Kind, ID: inspectorLambda, Name: inspectorLambda,
		ARN: q.formatARN(inspectorScanning, inspectorLambda, inspectorLambda, nil), Document: map[string]any{}, Tags: map[string]string{}}, nil); err != nil {
		return err
	}
	return q.inspectorScan(tx)
}

// inspectorDisable turns the only scan type off when the request names it or
// names none. That deactivates Amazon Inspector in the Region, which deletes
// its filters and findings as well.
func inspectorDisable(q *request, tx *sql.Tx) error {
	types, _ := q.input["resourceTypes"].([]any)
	enabled, err := q.inspectorEnabled(tx)
	if err != nil || !enabled || len(types) != 0 && !slices.Contains(types, any(inspectorLambda)) {
		return err
	}
	kinds := []string{inspectorScanning.Kind}
	for _, res := range q.b.spec.Resources {
		kinds = append(kinds, res.Kind)
	}
	return deleteChildren(tx, inspectorModel, q.region, "", kinds)
}

// inspectorObserved serves a list after a scan of what changed.
func inspectorObserved(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if err := q.commit(q.inspectorScan); err != nil {
		return nil, err
	}
	return q.executeKind()
}

// inspectorScan brings the coverage and findings of an enabled Region up to date
// with its functions, the operator's file, the filters and the clock.
func (q *request) inspectorScan(tx *sql.Tx) error {
	enabled, err := q.inspectorEnabled(tx)
	if err != nil || !enabled {
		return err
	}
	var functions []InspectorFunction
	if q.e.cfg.InspectorFunctions != nil {
		if functions, err = q.e.cfg.InspectorFunctions(q.ctx, tx, q.region); err != nil {
			return err
		}
	}
	covered, err := list(tx, inspectorModel, q.region, "coverage", "")
	if err != nil {
		return err
	}
	findings, err := list(tx, inspectorModel, q.region, "finding", "")
	if err != nil {
		return err
	}
	// The latest finding of each function and vulnerability.
	latest := map[string]row{}
	for _, r := range findings {
		if r.Document["status"] == "CLOSED" && !q.now().Before(gsTime(r.Document, "deletedAt")) {
			if err := deleteRow(tx, r); err != nil {
				return err
			}
			continue
		}
		latest[r.Name] = r
	}
	coverage, gone := map[string]*row{}, false
	for i, r := range covered {
		if slices.ContainsFunc(functions, func(f InspectorFunction) bool { return f.Name == r.ID }) {
			coverage[r.ID] = &covered[i]
			continue
		}
		gone = true
		if err := deleteRow(tx, r); err != nil {
			return err
		}
		if err := q.inspectorRecord(tx, r.ID, latest, nil, inspectorIneligible); err != nil {
			return err
		}
	}
	for _, f := range functions {
		if err := q.inspectorScanFunction(tx, f, coverage[f.Name], latest); err != nil {
			return err
		}
	}
	suppressed, err := q.inspectorSuppress(tx)
	if err != nil || !gone && !suppressed {
		return err
	}
	return withinBudget(tx)
}

// inspectorScanFunction scans a function unless it, its tags and the operator's
// file are what the last scan saw.
func (q *request) inspectorScanFunction(tx *sql.Tx, f InspectorFunction, covered *row, latest map[string]row) error {
	data := q.e.cfg.InspectorVulnerabilities
	seen := map[string]any{"code": f.CodeSHA256, "modified": f.Modified, "role": f.Role, "tags": f.Tags}
	if data != nil {
		seen["file"] = data.digest
	}
	evidence := fingerprint(seen)
	if covered != nil && covered.Document["evidence"] == evidence {
		return nil
	}
	details := map[string]any{"functionName": f.Name, "functionTags": tagDocument(f.Tags), "layers": []any{}, "runtime": f.Runtime}
	document := map[string]any{"accountId": q.e.cfg.Account, "resourceId": f.ARN + ":$LATEST", "resourceType": "AWS_LAMBDA_FUNCTION", "scanType": "PACKAGE",
		"resourceMetadata": map[string]any{"lambdaFunction": details}, "evidence": evidence}
	var scanned any
	if covered != nil {
		scanned = covered.Document["lastScannedAt"]
	}
	status := func(code, reason string, at any) {
		document["scanStatus"] = map[string]any{"statusCode": code, "reason": reason}
		if delete(document, "lastScannedAt"); at != nil {
			document["lastScannedAt"] = at
		}
	}
	save := func() error {
		if covered != nil {
			r := *covered
			r.Document = document
			return updateRow(tx, r)
		}
		return insertNewResource(tx, q.b.spec.resource("coverage"), &row{Service: inspectorModel, Region: q.region, Kind: "coverage", ID: f.Name, Name: f.Name,
			ARN: dataText(document["resourceId"]), Document: document, Tags: map[string]string{}}, nil)
	}
	scan := func() error {
		packages, err := inspectorPackages(f.Code)
		switch {
		case f.Tags[inspectorExclusionTag] == inspectorExclusionTagText:
			status("INACTIVE", "EXCLUDED_BY_TAG", scanned)
			err = q.inspectorRecord(tx, f.Name, latest, nil, inspectorIneligible)
		case err != nil:
			status("INACTIVE", "UNSUPPORTED_CODE_ARTIFACTS", scanned)
			err = q.inspectorRecord(tx, f.Name, latest, nil, inspectorIneligible)
		case data == nil:
			status("INACTIVE", "PENDING_INITIAL_SCAN", scanned)
		default:
			status("ACTIVE", "SUCCESSFUL", q.now().Format(time.RFC3339Nano))
			found := data.match(packages)
			for _, finding := range found {
				finding["awsAccountId"] = q.e.cfg.Account
				finding["resources"] = []any{map[string]any{"type": "AWS_LAMBDA_FUNCTION", "id": f.ARN + ":$LATEST", "partition": "aws", "region": q.region, "tags": tagDocument(f.Tags),
					"details": map[string]any{"awsLambdaFunction": map[string]any{"functionName": f.Name, "runtime": f.Runtime, "codeSha256": f.CodeSHA256, "version": "$LATEST",
						"executionRoleArn": f.Role, "packageType": "ZIP", "lastModifiedAt": f.Modified.UTC().Format(time.RFC3339Nano)}}}}
			}
			err = q.inspectorRecord(tx, f.Name, latest, found, inspectorRemediated)
		}
		if err != nil {
			return err
		}
		return save()
	}
	if _, err := tx.Exec("SAVEPOINT inspector_function"); err != nil {
		return err
	}
	err := scan()
	if full := (*fault)(nil); errors.As(err, &full) && full.kind == "limit" {
		// A result that the simulator cannot store is not a completed scan. The
		// next list tries again.
		if _, err := tx.Exec("ROLLBACK TO inspector_function"); err != nil {
			return err
		}
		status("INACTIVE", "INTERNAL_ERROR", scanned)
		delete(document, "evidence")
		delete(details, "functionTags")
		err = save()
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec("RELEASE inspector_function")
	return err
}

func tagDocument(tags map[string]string) map[string]any {
	out := map[string]any{}
	for key, value := range tags {
		out[key] = value
	}
	return out
}

// inspectorRecord makes the findings of a function those of its latest scan:
// found findings are open, all others are closed and kept for the given time.
// The caller checks the catalog's budget once after it.
func (q *request) inspectorRecord(tx *sql.Tx, function string, latest map[string]row, found []map[string]any, keep time.Duration) error {
	res, now := q.b.spec.resource("finding"), q.now()
	stamp := now.Format(time.RFC3339Nano)
	open := map[string]bool{}
	for _, document := range found {
		name := function + " " + dataText(lookupPath(document, "packageVulnerabilityDetails.vulnerabilityId"))
		open[name] = true
		document["status"], document["firstObservedAt"], document["lastObservedAt"], document["updatedAt"] = "ACTIVE", stamp, stamp, stamp
		r, known := latest[name]
		if known && (r.Document["status"] != "CLOSED" || now.Sub(gsTime(r.Document, "updatedAt")) <= inspectorReopen) {
			document["firstObservedAt"], document["findingArn"] = r.Document["firstObservedAt"], r.ARN
			r.Document = document
			if err := updateUnchecked(tx, r); err != nil {
				return err
			}
			continue
		}
		id, err := newID(res.ID, "")
		if err != nil {
			return err
		}
		r = row{Service: inspectorModel, Region: q.region, Kind: res.Kind, ID: id, Name: name, ARN: q.formatARN(res, id, name, nil), Document: document, Tags: map[string]string{}}
		document["findingArn"] = r.ARN
		if err := admitNewResource(tx, res, &r, nil); err != nil {
			return err
		}
		if err := insertUnchecked(tx, r); err != nil {
			return err
		}
	}
	for name, r := range latest {
		if owner, _, _ := strings.Cut(name, " "); owner != function || open[name] || r.Document["status"] == "CLOSED" {
			continue
		}
		r.Document["status"], r.Document["updatedAt"], r.Document["deletedAt"] = "CLOSED", stamp, now.Add(keep).Format(time.RFC3339Nano)
		if err := updateUnchecked(tx, r); err != nil {
			return err
		}
	}
	return nil
}

// inspectorSuppress suppresses exactly the open findings that a SUPPRESS filter
// matches now, and reports whether that changed a finding.
func (q *request) inspectorSuppress(tx *sql.Tx) (changed bool, err error) {
	filters, err := list(tx, inspectorModel, q.region, "filter", "")
	if err != nil {
		return false, err
	}
	findings, err := list(tx, inspectorModel, q.region, "finding", "")
	if err != nil {
		return false, err
	}
	for _, r := range findings {
		before := r.Document["status"]
		if before == "CLOSED" {
			continue
		}
		r.Document["status"] = "ACTIVE"
		if slices.ContainsFunc(filters, func(filter row) bool {
			return filter.Document["action"] == "SUPPRESS" && inspectorMatches(filter.Document["criteria"], r.Document, inspectorFindingPaths)
		}) {
			r.Document["status"] = "SUPPRESSED"
		}
		if r.Document["status"] == before {
			continue
		}
		r.Document["updatedAt"] = q.now().Format(time.RFC3339Nano)
		if err := updateUnchecked(tx, r); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// The criteria of a request and of a stored filter, and where a covered
// function or its findings hold the value. An attribute without a path (for
// example ec2InstanceVpcId) has no value there, so no criterion that asks for
// one matches.
var (
	inspectorFindingPaths = map[string]string{
		"findingArn": "findingArn", "awsAccountId": "awsAccountId", "findingType": "type", "severity": "severity", "findingStatus": "status", "title": "title", "fixAvailable": "fixAvailable",
		"firstObservedAt": "firstObservedAt", "lastObservedAt": "lastObservedAt", "updatedAt": "updatedAt",
		"resourceType": "resources[].type", "resourceId": "resources[].id", "resourceTags": "resources[].tags",
		"vulnerabilityId": "packageVulnerabilityDetails.vulnerabilityId", "vulnerabilitySource": "packageVulnerabilityDetails.source", "vulnerablePackages": "packageVulnerabilityDetails.vulnerablePackages[]",
		"lambdaFunctionName": "resources[].details.awsLambdaFunction.functionName", "lambdaFunctionRuntime": "resources[].details.awsLambdaFunction.runtime",
		"lambdaFunctionLastModifiedAt": "resources[].details.awsLambdaFunction.lastModifiedAt", "lambdaFunctionExecutionRoleArn": "resources[].details.awsLambdaFunction.executionRoleArn",
	}
	inspectorCoveragePaths = map[string]string{
		"accountId": "accountId", "resourceId": "resourceId", "resourceType": "resourceType", "scanType": "scanType", "lastScannedAt": "lastScannedAt",
		"scanStatusCode": "scanStatus.statusCode", "scanStatusReason": "scanStatus.reason", "lambdaFunctionName": "resourceMetadata.lambdaFunction.functionName",
		"lambdaFunctionRuntime": "resourceMetadata.lambdaFunction.runtime", "lambdaFunctionTags": "resourceMetadata.lambdaFunction.functionTags",
	}
	inspectorPackagePaths = map[string]string{"name": "name", "version": "version", "epoch": "epoch", "filePath": "filePath"}
)

func inspectorSelected(paths map[string]string) func(input, document map[string]any) bool {
	return func(input, document map[string]any) bool {
		return inspectorMatches(stored(input["filterCriteria"]), document, paths)
	}
}

// inspectorMatches reports whether a document meets every attribute of the
// criteria: none of its NOT_EQUALS values, and one of its other values if it
// has any. A package criterion is met by one package that meets all its parts.
func inspectorMatches(criteria any, document map[string]any, paths map[string]string) bool {
	attributes, _ := criteria.(map[string]any)
	for attribute, raw := range attributes {
		values := refItems(document, paths[attribute])
		wanted, met := false, false
		conditions, listed := raw.([]any)
		if !listed {
			conditions = []any{raw}
		}
		for _, item := range conditions {
			condition, _ := item.(map[string]any)
			holds := slices.ContainsFunc(values, func(value any) bool { return inspectorHolds(condition, value) })
			if condition["comparison"] == "NOT_EQUALS" {
				if holds {
					return false
				}
				continue
			}
			wanted, met = true, met || holds
		}
		if wanted && !met {
			return false
		}
	}
	return true
}

// inspectorHolds compares one value with one condition. For NOT_EQUALS it
// reports equality.
func inspectorHolds(condition map[string]any, value any) bool {
	switch v := value.(type) {
	case string:
		if comparison := condition["comparison"]; comparison == "PREFIX" {
			return strings.HasPrefix(v, dataText(condition["value"]))
		} else if comparison != nil {
			return v == condition["value"]
		}
		at := gsTime(map[string]any{"at": v}, "at")
		_, from := condition["startInclusive"]
		_, to := condition["endInclusive"]
		return !(from && at.Before(gsTime(condition, "startInclusive")) || to && at.After(gsTime(condition, "endInclusive")))
	case map[string]any:
		if key, tagged := condition["key"].(string); tagged {
			held, ok := v[key]
			want, given := condition["value"]
			return ok && (!given || held == want)
		}
		return inspectorMatches(condition, v, inspectorPackagePaths)
	default:
		number, ok := Number(value)
		lower, from := Number(condition["lowerInclusive"])
		upper, to := Number(condition["upperInclusive"])
		return ok && !(from && number < lower || to && number > upper)
	}
}
