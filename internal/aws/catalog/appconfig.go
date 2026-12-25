package catalog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// AppConfig hosted configuration versions and bounded rollouts.
//
// A deployment is one stored row. Its state, percentage and event log are
// derived on every read from the stored start time, the deployment strategy
// parameters copied at start and the engine clock: nothing advances in the
// background, so a restart cannot change what a read returns for a given time.

const appConfigSchemaSQL = `
CREATE TABLE IF NOT EXISTS aws_appconfig_versions(
 profile TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 number INTEGER NOT NULL, label TEXT, description TEXT NOT NULL, content_type TEXT NOT NULL,
 content BLOB NOT NULL, created_ms INTEGER NOT NULL, PRIMARY KEY(profile, number));
CREATE TABLE IF NOT EXISTS aws_appconfig_counters(
 owner TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('version','deployment')), next INTEGER NOT NULL CHECK(next>=1),
 PRIMARY KEY(owner, kind));
CREATE TABLE IF NOT EXISTS aws_appconfig_deployments(
 environment TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 number INTEGER NOT NULL, profile_id TEXT NOT NULL, strategy_id TEXT NOT NULL, config_name TEXT NOT NULL,
 version INTEGER NOT NULL, label TEXT, description TEXT NOT NULL,
 duration INTEGER NOT NULL, growth_type TEXT NOT NULL, growth REAL NOT NULL, bake INTEGER NOT NULL,
 started_ms INTEGER NOT NULL, stop TEXT CHECK(stop IN ('rolledBack','reverted')), stopped_ms INTEGER,
 PRIMARY KEY(environment, number), CHECK((stop IS NULL) = (stopped_ms IS NULL)));
`

const (
	acMaxVersionsPerProfile = 50
	acMaxHostedBytes        = 8 << 20
	acRevertWindow          = 72 * time.Hour
	acDefaultPage           = 50
	acAppConfigEnvDeploying = "DEPLOYING"
)

func (e *Engine) initAppConfig() error {
	_, err := e.store.db.Exec(appConfigSchemaSQL)
	return err
}

// acInvalidConfiguration carries the documented BadRequestException details.
type acInvalidConfiguration struct {
	failure    *fault
	violations []acViolation
}

func (e *acInvalidConfiguration) Error() string { return e.failure.message }
func (e *acInvalidConfiguration) Unwrap() error { return e.failure }

func acInvalid(message string, violations []acViolation) error {
	return &acInvalidConfiguration{failure: &fault{kind: "validation", code: "BadRequestException", message: message}, violations: violations}
}

// writeAppConfigTooLarge answers an oversized hosted version with the modeled
// PayloadTooLargeException. The limit is the simulator's request bound, not
// the official 2,048 KB quota; Size is the declared length when there is one.
func writeAppConfigTooLarge(w http.ResponseWriter, model *Model, declared int64) {
	body := map[string]any{"Message": "The configuration exceeds the simulator's 256 KiB request limit.", "Measure": "KILOBYTES", "Limit": float64(maxRequestBytes) / 1024}
	if declared > 0 {
		body["Size"] = float64(declared) / 1024
	}
	raw, _ := json.Marshal(body)
	w.Header().Set("X-Amzn-ErrorType", "PayloadTooLargeException")
	w.Header().Set("Content-Type", contentType(model))
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	_, _ = w.Write(raw)
}

