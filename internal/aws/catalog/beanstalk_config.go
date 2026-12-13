package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Elastic Beanstalk configuration: option settings of environments and
// configuration templates. The simulator has no platform catalog, so it
// serves a small fixed set of general options whose names, defaults and
// valid values are those of the "General options for all environments" page
// of the Elastic Beanstalk Developer Guide, plus environment properties
// (namespace aws:elasticbeanstalk:application:environment). Every other
// namespace or option is refused instead of being stored and ignored.
const (
	beanstalkTemplates     = "configurationTemplate"
	beanstalkPropertyNS    = "aws:elasticbeanstalk:application:environment"
	beanstalkMaxTemplates  = 2000 // "Configuration templates", per Region, Elastic Beanstalk endpoints and quotas
	beanstalkPropertyBytes = 4096 // combined size of key=value strings, environment property limits
)

// beanstalkOption is one general option the simulator serves.
type beanstalkOption struct {
	Namespace, Name, Default string
	Values                   []string // allowed values; empty for a numeric option
	Min, Max                 int      // inclusive range of a numeric option
}

// beanstalkOptions lists the served options in the order they are described.
var beanstalkOptions = []beanstalkOption{
	{Namespace: "aws:autoscaling:asg", Name: "MaxSize", Default: "4", Min: 0, Max: 10000},
	{Namespace: "aws:autoscaling:asg", Name: "MinSize", Default: "1", Min: 0, Max: 10000},
	{Namespace: "aws:elasticbeanstalk:command", Name: "DeploymentPolicy", Default: "AllAtOnce", Values: []string{"AllAtOnce", "Rolling", "RollingWithAdditionalBatch", "Immutable", "TrafficSplitting"}},
	{Namespace: "aws:elasticbeanstalk:command", Name: "IgnoreHealthCheck", Default: "false", Values: []string{"true", "false"}},
	{Namespace: "aws:elasticbeanstalk:command", Name: "Timeout", Default: "600", Min: 1, Max: 3600},
	{Namespace: "aws:elasticbeanstalk:environment", Name: "EnvironmentType", Default: "LoadBalanced", Values: []string{"SingleInstance", "LoadBalanced"}},
}

var (
	// Environment property limits: keys "can contain any alphanumeric
	// characters and the following symbols: _ . : / + \ - @", values "any
	// alphanumeric characters, white space, and the following symbols:
	// _ . : / = + \ - @ ' \"". The simulator reads alphanumeric as ASCII
	// letters and digits and white space as the space character.
	beanstalkPropertyKey   = regexp.MustCompile(`^[A-Za-z0-9_.:/+\\@-]+$`)
	beanstalkPropertyValue = regexp.MustCompile(`^[A-Za-z0-9 _.:/=+\\@'"-]*$`)
	beanstalkDigits        = regexp.MustCompile(`^[0-9]{1,5}$`)
)

func beanstalkFindOption(namespace, name string) *beanstalkOption {
	for i := range beanstalkOptions {
		if beanstalkOptions[i].Namespace == namespace && beanstalkOptions[i].Name == name {
			return &beanstalkOptions[i]
		}
	}
	return nil
}

// beanstalkUnknownOption is the refusal of an option outside the served set;
// the text follows the real service's "Invalid option specification" message.
func beanstalkUnknownOption(namespace, name string) error {
	return invalid("Invalid option specification (Namespace: '%s', OptionName: '%s'): Unknown configuration setting. The simulator serves only the options DescribeConfigurationOptions lists.", namespace, name)
}

// beanstalkSetting is one explicitly set option.
type beanstalkSetting struct{ Namespace, Name, Value string }

