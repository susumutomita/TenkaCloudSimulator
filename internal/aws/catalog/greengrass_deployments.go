package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
)

// greengrassOperation serves the bound deployment, core device,
// connectivity information and tag operations.
func greengrassOperation(q *request) (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "CreateDeployment":
		out, err = q.ggCreateDeployment()
	case "GetDeployment":
		out, err = q.ggGetDeployment()
	case "ListDeployments":
		out, err = q.ggListDeployments()
	case "CancelDeployment", "DeleteDeployment":
		out, err = q.ggEndDeployment()
	case "ListCoreDevices", "GetCoreDevice", "DeleteCoreDevice":
		out, err = q.ggCoreDevice()
	case "GetConnectivityInfo", "UpdateConnectivityInfo":
		out, err = q.ggConnectivity()
	case "TagResource", "UntagResource", "ListTagsForResource":
		out, err = q.ggTagOperation()
	default:
		err = errors.New("unbound AWS IoT Greengrass operation")
	}
	if err != nil {
		return nil, err
	}
	return q.ggProject(out)
}

// ggIoTTarget splits arn:aws:iot:<region>:<account>:thing/<name> or
// thinggroup/<name>; the model pattern has already matched the form.
func (q *request) ggIoTTarget(arn string) (kind string, local bool) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return "", false
	}
	kind = "thing"
	if strings.HasPrefix(parts[5], "thinggroup/") {
		kind = "thingGroup"
	}
	return kind, parts[1] == "aws" && parts[3] == q.region && parts[4] == q.e.cfg.Account
}

