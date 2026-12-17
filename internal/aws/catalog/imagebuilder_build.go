package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// EC2 Image Builder components, image recipes, image pipelines and images.
// Rows live in aws_catalog_resources beside the distribution configurations,
// so the generic tag operations, Region isolation and restart behaviour apply.
// Nothing here launches an instance, runs a component document or produces an
// AMI: an image only tracks a local lifecycle that is evaluated on read.

// Simulator choices. None of them is an AWS quota or an AWS timing.
const (
	// ibStage is how long an image stays in each non-terminal status.
	ibStage = 2 * time.Second
	// ibPage is the page size when a list request names none; the model only
	// states the maximum (25) of MaxResults.
	ibPage = 25
	// ibVersionNode is the documented upper limit of each assignable node.
	ibVersionNode = 1<<30 - 1
	// ibMaxComponents is the documented limit of build and test components in
	// one recipe.
	ibMaxComponents = 20
)

var (
	ibVersion   = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	ibWildcard  = regexp.MustCompile(`(^|[./])x([./]|$)`)
	ibDocName   = regexp.MustCompile(`^[A-Za-z0-9_-]{3,128}$`)
	ibNonImage  = map[string]bool{"AVAILABLE": true, "CANCELLED": true, "FAILED": true}
	ibActionKey = map[string]bool{"name": true, "action": true, "timeoutSeconds": true, "onFailure": true, "maxAttempts": true, "inputs": true, "disableLogging": true}
)

func ibRefuse(code, format string, args ...any) error {
	return Failure(code, fmt.Sprintf(format, args...))
}

// ibRefuseMembers refuses members the bounded model would otherwise ignore.
func ibRefuseMembers(input map[string]any, reason string, members ...string) error {
	for _, member := range members {
		if _, sent := input[member]; sent {
			return ibRefuse("InvalidRequestException", "%s is not supported by the simulator: %s", member, reason)
		}
	}
	return nil
}

// ibVersionNumber reports whether version has assignable nodes within the
// documented limit; wildcard nodes are refused separately.
func ibVersionNumber(version string) error {
	m := ibVersion.FindStringSubmatch(version)
	if m == nil {
		return ibRefuse("InvalidVersionNumberException", "The version must be three numeric nodes such as 1.0.0.")
	}
	for _, node := range m[1:] {
		if n, err := strconv.ParseInt(node, 10, 64); err != nil || n > ibVersionNode {
			return ibRefuse("InvalidVersionNumberException", "Each version node must not exceed %d.", ibVersionNode)
		}
	}
	return nil
}

// ibVersionArn refuses wildcard version nodes in an ARN input.
func ibNoWildcard(input map[string]any, members ...string) error {
	for _, member := range members {
		if arn, ok := input[member].(string); ok && ibWildcard.MatchString(arn[strings.LastIndex(arn, ":")+1:]) {
			return ibRefuse("InvalidRequestException", "%s must name an exact version; wildcard version nodes are not supported by the simulator.", member)
		}
	}
	return nil
}

func ibCheckComponent(input map[string]any) error {
	if err := imageBuilderName(input); err != nil {
		return err
	}
	if err := ibRefuseMembers(input, "no document is fetched from Amazon S3", "uri"); err != nil {
		return err
	}
	if err := ibRefuseMembers(input, "nothing is encrypted locally", "kmsKeyId"); err != nil {
		return err
	}
	if err := ibRefuseMembers(input, "dry runs are not implemented", "dryRun"); err != nil {
		return err
	}
	if _, ok := input["data"]; !ok {
		return ibRefuse("InvalidParameterCombinationException", "Exactly one of data and uri is required; the simulator accepts data.")
	}
	return ibVersionNumber(input["semanticVersion"].(string))
}