// beanstalkSpecs reads an OptionSettings or OptionsToRemove list. Every
// element must name a served option; a setting needs a valid Value.
func beanstalkSpecs(input map[string]any, member string, withValue bool) ([]beanstalkSetting, error) {
	raw, ok := input[member]
	if !ok {
		return nil, nil
	}
	items, _ := raw.([]any)
	out := make([]beanstalkSetting, 0, len(items))
	for _, item := range items {
		fields, _ := item.(map[string]any)
		if _, ok := fields["ResourceName"]; ok {
			return nil, invalid("ResourceName is not supported by the simulator: it serves no time-based scaling option.")
		}
		namespace, _ := fields["Namespace"].(string)
		name, _ := fields["OptionName"].(string)
		if namespace == "" || name == "" {
			return nil, invalid("Each element of %s needs Namespace and OptionName.", member)
		}
		value, hasValue := fields["Value"].(string)
		if !withValue {
			if hasValue {
				return nil, invalid("%s takes no Value.", member)
			}
		} else if !hasValue {
			return nil, invalid("Option %s:%s needs a Value in the simulator.", namespace, name)
		}
		if namespace == beanstalkPropertyNS {
			if !beanstalkPropertyKey.MatchString(name) {
				return nil, invalid("Invalid option specification (Namespace: '%s', OptionName: '%s'): environment property names can contain only letters, digits and _ . : / + \\ - @.", namespace, name)
			}
			if withValue && !beanstalkPropertyValue.MatchString(value) {
				return nil, invalid("Invalid option value for environment property '%s': values can contain only letters, digits, spaces and _ . : / = + \\ - @ ' \".", name)
			}
		} else {
			option := beanstalkFindOption(namespace, name)
			if option == nil {
				return nil, beanstalkUnknownOption(namespace, name)
			}
			if withValue {
				if err := option.check(value); err != nil {
					return nil, err
				}
			}
		}
		out = append(out, beanstalkSetting{Namespace: namespace, Name: name, Value: value})
	}
	return out, nil
}

func (o *beanstalkOption) check(value string) error {
	if len(o.Values) > 0 {
		for _, allowed := range o.Values {
			if value == allowed {
				return nil
			}
		}
		return invalid("Invalid option value: '%s' (Namespace: '%s', OptionName: '%s'): Value is not one of %s.", value, o.Namespace, o.Name, strings.Join(o.Values, ", "))
	}
	n, err := strconv.Atoi(value)
	if !beanstalkDigits.MatchString(value) || err != nil || n < o.Min || n > o.Max {
		return invalid("Invalid option value: '%s' (Namespace: '%s', OptionName: '%s'): Value must be an integer from %d to %d.", value, o.Namespace, o.Name, o.Min, o.Max)
	}
	return nil
}

// beanstalkCheckOptions validates OptionSettings and OptionsToRemove of a
// request before anything is authorized or read.
func beanstalkCheckOptions(input map[string]any) error {
	if _, err := beanstalkSpecs(input, "OptionSettings", true); err != nil {
		return err
	}
	_, err := beanstalkSpecs(input, "OptionsToRemove", false)
	return err
}

// beanstalkStoredSettings reads the explicit settings of a stored document;
// a document written before configuration existed has none.
func beanstalkStoredSettings(document map[string]any) ([]beanstalkSetting, error) {
	raw, ok := document["OptionSettings"]
	if !ok {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, errors.New("stored option settings are damaged")
	}
	out := make([]beanstalkSetting, 0, len(items))
	for _, item := range items {
		fields, _ := item.(map[string]any)
		namespace, ok1 := fields["Namespace"].(string)
		name, ok2 := fields["OptionName"].(string)
		value, ok3 := fields["Value"].(string)
		if !ok1 || !ok2 || !ok3 {
			return nil, errors.New("stored option setting is damaged")
		}
		out = append(out, beanstalkSetting{Namespace: namespace, Name: name, Value: value})
	}
	return out, nil
}

