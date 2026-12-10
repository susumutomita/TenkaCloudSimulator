package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const lwModel = "launch-wizard"

const lwSchema = `
CREATE TABLE IF NOT EXISTS aws_lw_deployments(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL,
	id TEXT NOT NULL UNIQUE,
	name TEXT NOT NULL,
	workload TEXT NOT NULL,
	pattern TEXT NOT NULL,
	specifications TEXT NOT NULL,
	tags TEXT NOT NULL,
	status TEXT NOT NULL,
	created_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_lw_deployments_region ON aws_lw_deployments(region, seq);
CREATE TABLE IF NOT EXISTS aws_lw_events(
	deployment INTEGER NOT NULL REFERENCES aws_lw_deployments(seq) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	name TEXT NOT NULL,
	description TEXT NOT NULL,
	status TEXT NOT NULL,
	reason TEXT NOT NULL,
	at_ms INTEGER NOT NULL,
	PRIMARY KEY(deployment, seq));
`

const (
	// lwActiveDeployments is the documented "Active deployments" quota:
	// deployments with a status other than DELETED, per account and Region.
	lwActiveDeployments = 75
	// lwMaxTags is the model's Tags map maximum, applied to the stored total.
	lwMaxTags = 200
	// lwDefaultPage is the simulator's page size when maxResults is omitted;
	// the API reference states none. It equals the model maximum.
	lwDefaultPage    = 100
	lwNotProvisioned = "The simulator does not provision Launch Wizard workloads; no resources were created."
)

var (
	lwDeploymentID = regexp.MustCompile(`^[a-zA-Z0-9-]{2,128}$`)
	// The character class of the model's TagKey pattern without its lookahead.
	lwTagKey = regexp.MustCompile(`^[a-zA-Z+-=._:/]+$`)
	// Model enum DeploymentStatus; the simulator stores only FAILED.
	lwDeploymentStatuses = []string{"COMPLETED", "CREATING", "DELETE_IN_PROGRESS", "DELETE_INITIATING", "DELETE_FAILED", "DELETED", "FAILED", "IN_PROGRESS", "VALIDATING"}
	lwEventStatuses      = []string{"CANCELED", "CANCELING", "COMPLETED", "CREATED", "FAILED", "IN_PROGRESS", "PENDING", "TIMED_OUT"}
)

