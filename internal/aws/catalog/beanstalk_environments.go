package catalog

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// An Elastic Beanstalk environment is a stored record whose deployment can
// never succeed: the simulator runs no instance, load balancer or platform.
// Every deployment therefore ends in a recorded failure after a fixed window
// of the engine clock. Nothing runs in the background: the state a caller sees
// is computed on read from the stored operation and the clock.
const (
	beanstalkSchema = `CREATE TABLE IF NOT EXISTS aws_eb_events(
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		region TEXT NOT NULL, application TEXT NOT NULL, environment_id TEXT NOT NULL,
		environment TEXT NOT NULL, version TEXT NOT NULL, at_ms INTEGER NOT NULL,
		severity TEXT NOT NULL, message TEXT NOT NULL);
		CREATE INDEX IF NOT EXISTS aws_eb_events_by_time ON aws_eb_events(region, at_ms)`
	beanstalkWindow       = 10 * time.Second
	beanstalkMaxEnvs      = 200
	beanstalkEventWindow  = 42 * 24 * time.Hour
	beanstalkMaxEvents    = 1000
	beanstalkEnvironments = "environment"
)

var (
	beanstalkEnvName  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)
	beanstalkPlatform = regexp.MustCompile(`^arn:aws:elasticbeanstalk:[a-z0-9-]+::platform/[^\s]+$`)
	beanstalkSeverity = []string{"TRACE", "DEBUG", "INFO", "WARN", "ERROR", "FATAL"}
)

// beanstalkOperation is the latest deployment of an environment.
type beanstalkOperation struct {
	Kind    string // launch, update or terminate
	Started int64  // engine clock, milliseconds
}

func (o beanstalkOperation) ends() int64 { return o.Started + beanstalkWindow.Milliseconds() }

// beanstalkView is what the clock and the stored operation make visible.
type beanstalkView struct {
	Status, Health string
	Terminated     int64 // completion time of a termination, milliseconds, or zero
}

func beanstalkParse(r row) (beanstalkOperation, error) {
	raw, ok := r.Document["Operation"].(map[string]any)
	if !ok {
		return beanstalkOperation{}, errors.New("stored environment has no operation")
	}
	kind, _ := raw["Kind"].(string)
	started, err := beanstalkNumber(raw["Started"])
	if err != nil || kind != "launch" && kind != "update" && kind != "terminate" {
		return beanstalkOperation{}, errors.New("stored environment operation is damaged")
	}
	return beanstalkOperation{Kind: kind, Started: started}, nil
}

func beanstalkNumber(value any) (int64, error) {
	switch v := value.(type) {
	case json.Number:
		return v.Int64()
	case int64:
		return v, nil
	case float64:
		return int64(v), nil
	}
	return 0, errors.New("not a number")
}

func beanstalkState(r row, now time.Time) (beanstalkView, error) {
	op, err := beanstalkParse(r)
	if err != nil {
		return beanstalkView{}, err
	}
	done := now.UnixMilli() >= op.ends()
	switch {
	case op.Kind == "launch" && !done:
		return beanstalkView{Status: "Launching", Health: "Grey"}, nil
	case op.Kind == "update" && !done:
		return beanstalkView{Status: "Updating", Health: "Grey"}, nil
	case op.Kind == "terminate" && !done:
		return beanstalkView{Status: "Terminating", Health: "Grey"}, nil
	case op.Kind == "terminate":
		return beanstalkView{Status: "Terminated", Health: "Grey", Terminated: op.ends()}, nil
	}
	// The deployment ended and nothing is running: not responsive.
	return beanstalkView{Status: "Ready", Health: "Red"}, nil
}

func beanstalkGone(q *request, _ querier, r row) (bool, error) {
	view, err := beanstalkState(r, q.now())
	return view.Status == "Terminated", err
}

// beanstalkDescription is the EnvironmentDescription of a stored environment.
func beanstalkDescription(r row, now time.Time) (map[string]any, error) {
	view, err := beanstalkState(r, now)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, key := range []string{"EnvironmentName", "EnvironmentId", "ApplicationName", "VersionLabel", "SolutionStackName", "PlatformArn", "TemplateName", "Description", "DateCreated", "DateUpdated", "Tier", "EnvironmentArn"} {
		if value, ok := r.Document[key]; ok {
			out[key] = value
		}
	}
	out["Status"], out["Health"], out["AbortableOperationInProgress"] = view.Status, view.Health, false
	return out, nil
}