// beanstalkMerge applies removals and then settings to base. A general
// option removed returns to its default; environment property keys that
// differ only by case are the same property, as the Developer Guide states.
func beanstalkMerge(base, set, remove []beanstalkSetting) ([]beanstalkSetting, error) {
	same := func(a, b beanstalkSetting) bool {
		if a.Namespace != b.Namespace {
			return false
		}
		if a.Namespace == beanstalkPropertyNS {
			return strings.EqualFold(a.Name, b.Name)
		}
		return a.Name == b.Name
	}
	out := append([]beanstalkSetting(nil), base...)
	drop := func(target beanstalkSetting) {
		kept := out[:0]
		for _, have := range out {
			if !same(have, target) {
				kept = append(kept, have)
			}
		}
		out = kept
	}
	for _, r := range remove {
		drop(r)
	}
	for _, s := range set {
		drop(s)
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	size := 0
	for _, s := range out {
		if s.Namespace == beanstalkPropertyNS {
			size += len(s.Name) + 1 + len(s.Value)
		}
	}
	if size > beanstalkPropertyBytes {
		return nil, invalid("The combined size of all environment properties cannot exceed %d bytes when stored as strings with the format key=value.", beanstalkPropertyBytes)
	}
	return out, nil
}

func beanstalkStore(settings []beanstalkSetting) []any {
	out := make([]any, 0, len(settings))
	for _, s := range settings {
		out = append(out, map[string]any{"Namespace": s.Namespace, "OptionName": s.Name, "Value": s.Value})
	}
	return out
}

// beanstalkEffective lists every served option with its value (the explicit
// one or the default), then the environment properties.
func beanstalkEffective(settings []beanstalkSetting) []any {
	out := []any{}
	for _, option := range beanstalkOptions {
		value := option.Default
		for _, s := range settings {
			if s.Namespace == option.Namespace && s.Name == option.Name {
				value = s.Value
			}
		}
		out = append(out, map[string]any{"Namespace": option.Namespace, "OptionName": option.Name, "Value": value})
	}
	for _, s := range settings {
		if s.Namespace == beanstalkPropertyNS {
			out = append(out, map[string]any{"Namespace": s.Namespace, "OptionName": s.Name, "Value": s.Value})
		}
	}
	return out
}

// beanstalkCommon answers with a documented common error that no modeled
// exception of the operation carries.
func beanstalkCommon(code, format string, args ...any) error {
	return &fault{kind: "missing", code: code, message: fmt.Sprintf(format, args...)}
}

func (q *request) beanstalkTemplateARN(app, name string) string {
	return "arn:aws:elasticbeanstalk:" + q.region + ":" + q.e.cfg.Account + ":configurationtemplate/" + app + "/" + name
}

// beanstalkSettingsOf is the ConfigurationSettingsDescription of a stored
// template or environment.
func beanstalkSettingsOf(r row) (map[string]any, error) {
	settings, err := beanstalkStoredSettings(r.Document)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ApplicationName": r.Document["ApplicationName"], "OptionSettings": beanstalkEffective(settings)}
	for _, key := range []string{"SolutionStackName", "PlatformArn", "Description", "DateCreated", "DateUpdated"} {
		if value, ok := r.Document[key]; ok {
			out[key] = value
		}
	}
	if r.Kind == beanstalkTemplates {
		out["TemplateName"] = r.Name
	} else {
		out["EnvironmentName"] = r.Name
	}
	return out, nil
}

// beanstalkApplication reads the application a request names.
func (q *request) beanstalkApplication(db querier, app string) (row, error) {
	parent, err := find(db, "elasticbeanstalk", q.region, "application", "", app)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, invalid("No Application named '%s' found.", app)
	}
	return parent, err
}

func (q *request) beanstalkTemplate(db querier, app row, name string) (row, error) {
	r, err := find(db, "elasticbeanstalk", q.region, beanstalkTemplates, app.ID, name)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, invalid("No Configuration Template named '%s/%s' found.", app.Name, name)
	}
	return r, err
}

// beanstalkLiveEnvironment finds an environment that is not terminated by
// identifier or by name within an application.
func (q *request) beanstalkLiveEnvironment(db querier, id, app, name string) (row, error) {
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
		if view.Status != "Terminated" {
			return r, nil
		}
	}
	return row{}, invalid("No Environment found for the specified EnvironmentId or EnvironmentName.")
}