var launchWizard = &Service{
	Model: lwModel, Title: "AWS Launch Wizard", IAMPrefix: "launchwizard", Issues: []int{199},
	// The resource only names the deployment kind for descriptors; every
	// operation is native, so the service panel lists and changes deployments.
	Resources: []*Resource{
		{Kind: "deployment", Shape: "DeploymentData", ID: "uuid", ARN: "arn:{partition}:launchwizard:{region}:{account}:deployment/{id}",
			IDMember: "id", ARNMember: "deploymentArn", Limit: lwActiveDeployments},
	},
	Ops: []Op{
		{Name: "CreateDeployment", Kind: Native, Handle: lwHandle},
		{Name: "GetDeployment", Kind: Native, Handle: lwHandle},
		{Name: "ListDeployments", Kind: Native, Handle: lwHandle},
		{Name: "ListDeploymentEvents", Kind: Native, Handle: lwHandle},
		{Name: "DeleteDeployment", Kind: Native, Handle: lwHandle},
		{Name: "ListWorkloads", Kind: Native, Handle: lwHandle},
		{Name: "GetWorkload", Kind: Native, Handle: lwHandle},
		{Name: "ListWorkloadDeploymentPatterns", Kind: Native, Handle: lwHandle},
		{Name: "GetWorkloadDeploymentPattern", Kind: Native, Handle: lwHandle},
		{Name: "TagResource", Kind: Native, Handle: lwHandle},
		{Name: "UntagResource", Kind: Native, Handle: lwHandle},
		{Name: "ListTagsForResource", Kind: Native, Handle: lwHandle},
	},
	Bounds: []string{
		"Launch Wizard workloads and deployment patterns are an AWS-owned catalog that no operation lets a caller author, so the simulator has none of its own: they come only from a JSON file the operator names with --launchwizard-workloads-file, and every workload, pattern and specification field in it is the operator's local definition, not AWS content. The file is validated whole at start-up (a bad file stops the start), is read once and applies to every Region. Without the file ListWorkloads returns an empty list and every workload name answers ResourceNotFoundException.",
		"CreateDeployment validates the specifications against the selected pattern of the operator file and records the deployment, but never provisions anything: no EC2 instance, CloudFormation stack, resource group or software installation is made. A valid request stores the deployment with status FAILED and two events, SpecificationValidation (COMPLETED) and ResourceProvisioning (FAILED, with the reason that the simulator does not provision Launch Wizard workloads). The statuses COMPLETED, CREATING, IN_PROGRESS, VALIDATING and the DELETE_ statuses are never stored, resourceGroup is never reported, and the event names are the simulator's own because AWS documents none.",
		"Specification checks (the simulator's reading of the model and the Launch Wizard for SAP guide): every specification name must be a field of the pattern, a field with allowedValues takes only those values, and a field whose required is Yes must be present when all of its conditionals hold (Equal: the named field carries the value; NotEqual: it is absent or carries another value). The meaning of conditionals and the values of required are not documented by AWS; the file uses Yes and No. A workload or pattern whose status is not ACTIVE is refused with ValidationException. Content inside stringified JSON values is not checked, as the SAP guide says the dry run does not check it either. Specifications are stored and returned by GetDeployment as given (passwords included); whether AWS masks them is not verified.",
		"dryRun follows the API reference: after authorization and the same validation it answers DryRunOperation and stores nothing; a caller denied CreateDeployment (or TagResource for a tagged request) receives UnauthorizedOperation. Both answer HTTP 400, as the simulator's Migration Hub dry run does; the AWS status codes of these two errors are not documented.",
		"DeleteDeployment removes the deployment and its events at once, because nothing was provisioned to clean up, and answers status DELETED; GetDeployment then answers ResourceNotFoundException. This differs from AWS: AWS keeps a deleted deployment with status DELETED and counts it toward the Deployments quota of 300, whereas the simulator does not retain deleted deployments, so deletedAt is never reported, a DEPLOYMENT_STATUS filter of DELETED matches nothing and the Deployments quota of 300 cannot be reached. The Active deployments quota of 75 per Region (deployments with a status other than DELETED, endpoints and quotas page) is counted inside the write transaction and answers ResourceLimitException; and the In-progress deployments quota of 10 cannot be reached because no deployment is ever in progress. Deployment names need not be unique (no rule is documented). Deployment IDs are UUIDs (the AWS format is not documented).",
		"ListDeployments filters WORKLOAD_NAME and DEPLOYMENT_STATUS: values of one filter are joined with OR as documented, several filters with AND (the simulator's choice), a filter without a name is refused with ValidationException and one without values matches nothing. List operations default to 100 items per page (no default is documented) and their nextToken is bound to the operation, Region and filters. Tags: at most 200 per deployment (the model's map limit applied to the stored total, answering ValidationException) and tag keys must match the model's TagKey pattern ^(?!aws:)[a-zA-Z+-=._:/]+$ (its character class and the aws: refusal are applied separately because the engine cannot compile the lookahead), answering ValidationException.",
		"IAM actions follow the service authorization reference: CreateDeployment, DeleteDeployment, GetDeployment, TagResource, UntagResource and ListTagsForResource are checked on the deployment ARN (arn:aws:launchwizard:<region>:<account>:deployment/<id>); a CreateDeployment that carries tags is also checked for launchwizard:TagResource on the new deployment. ListDeployments, ListDeploymentEvents and the four workload operations have no resource type and are checked on *. Authorization comes before any lookup. Condition keys (aws:RequestTag, aws:ResourceTag, aws:TagKeys) are not evaluated. Deployments are kept per Region in the team's SQLite database and survive a restart; start-up writes no row. GetDeploymentPatternVersion, ListDeploymentPatternVersions and UpdateDeployment are absent from the pinned model and are not served.",
	},
}