func beanstalkEnvID() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return "e-" + string(b[:]), nil
}

// beanstalkUnsupported refuses members the simulator would otherwise ignore.
func beanstalkUnsupported(operation string, input map[string]any, members ...string) error {
	for _, member := range members {
		if _, ok := input[member]; ok {
			return invalid("%s is not supported by %s in the simulator.", member, operation)
		}
	}
	return nil
}

func beanstalkCreateEnvironment(input map[string]any) error {
	if err := beanstalkUnsupported("CreateEnvironment", input, "GroupName", "CNAMEPrefix", "OperationsRole"); err != nil {
		return err
	}
	if err := beanstalkName("ApplicationName", input); err != nil {
		return err
	}
	name, ok := input["EnvironmentName"].(string)
	if !ok {
		return invalid("EnvironmentName is required by the simulator.")
	}
	if !beanstalkEnvName.MatchString(name) {
		return invalid("EnvironmentName can contain only letters, numbers and hyphens, and cannot start or end with a hyphen.")
	}
	stack, hasStack := input["SolutionStackName"].(string)
	platform, hasPlatform := input["PlatformArn"].(string)
	template, hasTemplate := input["TemplateName"].(string)
	sources := 0
	for _, present := range []bool{hasStack, hasPlatform, hasTemplate} {
		if present {
			sources++
		}
	}
	if sources != 1 {
		return invalid("Specify exactly one of SolutionStackName, PlatformArn and TemplateName.")
	}
	if hasTemplate && template == "" {
		return invalid("TemplateName must be 1 to 100 characters.")
	}
	if hasStack && (stack == "" || len(stack) > 200) {
		return invalid("SolutionStackName must be 1 to 200 characters.")
	}
	if hasPlatform && (len(platform) > 2048 || !beanstalkPlatform.MatchString(platform)) {
		return invalid("PlatformArn must be the ARN of a platform, such as arn:aws:elasticbeanstalk:region::platform/name.")
	}
	if err := beanstalkCheckOptions(input); err != nil {
		return err
	}
	return beanstalkTier(input)
}

// beanstalkTier accepts only the two documented tiers.
func beanstalkTier(input map[string]any) error {
	tier, ok := input["Tier"].(map[string]any)
	if !ok {
		return nil
	}
	name, _ := tier["Name"].(string)
	kind, _ := tier["Type"].(string)
	if _, ok := tier["Version"]; ok {
		return invalid("Tier Version is deprecated and is not supported by the simulator.")
	}
	if name == "WebServer" && kind == "Standard" || name == "Worker" && kind == "SQS/HTTP" {
		return nil
	}
	return invalid("Tier must be WebServer with Type Standard, or Worker with Type SQS/HTTP.")
}

// beanstalkTarget requires one of the two identifiers; the pinned model's
// member documentation names the error MissingRequiredParameter.
func beanstalkTarget(operation string, input map[string]any) error {
	// An empty string names nothing: it must not select every environment.
	id, _ := input["EnvironmentId"].(string)
	name, _ := input["EnvironmentName"].(string)
	if id == "" && name == "" {
		return &fault{kind: "missing", code: "MissingRequiredParameter", message: operation + " needs EnvironmentId or EnvironmentName."}
	}
	return nil
}

func beanstalkUpdateEnvironment(input map[string]any) error {
	if err := beanstalkUnsupported("UpdateEnvironment", input, "GroupName", "SolutionStackName", "PlatformArn"); err != nil {
		return err
	}
	if err := beanstalkTarget("UpdateEnvironment", input); err != nil {
		return err
	}
	if template, ok := input["TemplateName"].(string); ok && template == "" {
		return invalid("TemplateName must be 1 to 100 characters.")
	}
	if err := beanstalkCheckOptions(input); err != nil {
		return err
	}
	return beanstalkTier(input)
}

