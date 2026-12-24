package catalog

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Amazon Managed Service for Prometheus keeps its alert manager definitions,
// ingested samples, the samples of recording rules and the state of each rule
// group in its own tables. Every row hangs off the workspace or namespace row
// of aws_catalog_resources, so deleting a workspace deletes them in the same
// transaction. Recorded samples have tables of their own: they have their own
// bounds and are removed first, which must never touch a sample someone wrote.
const ampSchema = `
CREATE TABLE IF NOT EXISTS aws_amp_alertmanager(
 workspace TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 data BLOB NOT NULL, token TEXT NOT NULL, created_ms INTEGER NOT NULL, modified_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_amp_series(
 id INTEGER PRIMARY KEY, workspace TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 labels TEXT NOT NULL, UNIQUE(workspace, labels));
CREATE TABLE IF NOT EXISTS aws_amp_samples(
 series INTEGER NOT NULL REFERENCES aws_amp_series(id) ON DELETE CASCADE,
 ts_ms INTEGER NOT NULL, bits INTEGER NOT NULL, PRIMARY KEY(series, ts_ms)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS aws_amp_samples_by_time ON aws_amp_samples(ts_ms);
CREATE TABLE IF NOT EXISTS aws_amp_recorded_series(
 id INTEGER PRIMARY KEY, workspace TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 labels TEXT NOT NULL, UNIQUE(workspace, labels));
CREATE TABLE IF NOT EXISTS aws_amp_recorded_samples(
 series INTEGER NOT NULL REFERENCES aws_amp_recorded_series(id) ON DELETE CASCADE,
 ts_ms INTEGER NOT NULL, bits INTEGER NOT NULL, PRIMARY KEY(series, ts_ms)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS aws_amp_recorded_samples_by_time ON aws_amp_recorded_samples(ts_ms);
CREATE TABLE IF NOT EXISTS aws_amp_rule_groups(
 namespace TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, name TEXT NOT NULL,
 version TEXT NOT NULL, evaluated_ms INTEGER NOT NULL, state TEXT NOT NULL, PRIMARY KEY(namespace, name)) WITHOUT ROWID;
`

// The minimum rule evaluation interval is a documented quota
// (AMP_quotas.html). The documented 1,000,000-byte file quotas need no check:
// the catalog's 256 KiB request body bound refuses larger files first.
const (
	ampMinInterval     = 30 * time.Second
	ampDefaultInterval = time.Minute
)

func (e *Engine) initManagedPrometheus() error {
	_, err := e.store.db.Exec(ampSchema)
	return err
}

func (q *request) ampWorkspaceARN(id string) string {
	return q.formatARN(q.b.spec.resource("workspace"), id, "", nil)
}