// writeAppConfigInvalid answers with the modeled BadRequestException body,
// including the documented Reason and Details.InvalidConfiguration list.
func writeAppConfigInvalid(w http.ResponseWriter, model *Model, status int, e *acInvalidConfiguration) {
	details := make([]any, 0, len(e.violations))
	for _, v := range e.violations {
		item := map[string]any{"Type": "JSON_SCHEMA", "Constraint": v.Constraint, "Location": v.Location, "Reason": v.Reason}
		if v.Value != "" {
			item["Value"] = v.Value
		}
		details = append(details, item)
	}
	body, _ := json.Marshal(map[string]any{"Message": e.failure.message, "Reason": "InvalidConfiguration", "Details": map[string]any{"InvalidConfiguration": details}})
	w.Header().Set("X-Amzn-ErrorType", "BadRequestException")
	w.Header().Set("Content-Type", contentType(model))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// acVersion is one hosted configuration version.
type acVersion struct {
	Number      int64
	Label       sql.NullString
	Description string
	ContentType string
	Content     []byte
}

// acDeploy is one stored deployment with the strategy parameters it started with.
type acDeploy struct {
	Environment string
	Number      int64
	ProfileID   string
	StrategyID  string
	Name        string
	Version     int64
	Label       sql.NullString
	Description string
	Duration    int64
	GrowthType  string
	Growth      float64
	Bake        int64
	Started     time.Time
	Stop        string
	Stopped     time.Time
}

type acEvent struct {
	Type, By, Text string
	At             time.Time
}

// acView is a deployment evaluated at one instant.
type acView struct {
	State     string
	Percent   float64
	Completed *time.Time
	Events    []acEvent
}

const acDeployColumns = "environment,number,profile_id,strategy_id,config_name,version,label,description,duration,growth_type,growth,bake,started_ms,stop,stopped_ms"

type acScanner interface{ Scan(...any) error }

func acScanDeploy(s acScanner) (acDeploy, error) {
	var d acDeploy
	var started int64
	var stop sql.NullString
	var stopped sql.NullInt64
	if err := s.Scan(&d.Environment, &d.Number, &d.ProfileID, &d.StrategyID, &d.Name, &d.Version, &d.Label, &d.Description,
		&d.Duration, &d.GrowthType, &d.Growth, &d.Bake, &started, &stop, &stopped); err != nil {
		return d, err
	}
	d.Started = time.UnixMilli(started).UTC()
	if stop.Valid {
		d.Stop, d.Stopped = stop.String, time.UnixMilli(stopped.Int64).UTC()
	}
	return d, nil
}

func acLoadDeploy(db querier, environment string, number int64) (acDeploy, error) {
	return acScanDeploy(db.QueryRow("SELECT "+acDeployColumns+" FROM aws_appconfig_deployments WHERE environment=? AND number=?", environment, number))
}

func acLatestDeploy(db querier, environment string) (acDeploy, error) {
	return acScanDeploy(db.QueryRow("SELECT "+acDeployColumns+" FROM aws_appconfig_deployments WHERE environment=? ORDER BY number DESC LIMIT 1", environment))
}

func (d acDeploy) deployEnd() time.Time {
	return d.Started.Add(time.Duration(d.Duration) * time.Minute)
}
func (d acDeploy) bakeEnd() time.Time { return d.deployEnd().Add(time.Duration(d.Bake) * time.Minute) }

// percent is the documented linear schedule: the growth factor is added at
// evenly spaced steps, and the whole window ends at 100 percent.
func (d acDeploy) percent(at time.Time) float64 {
	elapsed := at.Sub(d.Started)
	total := time.Duration(d.Duration) * time.Minute
	if elapsed >= total {
		return 100
	}
	if elapsed <= 0 {
		return 0
	}
	interval := time.Duration(float64(total) * d.Growth / 100)
	return math.Min(100, float64(int64(elapsed/interval))*d.Growth)
}

// at evaluates the deployment at an instant on the engine clock.
func (d acDeploy) at(now time.Time) acView {
	limit := now
	if d.Stop != "" && d.Stopped.Before(limit) {
		limit = d.Stopped
	}
	events := []acEvent{{"DEPLOYMENT_STARTED", "USER", "Deployment started", d.Started}}
	total := time.Duration(d.Duration) * time.Minute
	if interval := time.Duration(float64(total) * d.Growth / 100); interval > 0 {
		for step := int64(1); ; step++ {
			t := d.Started.Add(time.Duration(step) * interval)
			pct := float64(step) * d.Growth
			if pct >= 100 || !t.Before(d.deployEnd()) || t.After(limit) {
				break
			}
			events = append(events, acEvent{"PERCENTAGE_UPDATED", "APPCONFIG", fmt.Sprintf("Configuration available to %s%% of clients", acPercentText(pct)), t})
		}
	}
	if !d.deployEnd().After(limit) {
		events = append(events, acEvent{"PERCENTAGE_UPDATED", "APPCONFIG", "Configuration available to 100% of clients", d.deployEnd()})
		if d.Bake > 0 {
			events = append(events, acEvent{"BAKE_TIME_STARTED", "APPCONFIG", "Deployment bake time started", d.deployEnd()})
		}
	}
	view := acView{Events: events}
	switch {
	case d.Stop == "rolledBack":
		view.State, view.Percent = "ROLLED_BACK", d.percent(d.Stopped)
		stopped := d.Stopped
		view.Completed = &stopped
		view.Events = append(view.Events, acEvent{"ROLLBACK_STARTED", "USER", "Deployment rollback started", d.Stopped}, acEvent{"ROLLBACK_COMPLETED", "USER", "Deployment rollback completed", d.Stopped})
		return view
	case !now.Before(d.bakeEnd()) || d.Stop == "reverted":
		view.State, view.Percent = "COMPLETE", 100
		done := d.bakeEnd()
		view.Completed = &done
		view.Events = append(view.Events, acEvent{"DEPLOYMENT_COMPLETED", "APPCONFIG", "Deployment completed", done})
		if d.Stop == "reverted" {
			view.State = "REVERTED"
			view.Events = append(view.Events, acEvent{"REVERT_COMPLETED", "USER", "Deployment reverted", d.Stopped})
		}
	case !now.Before(d.deployEnd()):
		view.State, view.Percent = "BAKING", 100
	default:
		view.State, view.Percent = "DEPLOYING", d.percent(now)
	}
	return view
}

func acPercentText(p float64) string { return strconv.FormatFloat(p, 'f', -1, 64) }

func (v acView) inProgress() bool { return v.State == "DEPLOYING" || v.State == "BAKING" }

// acEnvironmentState maps the latest deployment onto the documented
// environment states.
func acEnvironmentState(db querier, environment string, now time.Time, stored any) any {
	latest, err := acLatestDeploy(db, environment)
	if err != nil {
		return stored
	}
	switch view := latest.at(now); {
	case view.inProgress():
		return acAppConfigEnvDeploying
	case view.State == "ROLLED_BACK" || view.State == "REVERTED":
		return view.State
	}
	return "READY_FOR_DEPLOYMENT"
}

// acScope holds the resolved resources of one operation. A missing resource
// is reported only after every documented resource ARN was authorized.
type acScope struct {
	app, env, profile, strategy             row
	hasApp, hasEnv, hasProfile, hasStrategy bool
	appID, envID, profileID, strategyID     string
	arns                                    []string
	missing                                 []string
}

func (q *request) acARNPrefix() string {
	return "arn:aws:appconfig:" + q.region + ":" + q.e.cfg.Account + ":"
}

func (q *request) acResolve(env, profile, strategy bool) (*acScope, error) {
	s := &acScope{}
	db := q.e.store.db
	model, region := q.b.spec.Model, q.region
	lookup := func(kind, parent, id string) (row, bool, error) {
		r, err := find(db, model, region, kind, parent, id)
		if errors.Is(err, sql.ErrNoRows) {
			return row{}, false, nil
		}
		return r, err == nil, err
	}
	var err error
	s.appID, _ = q.input["ApplicationId"].(string)
	if s.app, s.hasApp, err = lookup("application", "", s.appID); err != nil {
		return nil, err
	}
	appID := s.appID
	if s.hasApp {
		appID = s.app.ID
	}
	s.arns = append(s.arns, q.acARNPrefix()+"application/"+appID)
	if !s.hasApp {
		s.missing = append(s.missing, "application "+s.appID)
	}
	if env {
		s.envID, _ = q.input["EnvironmentId"].(string)
		if s.hasApp {
			if s.env, s.hasEnv, err = lookup("environment", s.app.ID, s.envID); err != nil {
				return nil, err
			}
		}
		id := s.envID
		if s.hasEnv {
			id = s.env.ID
		} else {
			s.missing = append(s.missing, "environment "+s.envID)
		}
		s.arns = append(s.arns, q.acARNPrefix()+"application/"+appID+"/environment/"+id)
	}
	if profile {
		s.profileID, _ = q.input["ConfigurationProfileId"].(string)
		if s.hasApp {
			if s.profile, s.hasProfile, err = lookup("configurationProfile", s.app.ID, s.profileID); err != nil {
				return nil, err
			}
		}
		id := s.profileID
		if s.hasProfile {
			id = s.profile.ID
		} else {
			s.missing = append(s.missing, "configuration profile "+s.profileID)
		}
		s.arns = append(s.arns, q.acARNPrefix()+"application/"+appID+"/configurationprofile/"+id)
	}
	if strategy {
		s.strategyID, _ = q.input["DeploymentStrategyId"].(string)
		if s.strategy, s.hasStrategy, err = lookup("deploymentStrategy", "", s.strategyID); err != nil {
			return nil, err
		}
		id := s.strategyID
		if s.hasStrategy {
			id = s.strategy.ID
		} else if !strings.HasPrefix(s.strategyID, "AppConfig.") {
			s.missing = append(s.missing, "deployment strategy "+s.strategyID)
		}
		s.arns = append(s.arns, q.acARNPrefix()+"deploymentstrategy/"+id)
	}
	return s, nil
}

// acAuthorize evaluates the action against every resource the AWS Service
// Authorization Reference lists as required for it, from one policy snapshot.
// An explicit denial on any of them wins, and every one must be allowed.
func (q *request) acAuthorize(arns ...string) error {
	action := q.b.spec.IAMPrefix + ":" + q.op.action()
	var decide func(action, resource string) string
	var failure error
	if q.e.cfg.AuthorizeSnapshot != nil {
		snapshot, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
		if err != nil {
			return err
		}
		if snapshot == nil {
			return errors.New("appconfig authorization received an empty policy snapshot")
		}
		decide = snapshot
	} else {
		decide = func(action, resource string) string {
			decision, err := q.e.cfg.Authorize(q.ctx, q.principal, action, resource)
			if err != nil && failure == nil {
				failure = err
			}
			return decision
		}
	}
	decisions := make([]string, len(arns))
	for i, arn := range arns {
		decisions[i] = decide(action, arn)
	}
	if failure != nil {
		return failure
	}
	for _, decision := range decisions {
		if decision != "allowed" && decision != "implicitDeny" {
			return q.checkDecision(decision)
		}
	}
	for _, decision := range decisions {
		if decision == "implicitDeny" {
			return q.checkDecision("implicitDeny")
		}
	}
	return q.checkDecision("allowed")
}

func (q *request) acNotFound(s *acScope) error {
	if len(s.missing) == 0 {
		return nil
	}
	return &fault{kind: "notfound", message: fmt.Sprintf("The %s does not exist.", s.missing[0])}
}

// acAuthorized authorizes the scope plus extra ARNs, then reports a missing
// resource, so a denied caller cannot learn whether a resource exists.
func (q *request) acAuthorized(s *acScope, extra ...string) error {
	if err := q.acAuthorize(append(append([]string{}, s.arns...), extra...)...); err != nil {
		return err
	}
	return q.acNotFound(s)
}

func acNumber64(value any) float64 {
	number, _ := value.(json.Number)
	f, _ := number.Float64()
	return f
}

// acReadVersion resolves a hosted configuration version by number or by the
// label that the official pattern keeps disjoint from numbers.
func acReadVersion(db querier, profile, reference string) (acVersion, error) {
	var query string
	var arg any
	if number, err := strconv.ParseInt(reference, 10, 64); err == nil {
		query, arg = "SELECT number,label,description,content_type,content FROM aws_appconfig_versions WHERE profile=? AND number=?", number
	} else {
		query, arg = "SELECT number,label,description,content_type,content FROM aws_appconfig_versions WHERE profile=? AND label=? ORDER BY number DESC", reference
	}
	rows, err := db.Query(query, profile, arg)
	if err != nil {
		return acVersion{}, err
	}
	defer rows.Close()
	var found []acVersion
	for rows.Next() {
		var v acVersion
		if err := rows.Scan(&v.Number, &v.Label, &v.Description, &v.ContentType, &v.Content); err != nil {
			return v, err
		}
		found = append(found, v)
	}
	if err := rows.Err(); err != nil {
		return acVersion{}, err
	}
	switch len(found) {
	case 0:
		return acVersion{}, &fault{kind: "notfound", message: fmt.Sprintf("The hosted configuration version %s does not exist.", reference)}
	case 1:
		return found[0], nil
	}
	return acVersion{}, invalid("The version label %s names several hosted versions; use the version number.", reference)
}

// acValidate runs the profile's validators against one version.
func acValidate(profile row, v acVersion) error {
	validators, _ := profile.Document["Validators"].([]any)
	for _, raw := range validators {
		validator, _ := raw.(map[string]any)
		if validator["Type"] == "LAMBDA" {
			return &fault{kind: "unsupported", message: "The configuration profile has a LAMBDA validator, which the simulator cannot invoke."}
		}
		// The only other documented validator type is JSON_SCHEMA.
		text, _ := validator["Content"].(string)
		schema, err := acCompileSchema(text)
		if err != nil {
			// A validator stored by an earlier release can use a keyword this release refuses.
			// It answers like any failed validation, never as an internal error.
			return acInvalid("The stored JSON_SCHEMA validator is not supported by this release of the simulator.",
				[]acViolation{{Constraint: "validator", Location: "#", Reason: err.Error()}})
		}
		instance, err := acParseJSON(v.Content)
		var violations []acViolation
		if err != nil {
			violations = []acViolation{{Constraint: "JSON", Location: "#", Reason: err.Error()}}
		} else {
			violations = schema.validate(instance)
		}
		if len(violations) > 0 {
			return acInvalid(fmt.Sprintf("The configuration does not satisfy the JSON_SCHEMA validator (%d violation(s)).", len(violations)), violations)
		}
	}
	return nil
}

// acRequireHosted refuses profiles whose content the simulator cannot read.
func acRequireHosted(profile row) error {
	if profile.Document["LocationUri"] != "hosted" {
		return &fault{kind: "unsupported", message: "Only configuration profiles in the hosted configuration store are supported; the simulator never reads an external LocationUri."}
	}
	return nil
}

// appConfigValidators checks every stored validator when a profile is
// created or updated, so that a stored schema is always evaluable.
func appConfigValidators(input map[string]any) error {
	list, _ := input["Validators"].([]any)
	for _, raw := range list {
		validator, _ := raw.(map[string]any)
		if validator["Type"] != "JSON_SCHEMA" {
			continue
		}
		text, _ := validator["Content"].(string)
		if _, err := acCompileSchema(text); err != nil {
			return Failure("BadRequestException", "The JSON_SCHEMA validator is not supported: "+err.Error()+".")
		}
	}
	return nil
}

// acOutput projects a result onto the operation's official output shape.
func (q *request) acOutput(output map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(output)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid appconfig output")
	}
	return value.(map[string]any), nil
}

func acTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// acDeployment renders the Deployment structure.
func (q *request) acDeployment(app string, d acDeploy, now time.Time, location string) map[string]any {
	view := d.at(now)
	_, env, _ := strings.Cut(d.Environment, "/environment/")
	out := map[string]any{
		"ApplicationId": app, "EnvironmentId": env, "DeploymentStrategyId": d.StrategyID, "ConfigurationProfileId": d.ProfileID,
		"DeploymentNumber": d.Number, "ConfigurationName": d.Name, "ConfigurationLocationUri": location,
		"ConfigurationVersion": strconv.FormatInt(d.Version, 10), "DeploymentDurationInMinutes": d.Duration,
		"GrowthType": d.GrowthType, "GrowthFactor": d.Growth, "FinalBakeTimeInMinutes": d.Bake, "State": view.State,
		"PercentageComplete": view.Percent, "StartedAt": acTime(d.Started), "AppliedExtensions": []any{},
	}
	if d.Description != "" {
		out["Description"] = d.Description
	}
	if d.Label.Valid {
		out["VersionLabel"] = d.Label.String
	}
	if view.Completed != nil {
		out["CompletedAt"] = acTime(*view.Completed)
	}
	events := make([]any, 0, len(view.Events))
	for _, e := range view.Events {
		events = append(events, map[string]any{"EventType": e.Type, "TriggeredBy": e.By, "Description": e.Text, "OccurredAt": acTime(e.At)})
	}
	out["EventLog"] = events
	return out
}