func beanstalkCreateTemplateCheck(input map[string]any) error {
	if err := beanstalkName("TemplateName", input); err != nil {
		return err
	}
	sources := 0
	for _, member := range []string{"SolutionStackName", "PlatformArn", "SourceConfiguration", "EnvironmentId"} {
		if _, ok := input[member]; ok {
			sources++
		}
	}
	if sources == 0 {
		return beanstalkCommon("MissingRequiredParameter", "Specify one of SolutionStackName, PlatformArn, SourceConfiguration and EnvironmentId.")
	}
	if sources > 1 {
		return beanstalkCommon("InvalidParameterCombination", "Specify only one of SolutionStackName, PlatformArn, SourceConfiguration and EnvironmentId.")
	}
	if stack, ok := input["SolutionStackName"].(string); ok && (stack == "" || len(stack) > 200) {
		return invalid("SolutionStackName must be 1 to 200 characters.")
	}
	if platform, ok := input["PlatformArn"].(string); ok && (len(platform) > 2048 || !beanstalkPlatform.MatchString(platform)) {
		return invalid("PlatformArn must be the ARN of a platform, such as arn:aws:elasticbeanstalk:region::platform/name.")
	}
	if source, ok := input["SourceConfiguration"].(map[string]any); ok {
		if name, _ := source["TemplateName"].(string); name == "" {
			return invalid("SourceConfiguration needs TemplateName.")
		}
	}
	if id, ok := input["EnvironmentId"].(string); ok && id == "" {
		return invalid("EnvironmentId must not be empty.")
	}
	return beanstalkCheckOptions(input)
}

func (q *request) beanstalkCreateTemplate() (map[string]any, error) {
	app, _ := q.input["ApplicationName"].(string)
	name, _ := q.input["TemplateName"].(string)
	arn := q.beanstalkTemplateARN(app, name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	set, _ := beanstalkSpecs(q.input, "OptionSettings", true)
	now := q.now()
	var created row
	err := q.commit(func(tx *sql.Tx) error {
		parent, err := q.beanstalkApplication(tx, app)
		if err != nil {
			return err
		}
		if _, err := find(tx, "elasticbeanstalk", q.region, beanstalkTemplates, parent.ID, name); err == nil {
			return invalid("Configuration Template %s already exists.", name)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='elasticbeanstalk' AND region=? AND kind=?", q.region, beanstalkTemplates).Scan(&count); err != nil {
			return err
		}
		if count >= beanstalkMaxTemplates {
			return &fault{kind: "limit", code: "TooManyConfigurationTemplatesException", message: fmt.Sprintf("At most %d configuration templates exist in each Region.", beanstalkMaxTemplates)}
		}
		document := map[string]any{"ApplicationName": app, "TemplateName": name}
		var base []beanstalkSetting
		var origin row
		hasOrigin := false
		if source, ok := q.input["SourceConfiguration"].(map[string]any); ok {
			sourceApp := parent
			if other, _ := source["ApplicationName"].(string); other != "" && other != app {
				if sourceApp, err = q.beanstalkApplication(tx, other); err != nil {
					return err
				}
			}
			if origin, err = q.beanstalkTemplate(tx, sourceApp, source["TemplateName"].(string)); err != nil {
				return err
			}
			hasOrigin = true
		}
		if id, ok := q.input["EnvironmentId"].(string); ok {
			if origin, err = q.beanstalkLiveEnvironment(tx, id, "", ""); err != nil {
				return err
			}
			hasOrigin = true
		}
		if hasOrigin {
			if base, err = beanstalkStoredSettings(origin.Document); err != nil {
				return err
			}
			for _, key := range []string{"SolutionStackName", "PlatformArn"} {
				if value, ok := origin.Document[key]; ok {
					document[key] = value
				}
			}
		}
		for _, key := range []string{"SolutionStackName", "PlatformArn", "Description"} {
			if value, ok := q.input[key]; ok {
				document[key] = stored(value)
			}
		}
		merged, err := beanstalkMerge(base, set, nil)
		if err != nil {
			return err
		}
		document["OptionSettings"] = beanstalkStore(merged)
		tags := map[string]string{}
		if value, ok := q.input["Tags"]; ok {
			tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members["Tags"].Shape, value)
		}
		if len(tags) > maxTagsPerResource {
			return invalid("At most %d tags are supported per resource.", maxTagsPerResource)
		}
		stamp := now.Format(time.RFC3339Nano)
		document["DateCreated"], document["DateUpdated"] = stamp, stamp
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		created = row{Service: "elasticbeanstalk", Region: q.region, Kind: beanstalkTemplates, Parent: parent.ID, ID: name, Name: name, ARN: arn, Document: document, Tags: tags, Seq: seq}
		return insertRow(tx, created)
	})
	if err != nil {
		return nil, err
	}
	return beanstalkSettingsOf(created)
}