// ampWorkspace reads the workspace row inside the caller's transaction.
func ampWorkspace(tx *sql.Tx, arn string) (row, error) {
	r, err := findARN(tx, "amp", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.Kind != "workspace" {
		return row{}, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The workspace does not exist."}
	}
	return r, err
}

// ampAlertManager serves the four alert manager definition operations. The
// definition is one row per workspace; notifications are never sent.
func ampAlertManager(q *request) (map[string]any, error) {
	arn := q.ampWorkspaceARN(dataText(q.input["workspaceId"]))
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	data, _ := q.input["data"].([]byte)
	token := dataText(q.input["clientToken"])
	now := q.now().UnixMilli()
	var out map[string]any
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := ampWorkspace(tx, arn); err != nil {
		return nil, err
	}
	var stored []byte
	var storedToken string
	var created, modified int64
	err = tx.QueryRowContext(q.ctx, "SELECT data,token,created_ms,modified_ms FROM aws_amp_alertmanager WHERE workspace=?", arn).Scan(&stored, &storedToken, &created, &modified)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	missing := &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The workspace has no alert manager definition."}
	active := map[string]any{"status": map[string]any{"statusCode": "ACTIVE"}}
	switch q.op.Name {
	case "DescribeAlertManagerDefinition":
		if !exists {
			return nil, missing
		}
		out = map[string]any{"alertManagerDefinition": map[string]any{"status": map[string]any{"statusCode": "ACTIVE"},
			"data": base64.StdEncoding.EncodeToString(stored), "createdAt": time.UnixMilli(created).UTC(), "modifiedAt": time.UnixMilli(modified).UTC()}}
		return q.ampProject(out)
	case "CreateAlertManagerDefinition":
		if exists {
			// The SDK fills clientToken; a retry with the same token and
			// definition answers as the original call did.
			if token != "" && token == storedToken && bytes.Equal(stored, data) {
				return q.ampProject(active)
			}
			return nil, &fault{kind: "conflict", code: "ConflictException", message: "The workspace already has an alert manager definition; use PutAlertManagerDefinition."}
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_amp_alertmanager(workspace,data,token,created_ms,modified_ms) VALUES(?,?,?,?,?)", arn, data, token, now, now)
	case "PutAlertManagerDefinition":
		if !exists {
			return nil, missing
		}
		_, err = tx.ExecContext(q.ctx, "UPDATE aws_amp_alertmanager SET data=?,token=?,modified_ms=? WHERE workspace=?", data, token, now, arn)
	case "DeleteAlertManagerDefinition":
		if !exists {
			return nil, missing
		}
		_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_amp_alertmanager WHERE workspace=?", arn)
		active = map[string]any{}
	default:
		return nil, errors.New("unknown alert manager operation")
	}
	if err != nil {
		return nil, err
	}
	if err := q.ctx.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return q.ampProject(active)
}

func (q *request) ampProject(value map[string]any) (map[string]any, error) {
	if q.official.Output == "" {
		return map[string]any{}, nil
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode Managed Service for Prometheus output")
	}
	return out.(map[string]any), nil
}

// ampYAML decodes exactly one YAML document with no unknown fields.
func ampYAML(data []byte, into any) error {
	if !utf8.Valid(data) {
		return errors.New("the document is not UTF-8")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(into); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("the document is empty")
		}
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("the document must be a single YAML document")
	}
	return nil
}

type ampAlertManagerFile struct {
	Config    *string           `yaml:"alertmanager_config"`
	Templates map[string]string `yaml:"template_files"`
}

type ampAlertManagerConfig struct {
	Global            any                  `yaml:"global"`
	Templates         any                  `yaml:"templates"`
	Route             *ampRoute            `yaml:"route"`
	Receivers         []map[string]any     `yaml:"receivers"`
	InhibitRules      any                  `yaml:"inhibit_rules"`
	MuteTimeIntervals any                  `yaml:"mute_time_intervals"`
	TimeIntervals     any                  `yaml:"time_intervals"`
	Extra             map[string]yaml.Node `yaml:",inline"`
}

type ampRoute struct {
	Receiver string         `yaml:"receiver"`
	Rest     map[string]any `yaml:",inline"`
}

// ampAlertManagerData checks the alert manager definition file: a YAML
// document with the alertmanager_config string and optional template_files,
// a root route that names a receiver, and only SNS receivers, which are the
// only receivers the service supports.
func ampAlertManagerData(input map[string]any) error {
	data, ok := input["data"].([]byte)
	if !ok {
		return nil
	}
	fail := func(format string, args ...any) error {
		return Failure("ValidationException", "Invalid alert manager definition: "+fmt.Sprintf(format, args...))
	}
	var file ampAlertManagerFile
	if err := ampYAML(data, &file); err != nil {
		return fail("%s.", strings.TrimSuffix(err.Error(), "."))
	}
	if file.Config == nil || strings.TrimSpace(*file.Config) == "" {
		return fail("the alertmanager_config key is required.")
	}
	var config ampAlertManagerConfig
	if err := ampYAML([]byte(*file.Config), &config); err != nil {
		return fail("alertmanager_config: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	for key := range config.Extra {
		return fail("alertmanager_config has the unknown key %s.", key)
	}
	if config.Route == nil || config.Route.Receiver == "" {
		return fail("the root route must name a receiver.")
	}
	names := map[string]bool{}
	for _, receiver := range config.Receivers {
		name, _ := receiver["name"].(string)
		if name == "" || names[name] {
			return fail("every receiver needs a unique name.")
		}
		names[name] = true
		for key := range receiver {
			if key != "name" && key != "sns_configs" {
				return fail("receiver %s uses %s; the only supported receiver is Amazon SNS (sns_configs).", name, key)
			}
		}
	}
	if !names[config.Route.Receiver] {
		return fail("the root route names the undefined receiver %s.", config.Route.Receiver)
	}
	// Documented quotas (AMP_quotas.html): 100 templates, 100 inhibition
	// rules and 100 nodes in the routing tree.
	if len(file.Templates) > ampAlertManagerQuota {
		return fail("template_files holds more than %d templates.", ampAlertManagerQuota)
	}
	if rules, _ := config.InhibitRules.([]any); len(rules) > ampAlertManagerQuota {
		return fail("inhibit_rules holds more than %d rules.", ampAlertManagerQuota)
	}
	if ampRouteNodes(config.Route.Rest["routes"], 1) > ampAlertManagerQuota {
		return fail("the routing tree has more than %d nodes.", ampAlertManagerQuota)
	}
	return nil
}

const ampAlertManagerQuota = 100

// ampRouteNodes counts the root route and every nested route, stopping as
// soon as the count passes the quota.
func ampRouteNodes(routes any, count int) int {
	list, _ := routes.([]any)
	for _, item := range list {
		if count > ampAlertManagerQuota {
			break
		}
		child, _ := item.(map[string]any)
		count = ampRouteNodes(child["routes"], count+1)
	}
	return count
}

// Rules files use the Prometheus rules file format.
type ampRulesFile struct {
	Groups *[]ampGroupYAML `yaml:"groups"`
}

type ampGroupYAML struct {
	Name        string        `yaml:"name"`
	Interval    string        `yaml:"interval"`
	Rules       []ampRuleYAML `yaml:"rules"`
	Limit       any           `yaml:"limit"`
	QueryOffset any           `yaml:"query_offset"`
	Labels      any           `yaml:"labels"`
}

type ampRuleYAML struct {
	Record        string            `yaml:"record"`
	Alert         string            `yaml:"alert"`
	Expr          string            `yaml:"expr"`
	For           string            `yaml:"for"`
	KeepFiringFor any               `yaml:"keep_firing_for"`
	Labels        map[string]string `yaml:"labels"`
	Annotations   map[string]string `yaml:"annotations"`
}

type ampRuleGroup struct {
	Name     string
	Interval time.Duration
	Rules    []ampRule
}

type ampRule struct {
	Record, Alert, Expr string
	For                 time.Duration
	Labels, Annotations map[string]string
}

var (
	ampLabelName  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	ampMetricName = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	ampDurationRE = regexp.MustCompile(`^(?:(\d+)y)?(?:(\d+)w)?(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?(?:(\d+)ms)?$`)
)

// ampDuration parses a Prometheus duration such as 1h30m or 90s.
func ampDuration(text string) (time.Duration, error) {
	if text == "0" {
		return 0, nil
	}
	match := ampDurationRE.FindStringSubmatch(text)
	if text == "" || match == nil {
		return 0, fmt.Errorf("%q is not a duration", text)
	}
	units := []time.Duration{365 * 24 * time.Hour, 7 * 24 * time.Hour, 24 * time.Hour, time.Hour, time.Minute, time.Second, time.Millisecond}
	var total time.Duration
	for i, unit := range units {
		if match[i+1] == "" {
			continue
		}
		n, err := strconv.ParseInt(match[i+1], 10, 64)
		if err != nil || n > int64((1<<63-1)/unit) || total > time.Duration(1<<63-1)-time.Duration(n)*unit {
			return 0, fmt.Errorf("%q is out of range", text)
		}
		total += time.Duration(n) * unit
	}
	return total, nil
}

// ampParseRules parses and checks a rules file. Expressions are stored as
// supplied; the evaluator reports the ones it cannot evaluate.
func ampParseRules(data []byte) ([]ampRuleGroup, error) {
	var file ampRulesFile
	if err := ampYAML(data, &file); err != nil {
		return nil, fmt.Errorf("%s", strings.TrimSuffix(err.Error(), "."))
	}
	if file.Groups == nil {
		return nil, errors.New("the top-level groups key is required")
	}
	var groups []ampRuleGroup
	seen := map[string]bool{}
	for _, g := range *file.Groups {
		if g.Name == "" || seen[g.Name] {
			return nil, errors.New("every group needs a unique name")
		}
		seen[g.Name] = true
		switch {
		case g.Limit != nil:
			return nil, fmt.Errorf("group %s: limit is not evaluated by the simulator", g.Name)
		case g.QueryOffset != nil:
			return nil, fmt.Errorf("group %s: query_offset is not evaluated by the simulator", g.Name)
		case g.Labels != nil:
			return nil, fmt.Errorf("group %s: group labels are not evaluated by the simulator", g.Name)
		}
		group := ampRuleGroup{Name: g.Name, Interval: ampDefaultInterval}
		if g.Interval != "" {
			interval, err := ampDuration(g.Interval)
			if err != nil {
				return nil, fmt.Errorf("group %s: %v", g.Name, err)
			}
			if interval != 0 {
				if interval < ampMinInterval {
					return nil, fmt.Errorf("group %s: the evaluation interval must be at least 30s", g.Name)
				}
				group.Interval = interval
			}
		}
		for i, r := range g.Rules {
			at := fmt.Sprintf("group %s rule %d", g.Name, i+1)
			rule := ampRule{Record: r.Record, Alert: r.Alert, Expr: r.Expr, Labels: r.Labels, Annotations: r.Annotations}
			switch {
			case (r.Record == "") == (r.Alert == ""):
				return nil, fmt.Errorf("%s: exactly one of record and alert is required", at)
			case strings.TrimSpace(r.Expr) == "":
				return nil, fmt.Errorf("%s: expr is required", at)
			case r.Record != "" && !ampMetricName.MatchString(r.Record):
				return nil, fmt.Errorf("%s: %q is not a valid metric name", at, r.Record)
			case r.Record != "" && (r.For != "" || r.Annotations != nil):
				return nil, fmt.Errorf("%s: a recording rule takes no for or annotations", at)
			case r.KeepFiringFor != nil:
				return nil, fmt.Errorf("%s: keep_firing_for is not evaluated by the simulator", at)
			}
			if r.For != "" {
				d, err := ampDuration(r.For)
				if err != nil {
					return nil, fmt.Errorf("%s: %v", at, err)
				}
				rule.For = d
			}
			for _, set := range []map[string]string{r.Labels, r.Annotations} {
				for k, v := range set {
					if !ampLabelName.MatchString(k) || k == "__name__" {
						return nil, fmt.Errorf("%s: %q is not a valid label name", at, k)
					}
					if strings.Contains(v, "{{") {
						return nil, fmt.Errorf("%s: templates in labels and annotations are not expanded by the simulator", at)
					}
				}
			}
			group.Rules = append(group.Rules, rule)
		}
		groups = append(groups, group)
	}
	return groups, nil
}

// prometheusRules refuses a rules file the evaluator could not read.
func prometheusRules(input map[string]any) error {
	data, ok := input["data"].([]byte)
	if !ok {
		return nil
	}
	if _, err := ampParseRules(data); err != nil {
		return Failure("ValidationException", "Invalid rules file: "+err.Error()+".")
	}
	return nil
}