func (q *request) acSummary(d acDeploy, now time.Time) map[string]any {
	view := d.at(now)
	out := map[string]any{
		"DeploymentNumber": d.Number, "ConfigurationName": d.Name, "ConfigurationVersion": strconv.FormatInt(d.Version, 10),
		"DeploymentDurationInMinutes": d.Duration, "GrowthType": d.GrowthType, "GrowthFactor": d.Growth,
		"FinalBakeTimeInMinutes": d.Bake, "State": view.State, "PercentageComplete": view.Percent, "StartedAt": acTime(d.Started),
	}
	if d.Label.Valid {
		out["VersionLabel"] = d.Label.String
	}
	if view.Completed != nil {
		out["CompletedAt"] = acTime(*view.Completed)
	}
	return out
}

func (q *request) acVersionOutput(app, profile string, v acVersion) map[string]any {
	out := map[string]any{"ApplicationId": app, "ConfigurationProfileId": profile, "VersionNumber": v.Number, "ContentType": v.ContentType,
		"Content": v.Content}
	if v.Description != "" {
		out["Description"] = v.Description
	}
	if v.Label.Valid {
		out["VersionLabel"] = v.Label.String
	}
	return out
}

// acPage applies the signed page token to a descending number list.
func (q *request) acPage(scope string) (limit int, after int64, err error) {
	limit = acDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	after = math.MaxInt64
	if token, ok := q.input["NextToken"].(string); ok {
		n, valid := pageAfter(token, q.op.Name, q.region, scope)
		if !valid || n < 1 {
			return 0, 0, invalid("The page token does not match this read.")
		}
		after = n
	}
	return limit, after, nil
}