// beanstalkTemplateTarget authorizes a template request and then reads the
// application and template it names inside the transaction.
func (q *request) beanstalkTemplateTarget(tx querier) (row, error) {
	app, _ := q.input["ApplicationName"].(string)
	name, _ := q.input["TemplateName"].(string)
	parent, err := q.beanstalkApplication(tx, app)
	if err != nil {
		return row{}, err
	}
	return q.beanstalkTemplate(tx, parent, name)
}

func (q *request) beanstalkUpdateTemplate() (map[string]any, error) {
	app, _ := q.input["ApplicationName"].(string)
	name, _ := q.input["TemplateName"].(string)
	if err := q.authorize(q.beanstalkTemplateARN(app, name)); err != nil {
		return nil, err
	}
	set, _ := beanstalkSpecs(q.input, "OptionSettings", true)
	remove, _ := beanstalkSpecs(q.input, "OptionsToRemove", false)
	var updated row
	err := q.commit(func(tx *sql.Tx) error {
		current, err := q.beanstalkTemplateTarget(tx)
		if err != nil {
			return err
		}
		base, err := beanstalkStoredSettings(current.Document)
		if err != nil {
			return err
		}
		merged, err := beanstalkMerge(base, set, remove)
		if err != nil {
			return err
		}
		current.Document["OptionSettings"] = beanstalkStore(merged)
		if description, ok := q.input["Description"].(string); ok {
			current.Document["Description"] = description
		}
		current.Document["DateUpdated"] = q.now().Format(time.RFC3339Nano)
		if err := updateRow(tx, current); err != nil {
			return err
		}
		updated = current
		return nil
	})
	if err != nil {
		return nil, err
	}
	return beanstalkSettingsOf(updated)
}