// ggCheckComponents validates what the deployment stores and later returns:
// merge is a serialized JSON object, reset holds JSON pointers.
func ggCheckComponents(components map[string]any) error {
	for name, raw := range components {
		if err := ggText("A component name", name); err != nil {
			return err
		}
		spec, _ := raw.(map[string]any)
		update, _ := spec["configurationUpdate"].(map[string]any)
		if merge, ok := update["merge"].(string); ok {
			decoder := json.NewDecoder(strings.NewReader(merge))
			var value any
			err := decoder.Decode(&value)
			_, isObject := value.(map[string]any)
			if err != nil || !isObject {
				return invalid("components.%s.configurationUpdate.merge must be a serialized JSON object.", name)
			}
			if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
				return invalid("components.%s.configurationUpdate.merge must hold exactly one JSON object.", name)
			}
		}
		reset, _ := update["reset"].([]any)
		for _, item := range reset {
			if !ggJSONPointer(item.(string)) {
				return invalid("components.%s.configurationUpdate.reset entries must be JSON pointers such as /path/to/key.", name)
			}
		}
		runWith, _ := spec["runWith"].(map[string]any)
		for _, member := range []string{"posixUser", "windowsUser"} {
			if text, ok := runWith[member].(string); ok {
				if err := ggText("runWith."+member, text); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ggJSONPointer applies RFC 6901: empty, or slash-separated tokens whose
// tildes are escaped as ~0 or ~1.
func ggJSONPointer(text string) bool {
	if text == "" {
		return true
	}
	if !strings.HasPrefix(text, "/") {
		return false
	}
	for i := 0; i < len(text); i++ {
		if text[i] == '~' && (i+1 >= len(text) || text[i+1] != '0' && text[i+1] != '1') {
			return false
		}
	}
	return ggText("A reset path", text) == nil
}

// ggDecimals reports whether v has at most n digits after the decimal point.
func ggDecimals(v float64, n int) bool {
	scaled := v * math.Pow10(n)
	return math.Abs(scaled-math.Round(scaled)) < 1e-6
}

// ggCheckJob applies the documented rules of the job configuration that the
// model's ranges do not express.
func ggCheckJob(job map[string]any) error {
	if minutes, ok := Number(lookupPath(job, "timeoutConfig.inProgressTimeoutInMinutes")); ok && (minutes < 1 || minutes > 10080) {
		return invalid("iotJobConfiguration.timeoutConfig.inProgressTimeoutInMinutes must be between 1 and 10080 (7 days).")
	}
	if factor, ok := Number(lookupPath(job, "jobExecutionsRolloutConfig.exponentialRate.incrementFactor")); ok && !ggDecimals(factor, 1) {
		return invalid("incrementFactor supports at most one digit after the decimal point.")
	}
	criteria, _ := lookupPath(job, "abortConfig.criteriaList").([]any)
	for _, item := range criteria {
		criterion, _ := item.(map[string]any)
		if threshold, ok := Number(criterion["thresholdPercentage"]); ok && !ggDecimals(threshold, 2) {
			return invalid("thresholdPercentage supports at most two digits after the decimal point.")
		}
	}
	return nil
}

func (q *request) ggCreateDeployment() (map[string]any, error) {
	if _, ok := q.input["parentTargetArn"]; ok {
		return nil, invalid("Subdeployments (parentTargetArn) are not supported by the simulator.")
	}
	target, _ := q.input["targetArn"].(string)
	if err := ggText("targetArn", target); err != nil {
		return nil, err
	}
	name, hasName := q.input["deploymentName"].(string)
	if err := ggText("deploymentName", name); err != nil {
		return nil, err
	}
	components, _ := q.input["components"].(map[string]any)
	if components == nil {
		components = map[string]any{}
	}
	if err := ggCheckComponents(components); err != nil {
		return nil, err
	}
	job, hasJob := q.input["iotJobConfiguration"].(map[string]any)
	if err := ggCheckJob(job); err != nil {
		return nil, err
	}
	rawTags, _ := q.input["tags"].(map[string]any)
	tags, err := ggTags(rawTags)
	if err != nil {
		return nil, err
	}
	// The service authorization reference lists no resource type for CreateDeployment.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id, err := ggNewID()
	if err != nil {
		return nil, err
	}
	// The service authorization reference lists greengrass:TagResource as an
	// action CreateDeployment authorizes when the deployment carries tags.
	if len(tags) > 0 {
		if err := q.authorizeAction("greengrass:TagResource", q.ggDeploymentARN(id)); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.ggWrite(func(tx *sql.Tx) error {
		if cached, replay, err := q.ggReplay(tx); err != nil || replay {
			out = cached
			return err
		}
		kind, local := q.ggIoTTarget(target)
		r, err := findARN(tx, "iot", target)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (!local || r.Kind != kind || r.Region != q.region) {
			return ggFault("notfound", kind, target, "The AWS IoT %s %s does not exist in this Region.", kind, target)
		}
		if err != nil {
			return err
		}
		for component, raw := range components {
			version, _ := raw.(map[string]any)["componentVersion"].(string)
			var one int
			err := tx.QueryRowContext(q.ctx, "SELECT 1 FROM aws_gg_component_versions WHERE region=? AND name=? AND version=?", q.region, component, version).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				arn := q.ggVersionARN(component, version)
				return ggFault("notfound", ggResourceVersion, arn, "The component version %s does not exist; only private components can be deployed.", arn)
			}
			if err != nil {
				return err
			}
		}
		var count int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_gg_deployments WHERE region=?", q.region).Scan(&count); err != nil {
			return err
		}
		if count >= ggDeploymentLimit {
			return ggQuota("simulator-deployments-per-region", "The simulator keeps at most %d deployments per Region; delete canceled deployments first.", ggDeploymentLimit)
		}
		// One deployment per target is active: the previous revision cancels.
		if _, err := tx.ExecContext(q.ctx, "UPDATE aws_gg_deployments SET status='CANCELED' WHERE region=? AND target=? AND status='ACTIVE'", q.region, target); err != nil {
			return err
		}
		var revision int64
		if err := tx.QueryRowContext(q.ctx, "INSERT INTO aws_gg_targets VALUES(?,?,1) ON CONFLICT(region,target) DO UPDATE SET revisions=revisions+1 RETURNING revisions", q.region, target).Scan(&revision); err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		var storedName, policies, jobText any
		if hasName {
			storedName = name
		}
		if p, ok := q.input["deploymentPolicies"]; ok {
			policies = ggJSON(p)
		}
		if hasJob {
			jobText = ggJSON(job)
		}
		if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_gg_deployments VALUES(?,?,?,?,?,?,'ACTIVE',?,?,?,?,?)", q.region, id, seq, target, revision,
			storedName, ggJSON(components), policies, jobText, ggJSON(tags), q.now().UnixMilli()); err != nil {
			return err
		}
		out = map[string]any{"deploymentId": id}
		return q.ggRemember(tx, out)
	})
	return out, err
}

type ggDeployment struct {
	id, target, status, components, tags string
	name, policies, job                  sql.NullString
	seq, revision, created               int64
	latest                               bool
}

const ggDeploymentColumns = "id,target,revision,name,status,components,policies,job,tags,created_ms,seq," +
	"seq=(SELECT max(seq) FROM aws_gg_deployments e WHERE e.region=d.region AND e.target=d.target)"

func ggScanDeployment(s scanner) (ggDeployment, error) {
	var d ggDeployment
	err := s.Scan(&d.id, &d.target, &d.revision, &d.name, &d.status, &d.components, &d.policies, &d.job, &d.tags, &d.created, &d.seq, &d.latest)
	return d, err
}

func (q *request) ggReadDeployment(db querier, id string) (ggDeployment, error) {
	d, err := ggScanDeployment(db.QueryRow("SELECT "+ggDeploymentColumns+" FROM aws_gg_deployments d WHERE region=? AND id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return d, ggFault("notfound", ggResourceDeploy, id, "The deployment %s does not exist.", id)
	}
	return d, err
}

func (d ggDeployment) summary() map[string]any {
	out := map[string]any{"targetArn": d.target, "revisionId": strconv.FormatInt(d.revision, 10), "deploymentId": d.id,
		"creationTimestamp": ggTime(d.created), "deploymentStatus": d.status, "isLatestForTarget": d.latest}
	if d.name.Valid && d.name.String != "" {
		out["deploymentName"] = d.name.String
	}
	return out
}

// ggPolicies returns the stored deployment policies with the documented
// defaults for every member the caller omitted.
func ggPolicies(text sql.NullString) (map[string]any, error) {
	policies := map[string]any{}
	if text.Valid {
		if err := ggDecode(text.String, &policies); err != nil {
			return nil, err
		}
	}
	if _, ok := policies["failureHandlingPolicy"]; !ok {
		policies["failureHandlingPolicy"] = "ROLLBACK"
	}
	defaults := map[string]map[string]any{
		"componentUpdatePolicy":         {"timeoutInSeconds": json.Number("60"), "action": "NOTIFY_COMPONENTS"},
		"configurationValidationPolicy": {"timeoutInSeconds": json.Number("30")},
	}
	for member, values := range defaults {
		object, _ := policies[member].(map[string]any)
		if object == nil {
			object = map[string]any{}
		}
		for key, value := range values {
			if _, ok := object[key]; !ok {
				object[key] = value
			}
		}
		policies[member] = object
	}
	return policies, nil
}

func (q *request) ggGetDeployment() (map[string]any, error) {
	id, _ := q.input["deploymentId"].(string)
	if err := q.authorize(q.ggDeploymentARN(id)); err != nil {
		return nil, err
	}
	d, err := q.ggReadDeployment(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	out := d.summary()
	components, tags := map[string]any{}, map[string]any{}
	if err := ggDecode(d.components, &components); err != nil {
		return nil, err
	}
	if err := ggDecode(d.tags, &tags); err != nil {
		return nil, err
	}
	policies, err := ggPolicies(d.policies)
	if err != nil {
		return nil, err
	}
	out["components"], out["tags"], out["deploymentPolicies"] = components, tags, policies
	if d.job.Valid {
		job := map[string]any{}
		if err := ggDecode(d.job.String, &job); err != nil {
			return nil, err
		}
		out["iotJobConfiguration"] = job
	}
	return out, nil
}

func (q *request) ggListDeployments() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	target, _ := q.input["targetArn"].(string)
	history, _ := q.input["historyFilter"].(string)
	if history == "" {
		history = "LATEST_ONLY"
	}
	parent, _ := q.input["parentTargetArn"].(string)
	scope := ggJSON([]string{target, history, parent})
	after, err := q.ggAfter(scope)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"deployments": []any{}}
	if parent != "" {
		// No subdeployment can be created, so none has this parent.
		return out, nil
	}
	limit := q.ggPageSize()
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+ggDeploymentColumns+" FROM aws_gg_deployments d WHERE region=? AND (?='' OR target=?) AND seq>? ORDER BY seq", q.region, target, target, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		d, err := ggScanDeployment(rows)
		if err != nil {
			return nil, err
		}
		if history == "LATEST_ONLY" && !d.latest {
			continue
		}
		if len(items) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, items[limit-1].(map[string]any)["seq"].(int64))
			break
		}
		item := d.summary()
		item["seq"] = d.seq
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, item := range items {
		delete(item.(map[string]any), "seq")
	}
	out["deployments"] = items
	return out, nil
}