// acHandle projects the result of one operation onto its official output shape.
func acHandle(operation func(*request) (map[string]any, error)) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		out, err := operation(q)
		if err != nil || q.official.Output == "" {
			return out, err
		}
		projected, err := q.acOutput(out)
		if err != nil {
			return nil, err
		}
		// The hosted configuration content is the raw blob payload: keep its
		// bytes, which the JSON projection above would turn into base64 text.
		if content, ok := out["Content"].([]byte); ok {
			projected["Content"] = content
		}
		return projected, nil
	}
}

func (q *request) acVersionRequest() (*acScope, error) {
	s, err := q.acResolve(false, true, false)
	if err != nil {
		return nil, err
	}
	return s, q.acAuthorized(s)
}

// acText refuses control characters in a stored text member.
func acText(name, text string) error {
	for _, r := range text {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return invalid("%s must not contain control characters.", name)
		}
	}
	return nil
}

func acASCII(text string) bool {
	for _, r := range text {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func (q *request) acCreateVersion() (map[string]any, error) {
	s, err := q.acVersionRequest()
	if err != nil {
		return nil, err
	}
	content, _ := q.input["Content"].([]byte)
	description, _ := q.input["Description"].(string)
	if !acASCII(description) {
		return nil, invalid("Description supports only ASCII characters.")
	}
	label, hasLabel := q.input["VersionLabel"].(string)
	contentType, _ := q.input["ContentType"].(string)
	for name, text := range map[string]string{"Description": description, "VersionLabel": label, "ContentType": contentType} {
		if err := acText(name, text); err != nil {
			return nil, err
		}
	}
	var created acVersion
	err = q.commit(func(tx *sql.Tx) error {
		profile, err := acCurrent(tx, q.b.spec.Model, s.profile, true)
		if err != nil {
			return err
		}
		if err := acRequireHosted(profile); err != nil {
			return err
		}
		if profile.Document["Type"] == "AWS.AppConfig.FeatureFlags" {
			return &fault{kind: "unsupported", message: "Feature flag content is validated against an AppConfig schema that the simulator does not reproduce, so hosted versions of feature flag profiles are refused."}
		}
		if profile.Document["KmsKeyIdentifier"] != nil {
			return &fault{kind: "unsupported", message: "The profile names a KmsKeyIdentifier, but the simulator never encrypts hosted content with KMS."}
		}
		var latest, count, total int64
		if err := tx.QueryRow("SELECT COALESCE(MAX(number),0), COUNT(*) FROM aws_appconfig_versions WHERE profile=?", profile.ARN).Scan(&latest, &count); err != nil {
			return err
		}
		if expected, ok := q.input["LatestVersionNumber"].(int64); ok && expected != latest {
			return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf("The latest hosted configuration version is %d, not %d.", latest, expected)}
		}
		if count >= acMaxVersionsPerProfile {
			return &fault{kind: "limit", message: fmt.Sprintf("The simulator keeps at most %d hosted configuration versions per profile.", acMaxVersionsPerProfile)}
		}
		if err := tx.QueryRow("SELECT COALESCE(SUM(length(content)),0) FROM aws_appconfig_versions").Scan(&total); err != nil {
			return err
		}
		if total+int64(len(content)) > acMaxHostedBytes {
			return &fault{kind: "limit", message: "The simulator's hosted configuration storage budget for this team is exhausted."}
		}
		next := int64(1)
		if err := tx.QueryRow("SELECT next FROM aws_appconfig_counters WHERE owner=? AND kind='version'", profile.ARN).Scan(&next); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec("INSERT INTO aws_appconfig_counters(owner,kind,next) VALUES(?, 'version', ?) ON CONFLICT(owner,kind) DO UPDATE SET next=excluded.next", profile.ARN, next+1); err != nil {
			return err
		}
		var labelArg any
		if hasLabel {
			labelArg = label
		}
		if _, err := tx.Exec("INSERT INTO aws_appconfig_versions(profile,number,label,description,content_type,content,created_ms) VALUES(?,?,?,?,?,?,?)",
			profile.ARN, next, labelArg, description, contentType, content, q.now().UnixMilli()); err != nil {
			return err
		}
		created = acVersion{Number: next, Description: description, ContentType: contentType, Content: content}
		if hasLabel {
			created.Label = sql.NullString{String: label, Valid: true}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.acVersionOutput(s.app.ID, s.profile.ID, created), nil
}

func (q *request) acGetVersion() (map[string]any, error) {
	s, err := q.acVersionRequest()
	if err != nil {
		return nil, err
	}
	number, _ := q.input["VersionNumber"].(int64)
	v, err := acReadVersion(q.e.store.db, s.profile.ARN, strconv.FormatInt(number, 10))
	if err != nil {
		return nil, err
	}
	return q.acVersionOutput(s.app.ID, s.profile.ID, v), nil
}

func (q *request) acListVersions() (map[string]any, error) {
	s, err := q.acVersionRequest()
	if err != nil {
		return nil, err
	}
	label, filtered := q.input["VersionLabel"].(string)
	limit, after, err := q.acPage(fingerprint(map[string]any{"profile": s.profile.ARN, "label": label}))
	if err != nil {
		return nil, err
	}
	query := "SELECT number,label,description,content_type FROM aws_appconfig_versions WHERE profile=? AND number<?"
	args := []any{s.profile.ARN, after}
	if filtered {
		// A trailing asterisk filters by prefix; otherwise only an exact match is returned.
		if prefix, wildcard := strings.CutSuffix(label, "*"); wildcard {
			query += " AND substr(label,1,?)=?"
			args = append(args, utf8.RuneCountInString(prefix), prefix)
		} else {
			query += " AND label=?"
			args = append(args, label)
		}
	}
	rows, err := q.e.store.db.Query(query+" ORDER BY number DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last int64
	more := false
	for rows.Next() {
		var v acVersion
		if err := rows.Scan(&v.Number, &v.Label, &v.Description, &v.ContentType); err != nil {
			return nil, err
		}
		if len(items) == limit {
			more = true
			break
		}
		item := map[string]any{"ApplicationId": s.app.ID, "ConfigurationProfileId": s.profile.ID, "VersionNumber": v.Number, "ContentType": v.ContentType}
		if v.Description != "" {
			item["Description"] = v.Description
		}
		if v.Label.Valid {
			item["VersionLabel"] = v.Label.String
		}
		items, last = append(items, item), v.Number
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Items": items}
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, fingerprint(map[string]any{"profile": s.profile.ARN, "label": label}), last)
	}
	return out, nil
}

func (q *request) acDeleteVersion() (map[string]any, error) {
	s, err := q.acVersionRequest()
	if err != nil {
		return nil, err
	}
	number, _ := q.input["VersionNumber"].(int64)
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := acReadVersion(tx, s.profile.ARN, strconv.FormatInt(number, 10)); err != nil {
			return err
		}
		rows, err := tx.Query("SELECT "+acDeployColumns+" FROM aws_appconfig_deployments WHERE environment LIKE ? AND profile_id=? AND version=? AND stop IS NULL",
			s.app.ARN+"/environment/%", s.profile.ID, number)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			d, err := acScanDeploy(rows)
			if err != nil {
				return err
			}
			if d.at(q.now()).inProgress() {
				return &fault{kind: "conflict", code: "ConflictException", message: "The hosted configuration version is part of a deployment in progress."}
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM aws_appconfig_versions WHERE profile=? AND number=?", s.profile.ARN, number)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) acValidateConfiguration() (map[string]any, error) {
	s, err := q.acVersionRequest()
	if err != nil {
		return nil, err
	}
	reference, _ := q.input["ConfigurationVersion"].(string)
	if err := acRequireHosted(s.profile); err != nil {
		return nil, err
	}
	v, err := acReadVersion(q.e.store.db, s.profile.ARN, reference)
	if err != nil {
		return nil, err
	}
	return map[string]any{}, acValidate(s.profile, v)
}

func (q *request) acStartDeployment() (map[string]any, error) {
	s, err := q.acResolve(true, true, true)
	if err != nil {
		return nil, err
	}
	if err := q.acAuthorized(s); err != nil {
		return nil, err
	}
	if tags, _ := q.input["Tags"].(map[string]any); len(tags) > 0 {
		return nil, &fault{kind: "unsupported", message: "Tags on a deployment are not supported by the simulator."}
	}
	if _, ok := q.input["KmsKeyIdentifier"]; ok {
		return nil, &fault{kind: "unsupported", message: "KmsKeyIdentifier is not supported: the simulator never encrypts hosted content with KMS."}
	}
	if params, _ := q.input["DynamicExtensionParameters"].(map[string]any); len(params) > 0 {
		return nil, &fault{kind: "unsupported", message: "DynamicExtensionParameters are not supported: AppConfig extensions are not implemented."}
	}
	if !s.hasStrategy {
		return nil, &fault{kind: "unsupported", message: "Predefined AppConfig.* deployment strategies are not supported; create a custom deployment strategy."}
	}
	reference, _ := q.input["ConfigurationVersion"].(string)
	description, _ := q.input["Description"].(string)
	if err := acText("Description", description); err != nil {
		return nil, err
	}
	if err := acRequireHosted(s.profile); err != nil {
		return nil, err
	}
	growthType, _ := s.strategy.Document["GrowthType"].(string)
	if growthType == "" {
		growthType = "LINEAR"
	}
	if growthType != "LINEAR" {
		return nil, &fault{kind: "unsupported", message: "Only LINEAR deployment strategies are supported: the documentation gives the step percentages of EXPONENTIAL growth but not their timing."}
	}
	// Validation is bounded but is still the longest step, so it runs before
	// the write transaction and the transaction proves nothing changed since.
	version, err := acReadVersion(q.e.store.db, s.profile.ARN, reference)
	if err != nil {
		return nil, err
	}
	if err := acValidate(s.profile, version); err != nil {
		return nil, err
	}
	if q.e.acHook != nil {
		q.e.acHook("validated")
	}
	var started acDeploy
	var location string
	err = q.commit(func(tx *sql.Tx) error {
		env, err := acCurrent(tx, q.b.spec.Model, s.env, false)
		if err != nil {
			return err
		}
		profile, err := acCurrent(tx, q.b.spec.Model, s.profile, true)
		if err != nil {
			return err
		}
		strategy, err := acCurrent(tx, q.b.spec.Model, s.strategy, true)
		if err != nil {
			return err
		}
		again, err := acReadVersion(tx, profile.ARN, strconv.FormatInt(version.Number, 10))
		var gone *fault
		if err != nil && !errors.As(err, &gone) {
			return err
		}
		if err != nil || !bytes.Equal(again.Content, version.Content) {
			return &fault{kind: "conflict", code: "ConflictException", message: "The hosted configuration version changed while it was validated."}
		}
		if latest, err := acLatestDeploy(tx, env.ARN); err == nil {
			if latest.at(q.now()).inProgress() {
				return &fault{kind: "conflict", code: "ConflictException", message: "A deployment is already in progress for this environment."}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		next := int64(1)
		if err := tx.QueryRow("SELECT next FROM aws_appconfig_counters WHERE owner=? AND kind='deployment'", env.ARN).Scan(&next); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec("INSERT INTO aws_appconfig_counters(owner,kind,next) VALUES(?, 'deployment', ?) ON CONFLICT(owner,kind) DO UPDATE SET next=excluded.next", env.ARN, next+1); err != nil {
			return err
		}
		growth := acNumber64(strategy.Document["GrowthFactor"])
		started = acDeploy{Environment: env.ARN, Number: next, ProfileID: profile.ID, StrategyID: strategy.ID, Name: profile.Name, Version: version.Number,
			Label: version.Label, Description: description, Duration: int64(acNumber64(strategy.Document["DeploymentDurationInMinutes"])),
			GrowthType: growthType, Growth: growth, Bake: int64(acNumber64(strategy.Document["FinalBakeTimeInMinutes"])), Started: q.now()}
		location, _ = profile.Document["LocationUri"].(string)
		var label any
		if started.Label.Valid {
			label = started.Label.String
		}
		_, err = tx.Exec("INSERT INTO aws_appconfig_deployments("+acDeployColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,NULL,NULL)",
			started.Environment, started.Number, started.ProfileID, started.StrategyID, started.Name, started.Version, label, started.Description,
			started.Duration, started.GrowthType, started.Growth, started.Bake, started.Started.UnixMilli())
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.acDeployment(s.app.ID, started, q.now(), location), nil
}

// acCurrent re-reads a resource in the write transaction. A resource that was
// deleted, or whose settings changed (when strict) since the request was
// authorized and validated, is a conflict, so the request commits nothing.
func acCurrent(tx *sql.Tx, service string, seen row, strict bool) (row, error) {
	current, err := findARN(tx, service, seen.ARN)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "conflict", code: "ConflictException", message: "The " + seen.Kind + " was deleted while the request ran."}
	}
	if err != nil {
		return row{}, err
	}
	if strict && current.Generation != seen.Generation {
		return row{}, &fault{kind: "conflict", code: "ConflictException", message: "The " + seen.Kind + " changed while the request ran."}
	}
	return current, nil
}

// acDeploymentTarget authorizes against the application, environment and
// deployment ARNs and loads the stored deployment.
func (q *request) acDeploymentTarget() (*acScope, acDeploy, error) {
	s, err := q.acResolve(true, false, false)
	if err != nil {
		return nil, acDeploy{}, err
	}
	number, _ := q.input["DeploymentNumber"].(int64)
	envARN := q.acARNPrefix() + "application/" + s.appID + "/environment/" + s.envID
	if s.hasEnv {
		envARN = s.env.ARN
	}
	if err := q.acAuthorized(s, envARN+"/deployment/"+strconv.FormatInt(number, 10)); err != nil {
		return nil, acDeploy{}, err
	}
	d, err := acLoadDeploy(q.e.store.db, s.env.ARN, number)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, acDeploy{}, &fault{kind: "notfound", message: fmt.Sprintf("The deployment %d does not exist.", number)}
	}
	return s, d, err
}

func (q *request) acLocation(db querier, d acDeploy, s *acScope) string {
	profile, err := find(db, q.b.spec.Model, q.region, "configurationProfile", s.app.ID, d.ProfileID)
	if err != nil {
		// The profile was deleted after the rollout finished; the record keeps its name.
		return "hosted"
	}
	location, _ := profile.Document["LocationUri"].(string)
	return location
}

func (q *request) acGetDeployment() (map[string]any, error) {
	s, d, err := q.acDeploymentTarget()
	if err != nil {
		return nil, err
	}
	return q.acDeployment(s.app.ID, d, q.now(), q.acLocation(q.e.store.db, d, s)), nil
}

func (q *request) acListDeployments() (map[string]any, error) {
	s, err := q.acResolve(true, false, false)
	if err != nil {
		return nil, err
	}
	if err := q.acAuthorized(s); err != nil {
		return nil, err
	}
	scope := fingerprint(map[string]any{"environment": s.env.ARN})
	limit, after, err := q.acPage(scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.Query("SELECT "+acDeployColumns+" FROM aws_appconfig_deployments WHERE environment=? AND number<? ORDER BY number DESC LIMIT ?", s.env.ARN, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := q.now()
	items := []any{}
	var last int64
	more := false
	for rows.Next() {
		d, err := acScanDeploy(rows)
		if err != nil {
			return nil, err
		}
		if len(items) == limit {
			more = true
			break
		}
		items, last = append(items, q.acSummary(d, now)), d.Number
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Items": items}
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, last)
	}
	return out, nil
}

func (q *request) acStopDeployment() (map[string]any, error) {
	s, d, err := q.acDeploymentTarget()
	if err != nil {
		return nil, err
	}
	allow, _ := q.input["AllowRevert"].(bool)
	if q.e.acHook != nil {
		q.e.acHook("stopping")
	}
	var stopped acDeploy
	err = q.commit(func(tx *sql.Tx) error {
		current, err := acLoadDeploy(tx, d.Environment, d.Number)
		if errors.Is(err, sql.ErrNoRows) {
			return &fault{kind: "notfound", message: fmt.Sprintf("The deployment %d does not exist.", d.Number)}
		}
		if err != nil {
			return err
		}
		now := q.now()
		view := current.at(now)
		kind := ""
		switch {
		case current.Stop != "":
			return invalid("The deployment is already %s.", view.State)
		case view.State == "DEPLOYING":
			kind = "rolledBack"
		case !allow:
			return invalid("StopDeployment without AllowRevert works only on a DEPLOYING deployment; this deployment is %s.", view.State)
		case view.State == "BAKING":
			kind = "rolledBack"
		default:
			if now.Sub(*view.Completed) > acRevertWindow {
				return invalid("A completed deployment can be reverted only within 72 hours of completion.")
			}
			latest, err := acLatestDeploy(tx, current.Environment)
			if err != nil {
				return err
			}
			if latest.Number != current.Number {
				return invalid("Only the latest deployment of an environment can be reverted.")
			}
			kind = "reverted"
		}
		// One connection serializes the transaction, so exactly one row changes.
		if err := exactlyOne(tx.Exec("UPDATE aws_appconfig_deployments SET stop=?, stopped_ms=? WHERE environment=? AND number=? AND stop IS NULL", kind, now.UnixMilli(), current.Environment, current.Number)); err != nil {
			return err
		}
		stopped = current
		stopped.Stop, stopped.Stopped = kind, now
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.acDeployment(s.app.ID, stopped, q.now(), q.acLocation(q.e.store.db, stopped, s)), nil
}

// acEnvironmentRead serves the generic environment reads and replaces the
// stored state by the one derived from the latest deployment.
func (q *request) acEnvironmentRead() (map[string]any, error) {
	var out map[string]any
	var err error
	if q.op.Kind == List {
		out, err = q.list()
	} else {
		out, err = q.read()
	}
	if err != nil {
		return nil, err
	}
	now := q.now()
	patch := func(item map[string]any) {
		app, _ := item["ApplicationId"].(string)
		id, _ := item["Id"].(string)
		if app != "" && id != "" {
			arn := q.acARNPrefix() + "application/" + app + "/environment/" + id
			item["State"] = acEnvironmentState(q.e.store.db, arn, now, item["State"])
		}
	}
	if items, ok := out["Items"].([]any); ok {
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				patch(m)
			}
		}
	} else {
		patch(out)
	}
	return out, nil
}

// appConfigDeleteGuard refuses to delete a resource that a rollout in
// progress depends on. It runs in the deleting transaction.
func (q *request) appConfigDeleteGuard(tx *sql.Tx, r row) error {
	var query string
	var args []any
	prefix := q.acARNPrefix() + "application/"
	switch r.Kind {
	case "environment":
		query, args = "SELECT "+acDeployColumns+" FROM aws_appconfig_deployments WHERE environment=? AND stop IS NULL", []any{r.ARN}
	case "configurationProfile":
		query, args = "SELECT "+acDeployColumns+" FROM aws_appconfig_deployments WHERE environment LIKE ? AND profile_id=? AND stop IS NULL", []any{prefix + r.Parent + "/environment/%", r.ID}
	case "deploymentStrategy":
		query, args = "SELECT "+acDeployColumns+" FROM aws_appconfig_deployments WHERE environment LIKE ? AND strategy_id=? AND stop IS NULL", []any{prefix + "%", r.ID}
	default:
		return nil
	}
	rows, err := tx.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		d, err := acScanDeploy(rows)
		if err != nil {
			return err
		}
		if d.at(q.now()).inProgress() {
			return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf("The %s is used by a deployment in progress; stop the deployment first.", r.Kind)}
		}
	}
	return rows.Err()
}