// ---- state ----

type lwDeployment struct {
	seq               int64
	region, id, name  string
	workload, pattern string
	specs, tags       map[string]string
	status            string
	created           time.Time
}

const lwColumns = "seq,region,id,name,workload,pattern,specifications,tags,status,created_ms"

func lwScan(row interface{ Scan(...any) error }) (*lwDeployment, error) {
	var d lwDeployment
	var specs, tags string
	var created int64
	if err := row.Scan(&d.seq, &d.region, &d.id, &d.name, &d.workload, &d.pattern, &specs, &tags, &d.status, &created); err != nil {
		return nil, err
	}
	if json.Unmarshal([]byte(specs), &d.specs) != nil || d.specs == nil || json.Unmarshal([]byte(tags), &d.tags) != nil || d.tags == nil {
		return nil, errors.New("invalid stored Launch Wizard deployment")
	}
	if !slices.Contains(lwDeploymentStatuses, d.status) {
		return nil, errors.New("invalid stored Launch Wizard deployment status")
	}
	d.created = time.UnixMilli(created).UTC()
	return &d, nil
}

func (q *request) lwARN(id string) string {
	return "arn:aws:launchwizard:" + q.region + ":" + q.e.cfg.Account + ":deployment/" + id
}

func (q *request) lwFind(db spReader, id string) (*lwDeployment, error) {
	d, err := lwScan(db.QueryRowContext(q.ctx, "SELECT "+lwColumns+" FROM aws_lw_deployments WHERE id=? AND region=?", id, q.region))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The deployment does not exist."}
	}
	return d, err
}

func lwStrings(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (d *lwDeployment) view(arn string) map[string]any {
	return map[string]any{
		"createdAt": d.created, "deploymentArn": arn, "id": d.id, "name": d.name, "patternName": d.pattern,
		"specifications": lwStrings(d.specs), "status": d.status, "tags": lwStrings(d.tags), "workloadName": d.workload,
	}
}

// ---- operations ----

// lwHandle projects every answer onto the official output shape, so
// timestamps leave as epoch seconds and only modeled members are sent.
func lwHandle(q *request) (map[string]any, error) {
	out, err := q.lwDispatch()
	if err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	return projected.(map[string]any), nil
}

func (q *request) lwDispatch() (map[string]any, error) {
	switch q.op.Name {
	case "CreateDeployment":
		return q.lwCreate()
	case "ListDeployments":
		return q.lwList()
	case "ListDeploymentEvents":
		return q.lwEvents()
	case "ListWorkloads", "GetWorkload", "ListWorkloadDeploymentPatterns", "GetWorkloadDeploymentPattern":
		return q.lwCatalogRead()
	}
	return q.lwOnDeployment()
}

func lwInputMap(value any) map[string]string {
	raw, _ := value.(map[string]any)
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		out[k], _ = v.(string)
	}
	return out
}

// lwTagKeys applies the model's TagKey pattern ^(?!aws:)[a-zA-Z+-=._:/]+$.
// The engine cannot compile its lookahead and so drops the whole pattern;
// both halves are applied here: the character class (as written, +-= is the
// range from + to =) and the refusal of the reserved aws: prefix.
func lwTagKeys(keys []string) error {
	for _, key := range keys {
		if !lwTagKey.MatchString(key) {
			return invalid("Tag key %q must match [a-zA-Z+-=._:/]+.", key)
		}
		if strings.HasPrefix(key, "aws:") {
			return invalid("Tag keys beginning with aws: are reserved.")
		}
	}
	return nil
}

func lwKeysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func (q *request) lwCreate() (map[string]any, error) {
	specs, tags := lwInputMap(q.input["specifications"]), lwInputMap(q.input["tags"])
	if err := lwTagKeys(lwKeysOf(tags)); err != nil {
		return nil, err
	}
	dryRun, _ := q.input["dryRun"].(bool)
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	arn := q.lwARN(id)
	err = q.authorize(arn)
	if err == nil && len(tags) > 0 {
		err = q.authorizeAction("launchwizard:TagResource", arn)
	}
	if err != nil {
		var refusal *fault
		if dryRun && errors.As(err, &refusal) && refusal.kind == "denied" {
			return nil, &fault{kind: "missing", code: "UnauthorizedOperation", message: "The caller lacks permission for this dry run."}
		}
		return nil, err
	}
	workloadName, _ := q.input["workloadName"].(string)
	patternName, _ := q.input["deploymentPatternName"].(string)
	workload := q.e.lwCatalog.workload(workloadName)
	if workload == nil {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The workload does not exist in the operator's workload definitions."}
	}
	pattern := workload.pattern(patternName)
	if pattern == nil {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The deployment pattern does not exist for this workload."}
	}
	if workload.Status != "ACTIVE" || pattern.Status != "ACTIVE" {
		return nil, invalid("The workload and its deployment pattern must be ACTIVE to create a deployment.")
	}
	if problems := pattern.check(specs); len(problems) > 0 {
		return nil, invalid("The specifications are not valid: %s.", strings.Join(problems, "; "))
	}
	if dryRun {
		return nil, &fault{kind: "missing", code: "DryRunOperation", message: "The request would have succeeded; nothing was created."}
	}
	name, _ := q.input["name"].(string)
	// A map of strings always encodes.
	rawSpecs, _ := json.Marshal(specs)
	rawTags, _ := json.Marshal(tags)
	now := q.now()
	err = q.commit(func(tx *sql.Tx) error {
		var active int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_lw_deployments WHERE region=? AND status<>'DELETED'", q.region).Scan(&active); err != nil {
			return err
		}
		if active >= lwActiveDeployments {
			return &fault{kind: "limit", code: "ResourceLimitException", message: fmt.Sprintf("At most %d active deployments are allowed per Region.", lwActiveDeployments)}
		}
		var seq int64
		if err := tx.QueryRowContext(q.ctx, "INSERT INTO aws_lw_deployments(region,id,name,workload,pattern,specifications,tags,status,created_ms) VALUES(?,?,?,?,?,?,?,'FAILED',?) RETURNING seq",
			q.region, id, name, workloadName, patternName, string(rawSpecs), string(rawTags), now.UnixMilli()).Scan(&seq); err != nil {
			return err
		}
		events := [][4]string{
			{"SpecificationValidation", "The specifications were checked against the deployment pattern of the operator's workload definition.", "COMPLETED", ""},
			{"ResourceProvisioning", "Provisioning of the workload resources.", "FAILED", lwNotProvisioned},
		}
		for i, e := range events {
			if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_lw_events VALUES(?,?,?,?,?,?,?)", seq, i+1, e[0], e[1], e[2], e[3], now.UnixMilli())); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"deploymentId": id}, nil
}

// lwTarget names the deployment an operation addresses: by ID or by ARN.
func (q *request) lwTarget() (id, arn string) {
	if text, ok := q.input["resourceArn"].(string); ok {
		id, found := strings.CutPrefix(text, q.lwARN(""))
		if !found || !lwDeploymentID.MatchString(id) {
			// An ARN of another account, Region or resource names no deployment here.
			return "", text
		}
		return id, text
	}
	id, _ = q.input["deploymentId"].(string)
	return id, q.lwARN(id)
}

func (q *request) lwOnDeployment() (map[string]any, error) {
	id, arn := q.lwTarget()
	tags := lwInputMap(q.input["tags"])
	if err := lwTagKeys(lwKeysOf(tags)); err != nil {
		return nil, err
	}
	removed := spStrings(q.input["tagKeys"])
	if err := lwTagKeys(removed); err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if id == "" {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The ARN names no Launch Wizard deployment of this account and Region."}
	}
	out := map[string]any{}
	err := q.commit(func(tx *sql.Tx) error {
		d, err := q.lwFind(tx, id)
		if err != nil {
			return err
		}
		switch q.op.Name {
		case "GetDeployment":
			out["deployment"] = d.view(arn)
			return nil
		case "ListTagsForResource":
			out["tags"] = lwStrings(d.tags)
			return nil
		case "DeleteDeployment":
			out["status"] = "DELETED"
			return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_lw_deployments WHERE seq=?", d.seq))
		case "TagResource":
			for k, v := range tags {
				d.tags[k] = v
			}
		default:
			for _, key := range removed {
				delete(d.tags, key)
			}
		}
		if len(d.tags) > lwMaxTags {
			return invalid("At most %d tags are supported per deployment.", lwMaxTags)
		}
		raw, _ := json.Marshal(d.tags)
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_lw_deployments SET tags=? WHERE seq=?", string(raw), d.seq))
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// lwPage returns one page of items whose sequence numbers increase.
func (q *request) lwPage(items []spItem, scope, member string, out map[string]any) error {
	limit := int64(lwDefaultPage)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return invalid("The next token does not match this request.")
		}
	}
	page := []any{}
	next := int64(0)
	for _, item := range items {
		if item.seq <= after {
			continue
		}
		if int64(len(page)) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, next)
			break
		}
		page = append(page, item.value)
		next = item.seq
	}
	out[member] = page
	return nil
}

func (q *request) lwList() (map[string]any, error) {
	type filter struct {
		name   string
		values []string
	}
	var filters []filter
	items, _ := q.input["filters"].([]any)
	for _, item := range items {
		entry, _ := item.(map[string]any)
		name, _ := entry["name"].(string)
		if name == "" {
			return nil, invalid("Each filter needs a name.")
		}
		filters = append(filters, filter{name, spStrings(entry["values"])})
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+lwColumns+" FROM aws_lw_deployments WHERE region=? ORDER BY seq", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var listed []spItem
	for rows.Next() {
		d, err := lwScan(rows)
		if err != nil {
			return nil, err
		}
		match := true
		for _, f := range filters {
			value := d.workload
			if f.name == "DEPLOYMENT_STATUS" {
				value = d.status
			}
			match = match && slices.Contains(f.values, value)
		}
		if match {
			listed = append(listed, spItem{d.seq, map[string]any{"createdAt": d.created, "id": d.id, "name": d.name,
				"patternName": d.pattern, "status": d.status, "workloadName": d.workload}})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	return out, q.lwPage(listed, fingerprint(q.input, "nextToken", "maxResults"), "deployments", out)
}

func (q *request) lwEvents() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id, _ := q.input["deploymentId"].(string)
	var listed []spItem
	// The deployment and its events are read in one transaction, so a
	// concurrent delete answers ResourceNotFoundException.
	err := q.commit(func(tx *sql.Tx) error {
		d, err := q.lwFind(tx, id)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(q.ctx, "SELECT seq,name,description,status,reason,at_ms FROM aws_lw_events WHERE deployment=? ORDER BY seq", d.seq)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var seq, at int64
			var name, description, status, reason string
			if err := rows.Scan(&seq, &name, &description, &status, &reason, &at); err != nil {
				return err
			}
			if !slices.Contains(lwEventStatuses, status) {
				return errors.New("invalid stored Launch Wizard event status")
			}
			event := map[string]any{"name": name, "description": description, "status": status, "timestamp": time.UnixMilli(at).UTC()}
			if reason != "" {
				event["statusReason"] = reason
			}
			listed = append(listed, spItem{seq, event})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	return out, q.lwPage(listed, id, "deploymentEvents", out)
}

func lwOptional(out map[string]any, member, value string) {
	if value != "" {
		out[member] = value
	}
}

func (q *request) lwCatalogRead() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if q.op.Name == "ListWorkloads" {
		var items []spItem
		if q.e.lwCatalog != nil {
			for i, w := range q.e.lwCatalog.Workloads {
				item := map[string]any{"workloadName": w.WorkloadName}
				lwOptional(item, "displayName", w.DisplayName)
				items = append(items, spItem{int64(i + 1), item})
			}
		}
		return out, q.lwPage(items, q.e.lwDigest, "workloads", out)
	}
	name, _ := q.input["workloadName"].(string)
	w := q.e.lwCatalog.workload(name)
	if w == nil {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The workload does not exist in the operator's workload definitions."}
	}
	switch q.op.Name {
	case "GetWorkload":
		workload := map[string]any{"workloadName": w.WorkloadName, "status": w.Status}
		for member, value := range map[string]string{"displayName": w.DisplayName, "description": w.Description,
			"documentationUrl": w.DocumentationURL, "iconUrl": w.IconURL, "statusMessage": w.StatusMessage} {
			lwOptional(workload, member, value)
		}
		out["workload"] = workload
		return out, nil
	case "ListWorkloadDeploymentPatterns":
		var items []spItem
		for i, p := range w.DeploymentPatterns {
			items = append(items, spItem{int64(i + 1), lwPatternView(w, &p, false)})
		}
		return out, q.lwPage(items, q.e.lwDigest+"\x00"+w.WorkloadName, "workloadDeploymentPatterns", out)
	}
	patternName, _ := q.input["deploymentPatternName"].(string)
	p := w.pattern(patternName)
	if p == nil {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The deployment pattern does not exist for this workload."}
	}
	out["workloadDeploymentPattern"] = lwPatternView(w, p, true)
	return out, nil
}

func lwPatternView(w *LaunchWizardWorkload, p *LaunchWizardPattern, detail bool) map[string]any {
	out := map[string]any{"deploymentPatternName": p.DeploymentPatternName, "workloadName": w.WorkloadName, "status": p.Status}
	for member, value := range map[string]string{"displayName": p.DisplayName, "description": p.Description,
		"statusMessage": p.StatusMessage, "workloadVersionName": p.WorkloadVersionName} {
		lwOptional(out, member, value)
	}
	if !detail {
		return out
	}
	fields := make([]any, 0, len(p.Specifications))
	for _, f := range p.Specifications {
		field := map[string]any{"name": f.Name, "required": f.Required}
		lwOptional(field, "description", f.Description)
		if len(f.AllowedValues) > 0 {
			field["allowedValues"] = spList(f.AllowedValues)
		}
		if len(f.Conditionals) > 0 {
			conditions := make([]any, 0, len(f.Conditionals))
			for _, c := range f.Conditionals {
				conditions = append(conditions, map[string]any{"name": c.Name, "comparator": c.Comparator, "value": c.Value})
			}
			field["conditionals"] = conditions
		}
		fields = append(fields, field)
	}
	out["specifications"] = fields
	return out
}

// initLaunchWizard creates the service tables and keeps the validated
// operator workload definitions for reads. It writes no row.
func (e *Engine) initLaunchWizard() error {
	if e.cfg.LaunchWizard != nil {
		if err := e.cfg.LaunchWizard.validate(); err != nil {
			return fmt.Errorf("Launch Wizard workloads: %w", err)
		}
		// The validated catalog holds only strings, lists and structs.
		raw, _ := json.Marshal(e.cfg.LaunchWizard)
		sum := sha256.Sum256(raw)
		e.lwCatalog, e.lwDigest = e.cfg.LaunchWizard, hex.EncodeToString(sum[:8])
	}
	_, err := e.store.db.Exec(lwSchema)
	return err
}