// ggEndDeployment cancels an active deployment or deletes one that is no
// longer active ("To delete an active deployment, you must first cancel it").
func (q *request) ggEndDeployment() (map[string]any, error) {
	id, _ := q.input["deploymentId"].(string)
	if err := q.authorize(q.ggDeploymentARN(id)); err != nil {
		return nil, err
	}
	err := q.ggWrite(func(tx *sql.Tx) error {
		d, err := q.ggReadDeployment(tx, id)
		if err != nil {
			return err
		}
		if q.op.Name == "CancelDeployment" {
			if d.status != "ACTIVE" {
				return ggFault("conflict", ggResourceDeploy, id, "The deployment %s is %s; only an active deployment can be canceled.", id, d.status)
			}
			return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_gg_deployments SET status='CANCELED' WHERE region=? AND id=? AND status='ACTIVE'", q.region, id))
		}
		if d.status == "ACTIVE" {
			return ggFault("conflict", ggResourceDeploy, id, "The deployment %s is active; cancel it before deleting it.", id)
		}
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_gg_deployments WHERE region=? AND id=? AND status<>'ACTIVE'", q.region, id))
	})
	return map[string]any{}, err
}

// ggCoreDevice serves the core device reads. A core device is created only
// by the Greengrass nucleus running on a device, which the simulator does
// not run, so none exists.
func (q *request) ggCoreDevice() (map[string]any, error) {
	if q.op.Name == "ListCoreDevices" {
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		if _, ok := q.input["nextToken"]; ok {
			return nil, &fault{kind: "token", message: "The nextToken is not valid for this request."}
		}
		return map[string]any{"coreDevices": []any{}}, nil
	}
	thing, _ := q.input["coreDeviceThingName"].(string)
	if err := ggThingName(thing); err != nil {
		return nil, err
	}
	if err := q.authorize(q.ggCoreDeviceARN(thing)); err != nil {
		return nil, err
	}
	return nil, ggFault("notfound", ggResourceCore, thing, "The core device %s does not exist: only the Greengrass nucleus on a device registers one.", thing)
}