func beanstalkTerminateEnvironment(input map[string]any) error {
	return beanstalkTarget("TerminateEnvironment", input)
}

func beanstalkDescribeEvents(input map[string]any) error {
	return beanstalkUnsupported("DescribeEvents", input, "TemplateName", "PlatformArn", "RequestId")
}

func (q *request) beanstalkEnvARN(app, name string) string {
	return "arn:aws:elasticbeanstalk:" + q.region + ":" + q.e.cfg.Account + ":environment/" + app + "/" + name
}

// beanstalkAll lists the environments of this Region, oldest first.
func (q *request) beanstalkAll(db querier) ([]row, error) {
	rows, err := db.Query("SELECT "+columns+" FROM aws_catalog_resources WHERE service='elasticbeanstalk' AND region=? AND kind='environment' ORDER BY seq", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []row{}
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (q *request) beanstalkEvent(tx *sql.Tx, r row, at time.Time, severity, message string) error {
	version, _ := r.Document["VersionLabel"].(string)
	_, err := tx.ExecContext(q.ctx, "INSERT INTO aws_eb_events(region,application,environment_id,environment,version,at_ms,severity,message) VALUES(?,?,?,?,?,?,?,?)",
		r.Region, r.Document["ApplicationName"], r.ID, r.Name, version, at.UnixMilli(), severity, message)
	return err
}

// beanstalkFind resolves the environment a request names by identifier or
// name, authorizing before it discloses whether the environment exists.
func (q *request) beanstalkFind(db querier) (row, error) {
	id, _ := q.input["EnvironmentId"].(string)
	name, _ := q.input["EnvironmentName"].(string)
	app, _ := q.input["ApplicationName"].(string)
	rows, err := q.beanstalkAll(db)
	if err != nil {
		return row{}, err
	}
	for _, r := range rows {
		if id != "" && r.ID != id || name != "" && r.Name != name || app != "" && r.Document["ApplicationName"] != app {
			continue
		}
		view, err := beanstalkState(r, q.now())
		if err != nil {
			return row{}, err
		}
		if view.Status == "Terminated" {
			continue
		}
		if err := q.authorize(r.ARN); err != nil {
			return row{}, err
		}
		return r, nil
	}
	guessApp, guessName := "*", "*"
	if app != "" {
		guessApp = app
	}
	if name != "" {
		guessName = name
	}
	if err := q.authorize(q.beanstalkEnvARN(guessApp, guessName)); err != nil {
		return row{}, err
	}
	return row{}, invalid("No Environment found for the specified EnvironmentId or EnvironmentName.")
}

func (q *request) beanstalkCreate() (map[string]any, error) {
	app, _ := q.input["ApplicationName"].(string)
	name, _ := q.input["EnvironmentName"].(string)
	arn := q.beanstalkEnvARN(app, name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	parent, err := find(q.e.store.db, "elasticbeanstalk", q.region, "application", "", app)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalid("No Application named '%s' found.", app)
	}
	if err != nil {
		return nil, err
	}
	version, hasVersion := q.input["VersionLabel"].(string)
	now := q.now()
	var created row
	err = q.commit(func(tx *sql.Tx) error {
		// Re-read inside the transaction: the application may have been
		// deleted or its version removed since the first read.
		current, err := findARN(tx, "elasticbeanstalk", parent.ARN)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (current.Seq != parent.Seq || current.Kind != "application") {
			return invalid("No Application named '%s' found.", app)
		}
		if err != nil {
			return err
		}
		if hasVersion {
			if _, err := find(tx, "elasticbeanstalk", q.region, "applicationVersion", parent.ID, version); errors.Is(err, sql.ErrNoRows) {
				return invalid("No Application Version named '%s' found.", version)
			} else if err != nil {
				return err
			}
		}
		rows, err := q.beanstalkAll(tx)
		if err != nil {
			return err
		}
		active := 0
		for _, r := range rows {
			view, err := beanstalkState(r, now)
			if err != nil {
				return err
			}
			if view.Status == "Terminated" {
				continue
			}
			active++
			if r.Name == name {
				return invalid("Environment %s already exists.", name)
			}
		}
		if active >= beanstalkMaxEnvs {
			return &fault{kind: "limit", code: "TooManyEnvironmentsException", message: fmt.Sprintf("The simulator allows %d environments in each Region.", beanstalkMaxEnvs)}
		}
		id, err := beanstalkEnvID()
		if err != nil {
			return err
		}
		tags := map[string]string{}
		if value, ok := q.input["Tags"]; ok {
			tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members["Tags"].Shape, value)
		}
		if len(tags) > maxTagsPerResource {
			return &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
		}
		stamp := now.Format(time.RFC3339Nano)
		document := map[string]any{"EnvironmentName": name, "EnvironmentId": id, "ApplicationName": app, "EnvironmentArn": arn,
			"DateCreated": stamp, "DateUpdated": stamp, "Tier": map[string]any{"Name": "WebServer", "Type": "Standard"},
			"Operation": map[string]any{"Kind": "launch", "Started": now.UnixMilli()}}
		var base []beanstalkSetting
		if name, ok := q.input["TemplateName"].(string); ok {
			template, err := q.beanstalkTemplate(tx, current, name)
			if err != nil {
				return err
			}
			// The environment gets a copy of the template's settings and platform.
			if base, err = beanstalkStoredSettings(template.Document); err != nil {
				return err
			}
			for _, key := range []string{"SolutionStackName", "PlatformArn"} {
				if value, ok := template.Document[key]; ok {
					document[key] = value
				}
			}
		}
		for _, key := range []string{"VersionLabel", "SolutionStackName", "PlatformArn", "TemplateName", "Description", "Tier"} {
			if value, ok := q.input[key]; ok {
				document[key] = stored(value)
			}
		}
		set, _ := beanstalkSpecs(q.input, "OptionSettings", true)
		remove, _ := beanstalkSpecs(q.input, "OptionsToRemove", false)
		if base != nil || set != nil || remove != nil {
			merged, err := beanstalkMerge(base, set, remove)
			if err != nil {
				return err
			}
			document["OptionSettings"] = beanstalkStore(merged)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		created = row{Service: "elasticbeanstalk", Region: q.region, Kind: beanstalkEnvironments, Parent: parent.ID, ID: id, Name: name, ARN: arn, Document: document, Tags: tags, Seq: seq}
		if err := insertRow(tx, created); err != nil {
			return err
		}
		if err := q.beanstalkEvent(tx, created, now, "INFO", "createEnvironment is starting."); err != nil {
			return err
		}
		return q.beanstalkEvent(tx, created, now.Add(beanstalkWindow), "ERROR", "Failed to launch environment: the simulator runs no instance, so no application version can be deployed.")
	})
	if err != nil {
		return nil, err
	}
	return beanstalkDescription(created, now)
}

func (q *request) beanstalkUpdate() (map[string]any, error) {
	found, err := q.beanstalkFind(q.e.store.db)
	if err != nil {
		return nil, err
	}
	now := q.now()
	var updated row
	err = q.commit(func(tx *sql.Tx) error {
		current, err := findARN(tx, "elasticbeanstalk", found.ARN)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (current.Seq != found.Seq || current.Kind != beanstalkEnvironments) {
			return invalid("No Environment found for the specified EnvironmentId or EnvironmentName.")
		}
		if err != nil {
			return err
		}
		view, err := beanstalkState(current, now)
		if err != nil {
			return err
		}
		if view.Status != "Ready" {
			return invalid("Environment named %s is in an invalid state for this operation. Must be Ready.", current.Name)
		}
		if tier, ok := q.input["Tier"].(map[string]any); ok {
			have, _ := current.Document["Tier"].(map[string]any)
			if tier["Name"] != have["Name"] || tier["Type"] != have["Type"] {
				return invalid("The tier of an environment cannot be changed.")
			}
		}
		stamp := now.Format(time.RFC3339Nano)
		if description, ok := q.input["Description"].(string); ok {
			current.Document["Description"] = description
			if err := q.beanstalkEvent(tx, current, now, "INFO", "Environment description updated."); err != nil {
				return err
			}
		}
		version, hasVersion := q.input["VersionLabel"].(string)
		if hasVersion {
			if _, err := find(tx, "elasticbeanstalk", q.region, "applicationVersion", current.Parent, version); errors.Is(err, sql.ErrNoRows) {
				return invalid("No Application Version named '%s' found.", version)
			} else if err != nil {
				return err
			}
		}
		configure, err := q.beanstalkConfigChange(tx, current)
		if err != nil {
			return err
		}
		if hasVersion || configure {
			// The failed deployment leaves the environment on its previous
			// version and configuration; the event names what could not be
			// deployed.
			current.Document["Operation"] = map[string]any{"Kind": "update", "Started": now.UnixMilli()}
			target := current
			target.Document = map[string]any{"ApplicationName": current.Document["ApplicationName"], "VersionLabel": current.Document["VersionLabel"]}
			failed := "Failed to deploy the configuration change"
			if hasVersion {
				target.Document["VersionLabel"] = version
				failed = "Failed to deploy application version " + version
				if configure {
					failed += " and the configuration change"
				}
			}
			if err := q.beanstalkEvent(tx, target, now, "INFO", "Environment update is starting."); err != nil {
				return err
			}
			if err := q.beanstalkEvent(tx, target, now.Add(beanstalkWindow), "ERROR", failed+": the simulator runs no instance. The environment keeps its previous version and configuration."); err != nil {
				return err
			}
		}
		current.Document["DateUpdated"] = stamp
		if err := updateRow(tx, current); err != nil {
			return err
		}
		updated = current
		return nil
	})
	if err != nil {
		return nil, err
	}
	return beanstalkDescription(updated, now)
}

// beanstalkConfigChange validates the configuration an update asks for
// (a template of the environment's application, option settings and
// removals) and reports whether the request asks for one. The change is
// never applied: its deployment fails like every other.
func (q *request) beanstalkConfigChange(tx querier, current row) (bool, error) {
	set, _ := beanstalkSpecs(q.input, "OptionSettings", true)
	remove, _ := beanstalkSpecs(q.input, "OptionsToRemove", false)
	name, hasTemplate := q.input["TemplateName"].(string)
	if !hasTemplate && len(set) == 0 && len(remove) == 0 {
		return false, nil
	}
	base, err := beanstalkStoredSettings(current.Document)
	if err != nil {
		return false, err
	}
	if hasTemplate {
		app := row{ID: current.Parent, Name: fmt.Sprint(current.Document["ApplicationName"])}
		template, err := q.beanstalkTemplate(tx, app, name)
		if err != nil {
			return false, err
		}
		if base, err = beanstalkStoredSettings(template.Document); err != nil {
			return false, err
		}
	}
	if _, err := beanstalkMerge(base, set, remove); err != nil {
		return false, err
	}
	return true, nil
}

func (q *request) beanstalkTerminate() (map[string]any, error) {
	found, err := q.beanstalkFind(q.e.store.db)
	if err != nil {
		return nil, err
	}
	now := q.now()
	var updated row
	err = q.commit(func(tx *sql.Tx) error {
		current, err := findARN(tx, "elasticbeanstalk", found.ARN)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (current.Seq != found.Seq || current.Kind != beanstalkEnvironments) {
			return invalid("No Environment found for the specified EnvironmentId or EnvironmentName.")
		}
		if err != nil {
			return err
		}
		view, err := beanstalkState(current, now)
		if err != nil {
			return err
		}
		if view.Status != "Ready" {
			return invalid("Environment named %s is in an invalid state for this operation. Must be Ready.", current.Name)
		}
		current.Document["Operation"] = map[string]any{"Kind": "terminate", "Started": now.UnixMilli()}
		current.Document["DateUpdated"] = now.Format(time.RFC3339Nano)
		if err := updateRow(tx, current); err != nil {
			return err
		}
		if err := q.beanstalkEvent(tx, current, now, "INFO", "terminateEnvironment is starting."); err != nil {
			return err
		}
		if err := q.beanstalkEvent(tx, current, now.Add(beanstalkWindow), "INFO", "Environment terminated: no instance existed to stop."); err != nil {
			return err
		}
		updated = current
		return nil
	})
	if err != nil {
		return nil, err
	}
	return beanstalkDescription(updated, now)
}

// beanstalkToken carries the position of the last item returned and a
// fingerprint of the request, so a token cannot be replayed with other filters.
func (q *request) beanstalkToken(scope string) (int64, int64, error) {
	token, ok := q.input["NextToken"].(string)
	if !ok {
		return 0, 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	parts := strings.Split(string(raw), ":")
	if err != nil || len(parts) != 4 || parts[0] != "eb1" || parts[1] != scope {
		return 0, 0, invalid("NextToken is not valid for this request.")
	}
	major, err1 := strconv.ParseInt(parts[2], 10, 64)
	minor, err2 := strconv.ParseInt(parts[3], 10, 64)
	if err1 != nil || err2 != nil || major < 0 || minor < 0 {
		return 0, 0, invalid("NextToken is not valid for this request.")
	}
	return major, minor, nil
}

// beanstalkMint encodes the last item returned: environments use the creation
// sequence alone, events the event time and sequence.
func beanstalkMint(scope string, major, minor int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte("eb1:" + scope + ":" + strconv.FormatInt(major, 10) + ":" + strconv.FormatInt(minor, 10)))
}

func (q *request) beanstalkScope() string {
	return fingerprint(q.input, "NextToken", "MaxRecords")[:16]
}

func (q *request) beanstalkDescribeEnvironments() (map[string]any, error) {
	app, _ := q.input["ApplicationName"].(string)
	pattern := q.beanstalkEnvARN("*", "*")
	if app != "" {
		pattern = q.beanstalkEnvARN(app, "*")
	}
	if err := q.authorize(pattern); err != nil {
		return nil, err
	}
	position, _, err := q.beanstalkToken(q.beanstalkScope())
	if err != nil {
		return nil, err
	}
	rows, err := q.beanstalkAll(q.readStore())
	if err != nil {
		return nil, err
	}
	want := func(member string) map[string]bool {
		set := map[string]bool{}
		items, _ := q.input[member].([]any)
		for _, item := range items {
			set[fmt.Sprint(item)] = true
		}
		return set
	}
	ids, names := want("EnvironmentIds"), want("EnvironmentNames")
	// An empty list selects nothing to filter by, as if the member were absent.
	byID, byName := len(ids) > 0, len(names) > 0
	version, hasVersion := q.input["VersionLabel"].(string)
	includeDeleted, _ := q.input["IncludeDeleted"].(bool)
	since, hasSince := q.input["IncludedDeletedBackTo"].(time.Time)
	limit := -1
	if n, ok := q.input["MaxRecords"].(int64); ok {
		limit = int(n)
	}
	now := q.now()
	items := []any{}
	var last int64
	more := false
	for _, r := range rows {
		if r.Seq <= position {
			continue
		}
		if app != "" && r.Document["ApplicationName"] != app || byID && !ids[r.ID] || byName && !names[r.Name] {
			continue
		}
		if have, _ := r.Document["VersionLabel"].(string); hasVersion && have != version {
			continue
		}
		view, err := beanstalkState(r, now)
		if err != nil {
			return nil, err
		}
		if view.Status == "Terminated" && (!includeDeleted || hasSince && view.Terminated < since.UnixMilli()) {
			continue
		}
		if limit >= 0 && len(items) == limit {
			more = true
			break
		}
		description, err := beanstalkDescription(r, now)
		if err != nil {
			return nil, err
		}
		items = append(items, description)
		last = r.Seq
	}
	out := map[string]any{"Environments": items}
	if more {
		out["NextToken"] = beanstalkMint(q.beanstalkScope(), last, 0)
	}
	return out, nil
}

func (q *request) beanstalkDescribeEvents() (map[string]any, error) {
	app, _ := q.input["ApplicationName"].(string)
	name, _ := q.input["EnvironmentName"].(string)
	pattern := q.beanstalkEnvARN("*", "*")
	switch {
	case app != "" && name != "":
		pattern = q.beanstalkEnvARN(app, name)
	case app != "":
		pattern = q.beanstalkEnvARN(app, "*")
	case name != "":
		pattern = q.beanstalkEnvARN("*", name)
	}
	if err := q.authorize(pattern); err != nil {
		return nil, err
	}
	atCursor, seqCursor, err := q.beanstalkToken(q.beanstalkScope())
	if err != nil {
		return nil, err
	}
	now := q.now()
	clauses, args := []string{"region=?", "at_ms<=?", "at_ms>=?"}, []any{q.region, now.UnixMilli(), now.Add(-beanstalkEventWindow).UnixMilli()}
	for member, column := range map[string]string{"ApplicationName": "application", "EnvironmentId": "environment_id", "EnvironmentName": "environment", "VersionLabel": "version"} {
		if value, ok := q.input[member].(string); ok {
			clauses, args = append(clauses, column+"=?"), append(args, value)
		}
	}
	if severity, ok := q.input["Severity"].(string); ok {
		var allowed []string
		for i, level := range beanstalkSeverity {
			if level == severity {
				allowed = beanstalkSeverity[i:]
			}
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(allowed)), ",")
		clauses = append(clauses, "severity IN ("+marks+")")
		for _, level := range allowed {
			args = append(args, level)
		}
	}
	if start, ok := q.input["StartTime"].(time.Time); ok {
		clauses, args = append(clauses, "at_ms>=?"), append(args, start.UnixMilli())
	}
	if end, ok := q.input["EndTime"].(time.Time); ok {
		clauses, args = append(clauses, "at_ms<?"), append(args, end.UnixMilli())
	}
	if _, paged := q.input["NextToken"]; paged {
		clauses, args = append(clauses, "(at_ms<? OR at_ms=? AND seq<?)"), append(args, atCursor, atCursor, seqCursor)
	}
	limit := beanstalkMaxEvents
	if n, ok := q.input["MaxRecords"].(int64); ok {
		limit = int(n)
	}
	rows, err := q.readStore().Query("SELECT seq,application,environment,version,at_ms,severity,message FROM aws_eb_events WHERE "+strings.Join(clauses, " AND ")+" ORDER BY at_ms DESC, seq DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var lastSeq, lastAt int64
	more := false
	for rows.Next() {
		var seq, at int64
		var application, environment, version, severity, message string
		if err := rows.Scan(&seq, &application, &environment, &version, &at, &severity, &message); err != nil {
			return nil, err
		}
		if len(items) == limit {
			more = true
			break
		}
		event := map[string]any{"EventDate": time.UnixMilli(at).UTC().Format(time.RFC3339Nano), "Message": message, "ApplicationName": application, "EnvironmentName": environment, "Severity": severity}
		if version != "" {
			event["VersionLabel"] = version
		}
		items = append(items, event)
		lastSeq, lastAt = seq, at
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Events": items}
	if more {
		out["NextToken"] = beanstalkMint(q.beanstalkScope(), lastAt, lastSeq)
	}
	return out, nil
}

// beanstalkDeleting refuses to delete an application or version that an
// environment still uses, and drops the events of a deleted application.
func (q *request) beanstalkDeleting(tx *sql.Tx, r row) error {
	now := q.now()
	rows, err := q.beanstalkAll(tx)
	if err != nil {
		return err
	}
	force, _ := q.input["TerminateEnvByForce"].(bool)
	for _, env := range rows {
		if env.Parent != r.ID && r.Kind == "application" || env.Parent != r.Parent && r.Kind == "applicationVersion" {
			continue
		}
		view, err := beanstalkState(env, now)
		if err != nil {
			return err
		}
		if view.Status == "Terminated" {
			continue
		}
		if r.Kind == "applicationVersion" {
			if have, _ := env.Document["VersionLabel"].(string); have != r.Name {
				continue
			}
			return &fault{kind: "dependents", code: "OperationInProgressException", message: fmt.Sprintf("Cannot delete the application version '%s' because it is deployed to the environment '%s'.", r.Name, env.Name)}
		}
		if !force {
			return &fault{kind: "dependents", code: "OperationInProgressException", message: fmt.Sprintf("Cannot delete the application '%s' because the environment '%s' is not terminated.", r.Name, env.Name)}
		}
	}
	if r.Kind == "application" {
		_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_eb_events WHERE region=? AND application=?", r.Region, r.Name)
	}
	return err
}