func ibCheckRecipe(input map[string]any) error {
	if err := imageBuilderName(input); err != nil {
		return err
	}
	if err := ibVersionNumber(input["semanticVersion"].(string)); err != nil {
		return err
	}
	components, _ := input["components"].([]any)
	if len(components) > ibMaxComponents {
		return ibRefuse("InvalidRequestException", "A recipe has at most %d components.", ibMaxComponents)
	}
	for _, c := range components {
		entry, _ := c.(map[string]any)
		if err := ibRefuseMembers(entry, "component documents declare no parameters in the simulator", "parameters"); err != nil {
			return err
		}
		if err := ibNoWildcard(entry, "componentArn"); err != nil {
			return err
		}
	}
	return nil
}

func ibCheckPipeline(input map[string]any) error {
	if err := imageBuilderName(input); err != nil {
		return err
	}
	return ibCheckPipelineUpdate(input)
}

// ibCheckPipelineUpdate refuses what CreateImagePipeline refuses; the name
// cannot change, so only its check is left out.
func ibCheckPipelineUpdate(input map[string]any) error {
	if err := ibCheckBuildInput(input); err != nil {
		return err
	}
	return ibRefuseMembers(input, "no schedule, event or dependency trigger runs in the simulator; use StartImagePipelineExecution", "schedule")
}

func ibCheckImage(input map[string]any) error { return ibCheckBuildInput(input) }

func ibCheckBuildInput(input map[string]any) error {
	if err := ibRefuseMembers(input, "only AMI image recipes are supported", "containerRecipeArn"); err != nil {
		return err
	}
	if err := ibRefuseMembers(input, "no vulnerability scan runs", "imageScanningConfiguration"); err != nil {
		return err
	}
	if err := ibRefuseMembers(input, "no workflow runs", "workflows", "executionRole"); err != nil {
		return err
	}
	if err := ibRefuseMembers(input, "no build log is written", "loggingConfiguration"); err != nil {
		return err
	}
	if _, ok := input["imageRecipeArn"]; !ok {
		return ibRefuse("InvalidRequestException", "An image recipe is required.")
	}
	return nil
}

func ibCheckVersionARN(members ...string) func(map[string]any) error {
	return func(input map[string]any) error { return ibNoWildcard(input, members...) }
}

func ibCheckList(input map[string]any) error {
	if owner, ok := input["owner"].(string); ok && owner != "Self" {
		return ibRefuse("InvalidRequestException", "Only owner Self is supported: the simulator has no Amazon, shared, third-party or Marketplace resources.")
	}
	if err := ibRefuseMembers(input, "list filters are not implemented", "filters"); err != nil {
		return err
	}
	return ibRefuseMembers(input, "listing by name is not implemented", "byName")
}

// ---- component document ----

// ibComponentType validates the AWSTOE document against the schema of the
// EC2 Image Builder user guide and returns BUILD or TEST. Action modules and
// {{ }} references are not checked.
func ibComponentType(data string) (string, error) {
	bad := func(format string, args ...any) (string, error) {
		return "", ibRefuse("InvalidRequestException", "The component document is not valid: "+format, args...)
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(data), &doc); err != nil || doc == nil {
		return bad("it must be one YAML mapping")
	}
	for key := range doc {
		if !slices.Contains([]string{"name", "description", "schemaVersion", "phases", "disableLogging"}, key) {
			return bad("the top-level field %q is not supported by the simulator", key)
		}
	}
	switch v := doc["schemaVersion"].(type) {
	case string:
		if v != "1.0" && v != "1" {
			return bad("schemaVersion must be 1.0")
		}
	case int:
		if v != 1 {
			return bad("schemaVersion must be 1.0")
		}
	case float64:
		if v != 1 {
			return bad("schemaVersion must be 1.0")
		}
	default:
		return bad("schemaVersion is required")
	}
	phases, _ := doc["phases"].([]any)
	if len(phases) == 0 {
		return bad("phases must be a non-empty list")
	}
	seen := map[string]bool{}
	build := false
	for _, p := range phases {
		phase, _ := p.(map[string]any)
		name, _ := phase["name"].(string)
		if phase == nil || !ibDocName.MatchString(name) || seen[name] {
			return bad("each phase needs a unique name of 3 to 128 letters, digits, hyphens or underscores")
		}
		seen[name] = true
		for key := range phase {
			if !slices.Contains([]string{"name", "steps", "disableLogging"}, key) {
				return bad("the phase field %q is not supported by the simulator", key)
			}
		}
		if name == "build" || name == "validate" {
			build = true
		}
		steps, _ := phase["steps"].([]any)
		if len(steps) == 0 {
			return bad("phase %s needs a non-empty steps list", name)
		}
		if err := ibSteps(name, steps); err != nil {
			return "", err
		}
	}
	if !seen["build"] && !seen["validate"] && !seen["test"] {
		return bad("at least one phase must be named build, validate or test")
	}
	if build {
		return "BUILD", nil
	}
	return "TEST", nil
}