func (q *request) ggConnectivity() (map[string]any, error) {
	thing, _ := q.input["thingName"].(string)
	if err := ggThingName(thing); err != nil {
		return nil, err
	}
	info, _ := q.input["connectivityInfo"].([]any)
	for _, item := range info {
		entry, _ := item.(map[string]any)
		for _, member := range []string{"id", "hostAddress", "metadata"} {
			if text, ok := entry[member].(string); ok {
				if err := ggText("connectivityInfo."+member, text); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := q.authorize(q.ggConnectivityARN(thing)); err != nil {
		return nil, err
	}
	if q.op.Name == "GetConnectivityInfo" {
		var text string
		err := q.e.store.db.QueryRowContext(q.ctx, "SELECT info FROM aws_gg_connectivity WHERE region=? AND thing=?", q.region, thing).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return map[string]any{}, nil
		}
		if err != nil {
			return nil, err
		}
		var stored []any
		if err := ggDecode(text, &stored); err != nil {
			return nil, err
		}
		return map[string]any{"connectivityInfo": stored}, nil
	}
	version, err := ggNewID()
	if err != nil {
		return nil, err
	}
	if info == nil {
		info = []any{}
	}
	err = q.ggWrite(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(q.ctx, "INSERT INTO aws_gg_connectivity VALUES(?,?,?,?) ON CONFLICT(region,thing) DO UPDATE SET info=excluded.info, version=excluded.version",
			q.region, thing, ggJSON(info), version)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"version": version}, nil
}

// ggTagOperation tags components, component versions and deployments.
func (q *request) ggTagOperation() (map[string]any, error) {
	arn, _ := q.input["resourceArn"].(string)
	t := q.ggParse(arn)
	if t.public {
		return nil, ggPublicRefused()
	}
	if t.kind == "" {
		return nil, invalid("resourceArn must name a component, component version, deployment or core device.")
	}
	var add map[string]string
	if q.op.Name == "TagResource" {
		raw, _ := q.input["tags"].(map[string]any)
		var err error
		if add, err = ggTags(raw); err != nil {
			return nil, err
		}
	}
	keys, _ := q.input["tagKeys"].([]any)
	for _, k := range keys {
		if strings.HasPrefix(strings.ToLower(k.(string)), "aws:") {
			return nil, invalid("Tag keys beginning with aws: are reserved for AWS use and cannot be removed.")
		}
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	missing := ggFault("notfound", t.kind, arn, "The resource %s does not exist.", arn)
	var table, where string
	var args []any
	switch t.kind {
	case ggResourceComponent:
		table, where, args = "aws_gg_components", "region=? AND name=?", []any{q.region, t.name}
	case ggResourceVersion:
		table, where, args = "aws_gg_component_versions", "region=? AND name=? AND version=?", []any{q.region, t.name, t.version}
	case ggResourceDeploy:
		table, where, args = "aws_gg_deployments", "region=? AND id=?", []any{q.region, t.id}
	default:
		return nil, missing
	}
	if !t.local {
		return nil, missing
	}
	out := map[string]any{}
	err := q.ggWrite(func(tx *sql.Tx) error {
		var text string
		err := tx.QueryRowContext(q.ctx, "SELECT tags FROM "+table+" WHERE "+where, args...).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return missing
		}
		if err != nil {
			return err
		}
		tags := map[string]string{}
		if err := json.Unmarshal([]byte(text), &tags); err != nil {
			return err
		}
		switch q.op.Name {
		case "ListTagsForResource":
			current := map[string]any{}
			for k, v := range tags {
				current[k] = v
			}
			out["tags"] = current
			return nil
		case "TagResource":
			for k, v := range add {
				tags[k] = v
			}
			if len(tags) > ggTagLimit {
				return invalid("A resource can have at most %d tags.", ggTagLimit)
			}
		default:
			for _, k := range keys {
				delete(tags, k.(string))
			}
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE "+table+" SET tags=? WHERE "+where, append([]any{ggJSON(tags)}, args...)...))
	})
	return out, err
}