func (q *request) beanstalkDeleteTemplate() (map[string]any, error) {
	app, _ := q.input["ApplicationName"].(string)
	name, _ := q.input["TemplateName"].(string)
	if err := q.authorize(q.beanstalkTemplateARN(app, name)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		current, err := q.beanstalkTemplateTarget(tx)
		if err != nil {
			return err
		}
		return deleteRow(tx, current)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// beanstalkConfigTarget checks the TemplateName or EnvironmentName rule the
// model documents for DescribeConfigurationSettings.
func beanstalkConfigTarget(input map[string]any) error {
	_, template := input["TemplateName"]
	_, environment := input["EnvironmentName"]
	if template && environment {
		return beanstalkCommon("InvalidParameterCombination", "Specify either TemplateName or EnvironmentName, but not both.")
	}
	if !template && !environment {
		return beanstalkCommon("MissingRequiredParameter", "Specify either TemplateName or EnvironmentName.")
	}
	return nil
}

func (q *request) beanstalkDescribeSettings() (map[string]any, error) {
	app, _ := q.input["ApplicationName"].(string)
	template, isTemplate := q.input["TemplateName"].(string)
	environment, _ := q.input["EnvironmentName"].(string)
	target := q.beanstalkEnvARN(app, environment)
	if isTemplate {
		target = q.beanstalkTemplateARN(app, template)
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var found row
	if isTemplate {
		found, err = q.beanstalkTemplateTarget(tx)
	} else {
		if _, err = q.beanstalkApplication(tx, app); err == nil {
			found, err = q.beanstalkLiveEnvironment(tx, "", app, environment)
		}
	}
	if err != nil {
		return nil, err
	}
	description, err := beanstalkSettingsOf(found)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ConfigurationSettings": []any{description}}, nil
}

func beanstalkOptionsCheck(input map[string]any) error {
	_, template := input["TemplateName"]
	_, environment := input["EnvironmentName"]
	_, stack := input["SolutionStackName"]
	_, platform := input["PlatformArn"]
	n := 0
	for _, present := range []bool{template, environment, stack, platform} {
		if present {
			n++
		}
	}
	if n == 0 {
		return beanstalkCommon("MissingRequiredParameter", "Specify one of TemplateName, EnvironmentName, SolutionStackName and PlatformArn.")
	}
	if n > 1 {
		return beanstalkCommon("InvalidParameterCombination", "Specify only one of TemplateName, EnvironmentName, SolutionStackName and PlatformArn.")
	}
	if _, app := input["ApplicationName"]; template && !app {
		return beanstalkCommon("MissingRequiredParameter", "TemplateName needs ApplicationName.")
	}
	if value, ok := input["SolutionStackName"].(string); ok && (value == "" || len(value) > 200) {
		return invalid("SolutionStackName must be 1 to 200 characters.")
	}
	if value, ok := input["PlatformArn"].(string); ok && (len(value) > 2048 || !beanstalkPlatform.MatchString(value)) {
		return invalid("PlatformArn must be the ARN of a platform, such as arn:aws:elasticbeanstalk:region::platform/name.")
	}
	items, _ := input["Options"].([]any)
	for _, item := range items {
		fields, _ := item.(map[string]any)
		if _, ok := fields["ResourceName"]; ok {
			return invalid("ResourceName is not supported by the simulator: it serves no time-based scaling option.")
		}
	}
	return nil
}

func (q *request) beanstalkDescribeOptions() (map[string]any, error) {
	app, _ := q.input["ApplicationName"].(string)
	template, isTemplate := q.input["TemplateName"].(string)
	environment, isEnvironment := q.input["EnvironmentName"].(string)
	stack, isStack := q.input["SolutionStackName"].(string)
	platform, _ := q.input["PlatformArn"].(string)
	var target string
	switch {
	case isTemplate:
		target = q.beanstalkTemplateARN(app, template)
	case isEnvironment && app != "":
		target = q.beanstalkEnvARN(app, environment)
	case isEnvironment:
		target = q.beanstalkEnvARN("*", environment)
	case isStack:
		target = "arn:aws:elasticbeanstalk:" + q.region + "::solutionstack/" + stack
	default:
		target = platform
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	out := map[string]any{}
	var settings []beanstalkSetting
	if isTemplate || isEnvironment {
		tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var found row
		if isTemplate {
			found, err = q.beanstalkTemplateTarget(tx)
		} else {
			found, err = q.beanstalkLiveEnvironment(tx, "", app, environment)
		}
		if err != nil {
			return nil, err
		}
		if settings, err = beanstalkStoredSettings(found.Document); err != nil {
			return nil, err
		}
		for _, key := range []string{"SolutionStackName", "PlatformArn"} {
			if value, ok := found.Document[key]; ok {
				out[key] = value
			}
		}
	} else if isStack {
		out["SolutionStackName"] = stack
	} else {
		out["PlatformArn"] = platform
	}
	wanted := map[[2]string]bool{}
	items, _ := q.input["Options"].([]any)
	for _, item := range items {
		fields, _ := item.(map[string]any)
		namespace, _ := fields["Namespace"].(string)
		name, _ := fields["OptionName"].(string)
		wanted[[2]string{namespace, name}] = true
	}
	keep := func(namespace, name string) bool {
		return len(wanted) == 0 || wanted[[2]string{namespace, name}]
	}
	options := []any{}
	for _, option := range beanstalkOptions {
		if !keep(option.Namespace, option.Name) {
			continue
		}
		description := map[string]any{"Namespace": option.Namespace, "Name": option.Name, "DefaultValue": option.Default, "UserDefined": false, "ValueType": "Scalar"}
		if len(option.Values) > 0 {
			values := make([]any, len(option.Values))
			for i, v := range option.Values {
				values[i] = v
			}
			description["ValueOptions"] = values
		} else {
			description["MinValue"], description["MaxValue"] = int64(option.Min), int64(option.Max)
		}
		options = append(options, description)
	}
	for _, s := range settings {
		if s.Namespace == beanstalkPropertyNS && keep(s.Namespace, s.Name) {
			options = append(options, map[string]any{"Namespace": s.Namespace, "Name": s.Name, "UserDefined": true, "ValueType": "Scalar"})
		}
	}
	out["Options"] = options
	return out, nil
}

// beanstalkTemplateNames lists the configuration templates of an
// application for DescribeApplications, in creation order.
func (q *request) beanstalkTemplateNames(app row) []any {
	rows, err := list(q.readStore(), "elasticbeanstalk", app.Region, beanstalkTemplates, app.ID)
	if err != nil {
		if q.erFailure == nil {
			q.erFailure = err
		}
		return nil
	}
	names := make([]any, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Name)
	}
	return names
}