func ibSteps(phase string, steps []any) error {
	names := map[string]bool{}
	for _, s := range steps {
		step, _ := s.(map[string]any)
		name, _ := step["name"].(string)
		if step == nil || !ibDocName.MatchString(name) || names[name] {
			return ibRefuse("InvalidRequestException", "The component document is not valid: each step of %s needs a unique name of 3 to 128 letters, digits, hyphens or underscores.", phase)
		}
		names[name] = true
		for key := range step {
			if !ibActionKey[key] {
				return ibRefuse("InvalidRequestException", "The component document is not valid: the step field %q is not supported by the simulator.", key)
			}
		}
		if action, _ := step["action"].(string); action == "" {
			return ibRefuse("InvalidRequestException", "The component document is not valid: step %s needs an action.", name)
		}
		if inputs, ok := step["inputs"]; !ok || inputs == nil {
			return ibRefuse("InvalidRequestException", "The component document is not valid: step %s needs inputs.", name)
		}
		if v, ok := step["timeoutSeconds"]; ok {
			if n, isInt := v.(int); !isInt || n == 0 || n < -1 {
				return ibRefuse("InvalidRequestException", "The component document is not valid: timeoutSeconds must be a positive integer or -1.")
			}
		}
		if v, ok := step["maxAttempts"]; ok {
			if n, isInt := v.(int); !isInt || n < 1 {
				return ibRefuse("InvalidRequestException", "The component document is not valid: maxAttempts must be a positive integer.")
			}
		}
		if v, ok := step["onFailure"]; ok && !slices.Contains([]any{"Abort", "Continue", "Ignore"}, v) {
			return ibRefuse("InvalidRequestException", "The component document is not valid: onFailure must be Abort, Continue or Ignore.")
		}
	}
	return nil
}

// ---- identity ----

func (q *request) ibRes(kind string) *Resource { return q.b.spec.resource(kind) }

func (q *request) ibARN(kind, id string) string { return q.formatARN(q.ibRes(kind), id, "", nil) }

// ibParse returns the identifier that follows the kind prefix of an ARN of
// this account and Region, or false for any other ARN.
func (q *request) ibParse(kind, arn string) (string, bool) {
	return strings.CutPrefix(arn, q.formatARN(q.ibRes(kind), "", "", nil))
}

func (q *request) ibStamp() string { return q.now().Format(time.RFC3339Nano) }

func ibTags(q *request) map[string]string {
	tags := map[string]string{}
	if raw, ok := q.input["tags"].(map[string]any); ok {
		for k, v := range raw {
			tags[k], _ = v.(string)
		}
	}
	return tags
}

func ibClone(document map[string]any) map[string]any {
	out := make(map[string]any, len(document))
	for k, v := range document {
		out[k] = v
	}
	return out
}

// ibView returns the stored document with the row's tags, ready to project.
func (q *request) ibView(r row) map[string]any {
	view := ibClone(r.Document)
	if len(r.Tags) > 0 {
		view["tags"] = q.renderTags("TagMap", r.Tags)
	}
	return view
}

func (q *request) ibEncode(value map[string]any) (map[string]any, error) {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid Image Builder output")
	}
	return out.(map[string]any), nil
}

func ibNotFound(what string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The " + what + " does not exist."}
}

// ---- idempotency ----

func (q *request) ibReplay(tx *sql.Tx, token, sum string) (string, error) {
	if token == "" {
		return "", nil
	}
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		"imagebuilder", q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	case previous != sum:
		return "", &fault{kind: "mismatch", code: "IdempotentParameterMismatchException", message: "The client token was already used with different parameters."}
	}
	return arn, nil
}

