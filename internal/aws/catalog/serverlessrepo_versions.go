package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Application versions of the Serverless Application Repository. A version is
// the semantic version, the creation time, an optional source code URL and the
// ParameterDefinitions and RequiredCapabilities the simulator derives from the
// submitted template, the nested applications the template names
// (dependencies, see serverlessrepo_sharing.go) and the template itself, which
// serverlessrepo_templates.go hands to the local CloudFormation. Publishing a
// version deploys nothing.
const sarSchema = `
CREATE TABLE IF NOT EXISTS aws_sar_versions(
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	application TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	semver TEXT NOT NULL,
	created TEXT NOT NULL,
	source_code_url TEXT,
	parameters TEXT NOT NULL,
	capabilities TEXT NOT NULL,
	UNIQUE(application, semver));
`

const (
	sarVersionsPerApplication = 100
	sarTemplateBytes          = 51200
	sarMaxParameters          = 200
	sarMaxResources           = 500
	sarMaxDepth               = 64
	sarSourceURLChars         = 1024
	sarSemverBytes            = 255
)

// sarSemver is the grammar of https://semver.org/ without build metadata,
// which the simulator refuses because the service's treatment of it is not
// documented.
var sarSemver = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*)(\.(0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*))*))?$`)

var (
	sarParameterName = regexp.MustCompile(`^[A-Za-z0-9]{1,255}$`)
	sarLogicalID     = regexp.MustCompile(`^[A-Za-z0-9]{1,255}$`)
	sarSubReference  = regexp.MustCompile(`\$\{([^}!]+)\}`)
)

var sarParameterTypes = []string{"String", "Number", "List<Number>", "CommaDelimitedList"}

var sarTopLevelSections = []string{"AWSTemplateFormatVersion", "Description", "Metadata", "Parameters", "Mappings", "Conditions", "Transform", "Resources", "Outputs", "Globals", "Rules", "Hooks"}

// The resource types of the documented RequiredCapabilities member.
var (
	sarIAMTypes       = map[string]string{"AWS::IAM::Group": "GroupName", "AWS::IAM::InstanceProfile": "InstanceProfileName", "AWS::IAM::Policy": "", "AWS::IAM::Role": "RoleName"}
	sarResourcePolicy = []string{"AWS::Lambda::Permission", "AWS::IAM::Policy", "AWS::ApplicationAutoScaling::ScalingPolicy", "AWS::S3::BucketPolicy", "AWS::SQS::QueuePolicy", "AWS::SNS::TopicPolicy"}
)

type sarTemplate struct {
	body         string
	parameters   []any
	capabilities []any
	dependencies []any
}

// sarPackaged checks the members that submit a version and parses its
// template. Everything the simulator would otherwise ignore is refused.
func sarPackaged(input map[string]any, versionMember bool) (*sarTemplate, error) {
	for _, member := range []string{"TemplateUrl", "SourceCodeArchiveUrl"} {
		if _, sent := input[member]; sent {
			return nil, invalid("%s is not supported: the simulator reads no S3 objects; submit the SAM template as TemplateBody.", member)
		}
	}
	version, hasVersion := input["SemanticVersion"].(string)
	body, hasBody := input["TemplateBody"].(string)
	if _, sent := input["SourceCodeUrl"]; sent && !hasVersion {
		return nil, invalid("SourceCodeUrl describes a version; send SemanticVersion and TemplateBody with it.")
	}
	if hasVersion != hasBody {
		return nil, invalid("SemanticVersion and TemplateBody must be sent together.")
	}
	if !hasVersion {
		return nil, nil
	}
	if len(version) > sarSemverBytes || !sarSemver.MatchString(version) {
		return nil, invalid("SemanticVersion must be a semantic version (major.minor.patch with an optional pre-release) of at most %d characters; build metadata is not supported.", sarSemverBytes)
	}
	if url, sent := input["SourceCodeUrl"].(string); sent && (url == "" || !utf8.ValidString(url) || utf8.RuneCountInString(url) > sarSourceURLChars) {
		return nil, invalid("SourceCodeUrl must be 1 to %d characters.", sarSourceURLChars)
	}
	return sarParseTemplate(body)
}

// sarParseTemplate reads a JSON or YAML SAM template and derives the version
// members. Anything it cannot read exactly is refused.
func sarParseTemplate(body string) (*sarTemplate, error) {
	if len(body) == 0 || len(body) > sarTemplateBytes {
		return nil, invalid("TemplateBody must be 1 to %d bytes.", sarTemplateBytes)
	}
	if !utf8.ValidString(body) || strings.HasPrefix(body, "\xef\xbb\xbf") {
		return nil, invalid("TemplateBody must be UTF-8 text without a byte-order mark.")
	}
	decoder := yaml.NewDecoder(strings.NewReader(body))
	var document, extra yaml.Node
	if err := decoder.Decode(&document); err != nil || document.Kind != yaml.DocumentNode || len(document.Content) != 1 {
		return nil, invalid("TemplateBody is not a valid YAML or JSON document.")
	}
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, invalid("TemplateBody must hold exactly one document.")
	}
	root := document.Content[0]
	if err := sarPlain(root, 0); err != nil {
		return nil, err
	}
	sections, err := sarEntries(root, "the template")
	if err != nil {
		return nil, err
	}
	for name := range sections {
		if !slices.Contains(sarTopLevelSections, name) {
			return nil, invalid("Unsupported template section %q.", name)
		}
	}
	resources, err := sarEntries(sections["Resources"], "Resources")
	if err != nil {
		return nil, err
	}
	if len(resources) == 0 || len(resources) > sarMaxResources {
		return nil, invalid("Resources must hold 1 to %d resources.", sarMaxResources)
	}
	types := map[string]string{}
	for id, node := range resources {
		if !sarLogicalID.MatchString(id) {
			return nil, invalid("Resource logical ID %q must be 1 to 255 letters or digits.", id)
		}
		entries, err := sarEntries(node, "resource "+id)
		if err != nil {
			return nil, err
		}
		kind := entries["Type"]
		if kind == nil || kind.Kind != yaml.ScalarNode || kind.Value == "" {
			return nil, invalid("Resource %s needs a Type.", id)
		}
		types[id] = kind.Value
	}
	dependencies, err := sarDependencies(types, resources)
	if err != nil {
		return nil, err
	}
	out := &sarTemplate{body: body, parameters: []any{}, capabilities: sarCapabilities(types, resources), dependencies: dependencies}
	declared := []string{}
	definitions := map[string]map[string]any{}
	if node, sent := sections["Parameters"]; sent {
		entries, err := sarEntries(node, "Parameters")
		if err != nil {
			return nil, err
		}
		if len(entries) > sarMaxParameters {
			return nil, invalid("Parameters holds at most %d parameters.", sarMaxParameters)
		}
		for name, entry := range entries {
			if !sarParameterName.MatchString(name) {
				return nil, invalid("Parameter name %q must be 1 to 255 letters or digits.", name)
			}
			definition, err := sarParameter(name, entry)
			if err != nil {
				return nil, err
			}
			definitions[name] = definition
			declared = append(declared, name)
		}
	}
	slices.Sort(declared)
	used := map[string]map[string]bool{}
	for id, node := range resources {
		found := map[string]bool{}
		sarReferences(node, found)
		for name := range found {
			if _, ok := definitions[name]; ok {
				if used[name] == nil {
					used[name] = map[string]bool{}
				}
				used[name][id] = true
			}
		}
	}
	for _, name := range declared {
		definitions[name]["ReferencedByResources"] = sarSortedAny(used[name])
		out.parameters = append(out.parameters, definitions[name])
	}
	return out, nil
}

// sarPlain refuses anchors, aliases and nesting deeper than any real template.
func sarPlain(node *yaml.Node, depth int) error {
	if depth > sarMaxDepth {
		return invalid("TemplateBody is nested more than %d levels.", sarMaxDepth)
	}
	if node.Kind == yaml.AliasNode || node.Anchor != "" {
		return invalid("TemplateBody must not use YAML anchors or aliases.")
	}
	for _, child := range node.Content {
		if err := sarPlain(child, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// sarEntries returns the members of a mapping node and refuses duplicates.
func sarEntries(node *yaml.Node, what string) (map[string]*yaml.Node, error) {
	if node == nil || node.Kind != yaml.MappingNode || node.Tag != "!!map" {
		return nil, invalid("%s must be a mapping.", what)
	}
	entries := map[string]*yaml.Node{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return nil, invalid("%s has a key that is not text.", what)
		}
		if _, dup := entries[key.Value]; dup {
			return nil, invalid("%s repeats the key %q.", what, key.Value)
		}
		entries[key.Value] = node.Content[i+1]
	}
	return entries, nil
}

func sarScalar(node *yaml.Node) (string, bool) {
	if node.Kind != yaml.ScalarNode || strings.HasPrefix(node.Tag, "!") && !strings.HasPrefix(node.Tag, "!!") {
		return "", false
	}
	return node.Value, true
}

// sarParameter converts one template parameter to a ParameterDefinition.
func sarParameter(name string, node *yaml.Node) (map[string]any, error) {
	entries, err := sarEntries(node, "Parameter "+name)
	if err != nil {
		return nil, err
	}
	text := func(key string, max int) (string, bool, error) {
		entry, sent := entries[key]
		if !sent {
			return "", false, nil
		}
		value, ok := sarScalar(entry)
		if !ok || utf8.RuneCountInString(value) > max {
			return "", false, invalid("%s of parameter %s must be text of at most %d characters.", key, name, max)
		}
		return value, true, nil
	}
	whole := func(key string) (int64, bool, error) {
		entry, sent := entries[key]
		if !sent {
			return 0, false, nil
		}
		// The model's __integer is 32 bits; a wider value could not be read back.
		value, ok := sarScalar(entry)
		n, err := strconv.ParseInt(value, 10, 32)
		if !ok || err != nil {
			return 0, false, invalid("%s of parameter %s must be a whole number from -2147483648 to 2147483647.", key, name)
		}
		return n, true, nil
	}
	definition := map[string]any{"Name": name}
	for key := range entries {
		switch key {
		case "Type", "Default", "Description", "AllowedPattern", "ConstraintDescription", "AllowedValues", "NoEcho", "MinLength", "MaxLength", "MinValue", "MaxValue":
		default:
			return nil, invalid("Parameter %s uses the unsupported attribute %q.", name, key)
		}
	}
	// A parameter without Type has no entry, so read it only when sent.
	kind, ok := "", false
	if entry, sent := entries["Type"]; sent {
		kind, ok = sarScalar(entry)
	}
	if !ok || !slices.Contains(sarParameterTypes, kind) {
		return nil, invalid("Parameter %s needs a Type of String, Number, List<Number> or CommaDelimitedList.", name)
	}
	definition["Type"] = kind
	for key, member := range map[string]string{"Default": "DefaultValue", "AllowedPattern": "AllowedPattern", "ConstraintDescription": "ConstraintDescription"} {
		value, sent, err := text(key, sarTemplateBytes)
		if err != nil {
			return nil, err
		}
		if sent {
			definition[member] = value
		}
	}
	if value, sent, err := text("Description", 4000); err != nil {
		return nil, err
	} else if sent {
		definition["Description"] = value
	}
	for _, key := range []string{"MinLength", "MaxLength", "MinValue", "MaxValue"} {
		value, sent, err := whole(key)
		if err != nil {
			return nil, err
		}
		if sent {
			definition[key] = value
		}
	}
	if entry, sent := entries["NoEcho"]; sent {
		value, _ := sarScalar(entry)
		switch strings.ToLower(value) {
		case "true":
			definition["NoEcho"] = true
		case "false":
			definition["NoEcho"] = false
		default:
			return nil, invalid("NoEcho of parameter %s must be true or false.", name)
		}
	}
	if entry, sent := entries["AllowedValues"]; sent {
		if entry.Kind != yaml.SequenceNode {
			return nil, invalid("AllowedValues of parameter %s must be a list.", name)
		}
		values := []any{}
		for _, item := range entry.Content {
			value, ok := sarScalar(item)
			if !ok {
				return nil, invalid("AllowedValues of parameter %s must hold plain values.", name)
			}
			values = append(values, value)
		}
		definition["AllowedValues"] = values
	}
	return definition, nil
}

// sarReferences collects the names a resource takes with Ref and with the
// ${Name} placeholders of Fn::Sub. Conditions, Fn::FindInMap and the other
// functions are not followed.
func sarReferences(node *yaml.Node, found map[string]bool) {
	sub := func(text string) {
		for _, match := range sarSubReference.FindAllStringSubmatch(text, -1) {
			name, _, _ := strings.Cut(match[1], ".")
			found[name] = true
		}
	}
	switch node.Kind {
	case yaml.ScalarNode:
		switch node.Tag {
		case "!Ref":
			found[node.Value] = true
		case "!Sub":
			sub(node.Value)
		}
	case yaml.SequenceNode:
		if node.Tag == "!Sub" && len(node.Content) > 0 && node.Content[0].Kind == yaml.ScalarNode {
			sub(node.Content[0].Value)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i].Value, node.Content[i+1]
			switch {
			case key == "Ref" && value.Kind == yaml.ScalarNode:
				found[value.Value] = true
			case key == "Fn::Sub" && value.Kind == yaml.ScalarNode:
				sub(value.Value)
			case key == "Fn::Sub" && value.Kind == yaml.SequenceNode && len(value.Content) > 0 && value.Content[0].Kind == yaml.ScalarNode:
				sub(value.Content[0].Value)
			}
		}
	}
	for _, child := range node.Content {
		sarReferences(child, found)
	}
}

func sarSortedAny(set map[string]bool) []any {
	out := []any{}
	for _, name := range slices.Sorted(maps.Keys(set)) {
		out = append(out, name)
	}
	return out
}

// sarCapabilities applies the rules the official RequiredCapabilities member
// documents: IAM resources need CAPABILITY_IAM, or CAPABILITY_NAMED_IAM when
// one carries a custom name; the listed resource policies need
// CAPABILITY_RESOURCE_POLICY; nested applications need CAPABILITY_AUTO_EXPAND.
func sarCapabilities(types map[string]string, resources map[string]*yaml.Node) []any {
	need := map[string]bool{}
	for id, kind := range types {
		if nameMember, iam := sarIAMTypes[kind]; iam {
			named := false
			if properties, err := sarEntries(mustEntries(resources[id])["Properties"], "Properties"); err == nil && nameMember != "" {
				_, named = properties[nameMember]
			}
			if named {
				need["CAPABILITY_NAMED_IAM"] = true
			} else {
				need["CAPABILITY_IAM"] = true
			}
		}
		if slices.Contains(sarResourcePolicy, kind) {
			need["CAPABILITY_RESOURCE_POLICY"] = true
		}
		if kind == "AWS::Serverless::Application" {
			need["CAPABILITY_AUTO_EXPAND"] = true
		}
	}
	return sarSortedAny(need)
}

func mustEntries(node *yaml.Node) map[string]*yaml.Node {
	entries, _ := sarEntries(node, "resource")
	return entries
}

type sarVersion struct {
	application, semver, created, sourceURL string
	parameters, capabilities                []any
}

// sarVersionOutput projects a stored version onto an official output shape.
func (q *request) sarVersionOutput(shape string, v sarVersion) map[string]any {
	document := map[string]any{"ApplicationId": v.application, "SemanticVersion": v.semver, "CreationTime": v.created,
		"ParameterDefinitions": v.parameters, "RequiredCapabilities": v.capabilities}
	if v.sourceURL != "" {
		document["SourceCodeUrl"] = v.sourceURL
	}
	if shape == "" {
		return document
	}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(shape, document, 0)
	out, _ := projected.(map[string]any)
	return out
}

func sarScan(row interface{ Scan(...any) error }) (sarVersion, error) {
	var v sarVersion
	var source sql.NullString
	var parameters, capabilities string
	if err := row.Scan(&v.application, &v.semver, &v.created, &source, &parameters, &capabilities); err != nil {
		return v, err
	}
	v.sourceURL = source.String
	if json.Unmarshal([]byte(parameters), &v.parameters) != nil || json.Unmarshal([]byte(capabilities), &v.capabilities) != nil || v.parameters == nil || v.capabilities == nil {
		return v, fmt.Errorf("stored application version %s is damaged", v.semver)
	}
	return v, nil
}

const sarColumns = "application, semver, created, source_code_url, parameters, capabilities"

// sarInsert stores a version inside the caller's transaction.
func (q *request) sarInsert(tx *sql.Tx, application string, t *sarTemplate) (sarVersion, error) {
	v := sarVersion{application: application, semver: dataText(q.input["SemanticVersion"]), sourceURL: dataText(q.input["SourceCodeUrl"]),
		created: q.now().Format("2006-01-02T15:04:05.999999999Z07:00"), parameters: t.parameters, capabilities: t.capabilities}
	var count int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_sar_versions WHERE application=?", application).Scan(&count); err != nil {
		return v, err
	}
	if count >= sarVersionsPerApplication {
		return v, &fault{kind: "limit", message: fmt.Sprintf("The simulator allows at most %d versions per application.", sarVersionsPerApplication)}
	}
	parameters, _ := json.Marshal(v.parameters)
	capabilities, _ := json.Marshal(v.capabilities)
	dependencies, _ := json.Marshal(t.dependencies)
	var source any
	if v.sourceURL != "" {
		source = v.sourceURL
	}
	if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_sar_versions(application, semver, created, source_code_url, parameters, capabilities, dependencies, template) VALUES(?,?,?,?,?,?,?,?)",
		application, v.semver, v.created, source, string(parameters), string(capabilities), string(dependencies), t.body); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return v, &fault{kind: "conflict", message: "Version " + v.semver + " of this application already exists."}
		}
		return v, err
	}
	return v, nil
}

// sarCreated stores the first version of an application that CreateApplication
// created in the same transaction.
func (q *request) sarCreated(tx *sql.Tx, r row) error {
	t, err := sarPackaged(q.input, false)
	if err != nil || t == nil {
		return err
	}
	q.sarFirst, err = q.sarInsert(tx, r.ARN, t)
	return err
}

// sarApplication wraps the generic application operations with the version
// members they return.
func (q *request) sarApplication() (map[string]any, error) {
	switch q.op.Name {
	case "CreateApplication":
		out, err := q.create(0)
		if err != nil {
			return nil, err
		}
		if q.sarFirst.semver != "" {
			out["Version"] = q.sarVersionOutput("Version", q.sarFirst)
		}
		return out, nil
	case "GetApplication":
		if err := q.rejectUnconsumed(map[string]bool{"SemanticVersion": true}); err != nil {
			return nil, err
		}
		r, parent, err := q.lookup()
		if err != nil {
			return nil, err
		}
		out := q.output(r, parent)
		return out, q.sarAttach(out, r.ARN, dataText(q.input["SemanticVersion"]))
	default:
		out, err := q.update()
		if err != nil {
			return nil, err
		}
		return out, q.sarAttach(out, dataText(out["ApplicationId"]), "")
	}
}

// sarReader is satisfied by both a database handle and a transaction.
type sarReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// sarFind returns the named version of an application or, without a name, the
// most recently created one: sql.ErrNoRows when the application has none.
func (q *request) sarFind(db sarReader, arn, semver string) (sarVersion, error) {
	query := "SELECT " + sarColumns + " FROM aws_sar_versions WHERE application=? ORDER BY id DESC LIMIT 1"
	args := []any{arn}
	if semver != "" {
		query = "SELECT " + sarColumns + " FROM aws_sar_versions WHERE application=? AND semver=?"
		args = append(args, semver)
	}
	v, err := sarScan(db.QueryRowContext(q.ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) && semver != "" {
		err = q.missingResource("version", semver, "Version "+semver+" of this application does not exist.")
	}
	return v, err
}

// sarAttach adds the named version, or the most recently created one, to an
// application document.
func (q *request) sarAttach(out map[string]any, arn, semver string) error {
	v, err := q.sarFind(q.e.store.db, arn, semver)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	out["Version"] = q.sarVersionOutput("Version", v)
	return nil
}

func sarCreateVersionCheck(input map[string]any) error {
	if _, sent := input["TemplateBody"]; !sent {
		return invalid("TemplateBody is required: the simulator reads no S3 objects.")
	}
	_, err := sarPackaged(input, true)
	return err
}

func sarCreateVersion(q *request) (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	t, err := sarPackaged(q.input, true)
	if err != nil {
		return nil, err
	}
	var v sarVersion
	if err := q.commit(func(tx *sql.Tx) error {
		// A DeleteApplication that committed after the lookup leaves nothing to
		// attach the version to: answer as for an unknown application.
		var present int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_resources WHERE arn=?", r.ARN).Scan(&present); err != nil {
			return err
		}
		if present == 0 {
			return q.missingResource("application", r.ARN, "The application "+r.ARN+" does not exist.")
		}
		var inserted error
		v, inserted = q.sarInsert(tx, r.ARN, t)
		return inserted
	}); err != nil {
		return nil, err
	}
	return q.sarVersionOutput(q.official.Output, v), nil
}

func sarListVersions(q *request) (map[string]any, error) {
	if err := q.rejectUnconsumed(map[string]bool{"MaxItems": true, "NextToken": true}); err != nil {
		return nil, err
	}
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	limit := 100
	if n, sent := q.input["MaxItems"].(int64); sent {
		limit = int(n)
	}
	after := int64(0)
	if token, sent := q.input["NextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, r.ARN); !ok {
			return nil, &fault{kind: "token", message: "The NextToken does not belong to this ListApplicationVersions request."}
		}
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT id, "+sarColumns+" FROM aws_sar_versions WHERE application=? AND id>? ORDER BY id LIMIT ?", r.ARN, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions, out := []any{}, map[string]any{}
	for rows.Next() {
		var id int64
		var v sarVersion
		var source sql.NullString
		var parameters, capabilities string
		if err := rows.Scan(&id, &v.application, &v.semver, &v.created, &source, &parameters, &capabilities); err != nil {
			return nil, err
		}
		if len(versions) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, r.ARN, after)
			break
		}
		item := map[string]any{"ApplicationId": v.application, "SemanticVersion": v.semver, "CreationTime": v.created}
		if source.Valid {
			item["SourceCodeUrl"] = source.String
		}
		versions, after = append(versions, item), id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["Versions"] = versions
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	result, _ := projected.(map[string]any)
	return result, nil
}