func (q *request) ibRecord(tx *sql.Tx, token, sum, arn string) error {
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return err
	}
	if rows >= maxIdempotencyRows {
		return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: "The simulator client-token budget is exhausted."}
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", "imagebuilder", q.region, q.op.Name, token, sum, arn, q.now().Unix()))
}

// ibCreate authorizes target, then inserts the row built by build unless the
// client token already created one. It answers with the ARN of the resource.
func (q *request) ibCreate(kind, target string, build func(tx *sql.Tx) (row, error)) (string, error) {
	if err := q.authorize(target); err != nil {
		return "", err
	}
	token, _ := q.input["clientToken"].(string)
	sum := fingerprint(q.input, "clientToken")
	var arn string
	err := q.commit(func(tx *sql.Tx) error {
		replay, err := q.ibReplay(tx, token, sum)
		if err != nil || replay != "" {
			arn = replay
			return err
		}
		r, err := build(tx)
		if err != nil {
			return err
		}
		if _, err := findARN(tx, "imagebuilder", r.ARN); err == nil {
			return &fault{kind: "conflict", code: "ResourceAlreadyExistsException", message: "The resource " + r.ARN + " already exists."}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := insertNewResource(tx, q.ibRes(kind), &r, nil); err != nil {
			return err
		}
		if err := q.ibRecord(tx, token, sum, r.ARN); err != nil {
			return err
		}
		arn = r.ARN
		return nil
	})
	return arn, err
}

// ---- components ----

func ibCreateComponent(q *request) (map[string]any, error) {
	name, version := q.input["name"].(string), q.input["semanticVersion"].(string)
	id := name + "/" + version + "/1"
	kind, err := ibComponentType(q.input["data"].(string))
	if err != nil {
		return nil, err
	}
	arn, err := q.ibCreate("component", q.ibARN("component", id), func(tx *sql.Tx) (row, error) {
		r := row{Service: "imagebuilder", Region: q.region, Kind: "component", ID: id, Name: name, ARN: q.ibARN("component", id), Tags: ibTags(q)}
		taken, err := ibVersionTaken(tx, q.region, "component", name+"/"+version+"/")
		if err != nil {
			return r, err
		}
		if taken {
			return r, &fault{kind: "conflict", code: "ResourceInUseException", message: "A component named " + name + " already has version " + version + "."}
		}
		doc := map[string]any{"arn": r.ARN, "componentBuildVersionArn": r.ARN, "name": name, "version": version, "type": kind,
			"platform": q.input["platform"], "state": map[string]any{"status": "ACTIVE"}, "owner": q.e.cfg.Account, "data": q.input["data"],
			"dateCreated": q.ibStamp()}
		for _, member := range []string{"description", "changeDescription", "supportedOsVersions"} {
			if v, ok := q.input[member]; ok {
				doc[member] = stored(v)
			}
		}
		r.Document = doc
		return r, nil
	})
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"clientToken": q.input["clientToken"], "componentBuildVersionArn": arn})
}

// ibVersionTaken reports whether any row of kind has an ID with this prefix.
func ibVersionTaken(tx *sql.Tx, region, kind, prefix string) (bool, error) {
	var n int
	err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='imagebuilder' AND region=? AND kind=? AND substr(id,1,?)=?",
		region, kind, len(prefix), prefix).Scan(&n)
	return n > 0, err
}

// ibComponent resolves an exact build ARN, or a version ARN to its newest
// build, inside this Region. An IAM decision comes before any answer.
func (q *request) ibComponent(arn string) (row, error) {
	return q.ibVersioned("component", arn, 3)
}

// ibVersioned resolves an ARN with parts path segments, the last one being
// the build when present. A shorter ARN names the newest build of the version.
func (q *request) ibVersioned(kind, arn string, parts int) (row, error) {
	id, ok := q.ibParse(kind, arn)
	segments := strings.Split(id, "/")
	var found row
	var err error
	switch {
	case ok && len(segments) == parts:
		found, err = findARN(q.e.store.db, "imagebuilder", arn)
	case ok && len(segments) == parts-1:
		found, err = ibNewest(q.e.store.db, q.region, kind, id+"/")
	default:
		err = sql.ErrNoRows
	}
	if err == nil && (found.Region != q.region || found.Kind != kind) {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		if err := q.authorize(arn); err != nil {
			return row{}, err
		}
		return row{}, ibNotFound(kind + " " + arn)
	}
	if err != nil {
		return row{}, err
	}
	if err := q.authorize(found.ARN); err != nil {
		return row{}, err
	}
	return found, nil
}

func ibNewest(db querier, region, kind, prefix string) (row, error) {
	rows, err := list(db, "imagebuilder", region, kind, "")
	if err != nil {
		return row{}, err
	}
	var best row
	found := false
	for _, r := range rows {
		if strings.HasPrefix(r.ID, prefix) && (!found || ibBuild(r) > ibBuild(best)) {
			best, found = r, true
		}
	}
	if !found {
		return row{}, sql.ErrNoRows
	}
	return best, nil
}

func ibBuild(r row) int {
	n, _ := strconv.Atoi(r.ID[strings.LastIndex(r.ID, "/")+1:])
	return n
}

func ibGetComponent(q *request) (map[string]any, error) {
	r, err := q.ibComponent(q.input["componentBuildVersionArn"].(string))
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"component": q.ibView(r)})
}

// ibPaged returns the page of rows after the token, in creation order, and the
// token of the next page when rows remain.
func (q *request) ibPaged(rows []row, scope string) ([]row, string, error) {
	slices.SortFunc(rows, func(a, b row) int { return int(a.Seq - b.Seq) })
	limit := ibPage
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	if token, ok := q.input["nextToken"].(string); ok {
		after, valid := pageAfter(token, q.op.Name, q.region, scope)
		if !valid {
			return nil, "", &fault{kind: "token", code: "InvalidPaginationTokenException", message: "The page token does not match this request."}
		}
		rows = slices.DeleteFunc(slices.Clone(rows), func(r row) bool { return r.Seq <= after })
	}
	if len(rows) <= limit {
		return rows, "", nil
	}
	return rows[:limit], pageToken(q.op.Name, q.region, scope, rows[limit-1].Seq), nil
}

func (q *request) ibPage(rows []row, scope, member string, item func(row) map[string]any) (map[string]any, error) {
	page, next, err := q.ibPaged(rows, scope)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, r := range page {
		items = append(items, item(r))
	}
	out := map[string]any{member: items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.ibEncode(out)
}

// ibVersions keeps the newest build of each name and version, in the order
// the versions were first created.
func ibVersions(rows []row, depth int) []row {
	newest := map[string]row{}
	first := map[string]int64{}
	for _, r := range rows {
		key := strings.Join(strings.Split(r.ID, "/")[:depth], "/")
		if seen, ok := first[key]; !ok || r.Seq < seen {
			first[key] = r.Seq
		}
		if best, ok := newest[key]; !ok || ibBuild(r) > ibBuild(best) {
			newest[key] = r
		}
	}
	out := make([]row, 0, len(newest))
	for key, r := range newest {
		r.Seq = first[key]
		out = append(out, r)
	}
	return out
}

func ibListComponents(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, "imagebuilder", q.region, "component", "")
	if err != nil {
		return nil, err
	}
	return q.ibPage(ibVersions(rows, 2), "components", "componentVersionList", func(r row) map[string]any {
		view := q.ibView(r)
		view["arn"] = strings.TrimSuffix(r.ARN, "/"+strconv.Itoa(ibBuild(r)))
		if state, ok := r.Document["state"].(map[string]any); ok {
			view["status"] = state["status"]
		}
		return view
	})
}

func ibListComponentBuilds(q *request) (map[string]any, error) {
	arn, scoped := q.input["componentVersionArn"].(string)
	target := arn + "/*"
	if !scoped {
		// The API reference lists the builds of every component of the account.
		arn, target = "all", q.ibARN("component", "*/*/*")
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	all, err := list(q.e.store.db, "imagebuilder", q.region, "component", "")
	if err != nil {
		return nil, err
	}
	rows := []row{}
	id, ok := q.ibParse("component", arn)
	for _, r := range all {
		if !scoped || ok && strings.HasPrefix(r.ID, id+"/") {
			rows = append(rows, r)
		}
	}
	return q.ibPage(rows, arn, "componentSummaryList", q.ibView)
}

// ibComponentDependents refuses deleting a component that a recipe lists, by
// its build ARN or by its version ARN.
func ibComponentDependents(db querier, r row) error {
	version := strings.TrimSuffix(r.ARN, "/"+strconv.Itoa(ibBuild(r)))
	recipes, err := list(db, "imagebuilder", r.Region, "imageRecipe", "")
	if err != nil {
		return err
	}
	for _, recipe := range recipes {
		entries, _ := recipe.Document["components"].([]any)
		for _, e := range entries {
			if arn, _ := e.(map[string]any)["componentArn"].(string); arn == r.ARN || arn == version {
				return &fault{kind: "dependents", code: "ResourceDependencyException", message: "The component is still used by the image recipe " + recipe.Name + "."}
			}
		}
	}
	return nil
}

// ---- image recipes ----

func ibCreateRecipe(q *request) (map[string]any, error) {
	name, version := q.input["name"].(string), q.input["semanticVersion"].(string)
	id := name + "/" + version
	arn, err := q.ibCreate("imageRecipe", q.ibARN("imageRecipe", id), func(tx *sql.Tx) (row, error) {
		r := row{Service: "imagebuilder", Region: q.region, Kind: "imageRecipe", ID: id, Name: name, ARN: q.ibARN("imageRecipe", id), Tags: ibTags(q)}
		platform := ""
		seen := map[string]bool{}
		entries, _ := q.input["components"].([]any)
		for _, e := range entries {
			arn := e.(map[string]any)["componentArn"].(string)
			component, err := ibResolveComponent(q, tx, arn)
			if err != nil {
				return r, err
			}
			if p, _ := component.Document["platform"].(string); platform != "" && p != platform {
				return r, ibRefuse("InvalidRequestException", "All components of a recipe must have the same platform.")
			} else {
				platform = p
			}
			if seen[component.ARN] {
				return r, ibRefuse("InvalidRequestException", "A component can appear only once in a recipe.")
			}
			seen[component.ARN] = true
		}
		doc := map[string]any{"arn": r.ARN, "imageRecipeArn": r.ARN, "type": "AMI", "name": name, "version": version,
			"owner": q.e.cfg.Account, "dateCreated": q.ibStamp()}
		if platform != "" {
			doc["platform"] = platform
		}
		for _, member := range []string{"description", "components", "parentImage", "blockDeviceMappings", "workingDirectory", "additionalInstanceConfiguration"} {
			if v, ok := q.input[member]; ok {
				doc[member] = stored(v)
			}
		}
		if v, ok := q.input["amiTags"]; ok {
			doc["amiTags"] = stored(v)
		}
		r.Document = doc
		return r, nil
	})
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"clientToken": q.input["clientToken"], "imageRecipeArn": arn})
}

// ibResolveComponent finds a component inside the creating transaction.
// Authorization of the recipe does not grant the component: a missing
// component is reported without IAM evaluation, as CreateImageRecipe only
// lists its own action.
func ibResolveComponent(q *request, tx *sql.Tx, arn string) (row, error) {
	missing := ibRefuse("InvalidRequestException", "The component %s does not exist.", arn)
	id, ok := q.ibParse("component", arn)
	if !ok {
		return row{}, missing
	}
	var found row
	var err error
	switch len(strings.Split(id, "/")) {
	case 3:
		found, err = findARN(tx, "imagebuilder", arn)
	case 2:
		found, err = ibNewest(tx, q.region, "component", id+"/")
	default:
		return row{}, missing
	}
	if errors.Is(err, sql.ErrNoRows) || err == nil && (found.Region != q.region || found.Kind != "component") {
		return row{}, missing
	}
	return found, err
}
