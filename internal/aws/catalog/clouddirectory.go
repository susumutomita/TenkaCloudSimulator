package catalog

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Amazon Cloud Directory: development schemas and their facets stay catalog
// rows (kinds "schema" and "facet", as the earlier generic workflow stored
// them); published and applied schemas, directories, objects, their
// attributes and parent-child links live in the tables below. Nothing runs
// in the background. See docs/aws-clouddirectory.md for every limit.
const cdModel = "clouddirectory"

const cdSchema = `
CREATE TABLE IF NOT EXISTS aws_cd_schemas(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('published','applied')),
 name TEXT NOT NULL, version TEXT NOT NULL, directory_id TEXT, facets TEXT NOT NULL,
 seq INTEGER NOT NULL UNIQUE, created_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_cd_directories(
 region TEXT NOT NULL, id TEXT NOT NULL, arn TEXT NOT NULL UNIQUE, name TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('ENABLED','DISABLED','DELETED')),
 applied_arn TEXT NOT NULL, root_id TEXT NOT NULL, tags TEXT NOT NULL,
 seq INTEGER NOT NULL UNIQUE, created_ms INTEGER NOT NULL, deleted_ms INTEGER,
 PRIMARY KEY(region,id));
CREATE UNIQUE INDEX IF NOT EXISTS aws_cd_directories_live_name ON aws_cd_directories(region,name) WHERE state<>'DELETED';
CREATE TABLE IF NOT EXISTS aws_cd_objects(
 region TEXT NOT NULL, directory_id TEXT NOT NULL, id TEXT NOT NULL,
 object_type TEXT NOT NULL CHECK(object_type IN ('NODE','LEAF_NODE')), facets TEXT NOT NULL,
 seq INTEGER NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,directory_id,id),
 FOREIGN KEY(region,directory_id) REFERENCES aws_cd_directories(region,id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_cd_attributes(
 region TEXT NOT NULL, directory_id TEXT NOT NULL, object_id TEXT NOT NULL,
 facet TEXT NOT NULL, name TEXT NOT NULL, value TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(region,directory_id,object_id,facet,name),
 FOREIGN KEY(region,directory_id,object_id) REFERENCES aws_cd_objects(region,directory_id,id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_cd_links(
 region TEXT NOT NULL, directory_id TEXT NOT NULL, parent_id TEXT NOT NULL, link_name TEXT NOT NULL,
 child_id TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(region,directory_id,parent_id,link_name),
 FOREIGN KEY(region,directory_id,parent_id) REFERENCES aws_cd_objects(region,directory_id,id) ON DELETE CASCADE,
 FOREIGN KEY(region,directory_id,child_id) REFERENCES aws_cd_objects(region,directory_id,id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_cd_links_child ON aws_cd_links(region,directory_id,child_id,seq);`

// Documented on the "Amazon Cloud Directory Limits" page (per Region).
const (
	cdFacetsPerSchema        = 30
	cdAttributesPerFacet     = 1000
	cdRequiredPerFacet       = 30
	cdDefaultsPerFacet       = 10
	cdPublishedSchemas       = 20
	cdDirectories            = 100
	cdPageElements           = 30
	cdFacetsPerObject        = 5
	cdPathDepth              = 15
	cdLinkNameBytes          = 64
	cdAttributeValueBytes    = 2048
	cdTagsPerDirectory       = 50
	cdNamedAttributesPerRead = 1000
)

// Simulator bounds, not AWS quotas. Tests lower them.
var (
	cdObjectsPerDirectory    = 10000
	cdAttributeBytesRegion   = int64(16 << 20)
	cdDeletedDirectoriesKept = 100
)

var (
	cdNumberValue = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)
	cdARNPattern  = regexp.MustCompile(`^arn:aws:clouddirectory:([a-z0-9-]+):([0-9]{12}):(.+)$`)
)

func cdFault(kind, code, format string, args ...any) error {
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}

func cdNotFound(format string, args ...any) error {
	return cdFault("notfound", "ResourceNotFoundException", format, args...)
}

func cdFacetInvalid(format string, args ...any) error {
	return cdFault("validation", "FacetValidationException", format, args...)
}

func cdInvalidArn(arn string) error {
	return cdFault("validation", "InvalidArnException", "%q is not an Amazon Cloud Directory ARN of the expected kind.", arn)
}

// cdRef is a parsed Cloud Directory ARN.
type cdRef struct {
	kind                      string // development, published, applied, directory
	arn, name, version, dirID string
}

// cdParse parses an ARN and requires it to belong to this account and
// Region: an ARN of another Region or account is not found here.
func (q *request) cdParse(arn string, kinds ...string) (cdRef, error) {
	m := cdARNPattern.FindStringSubmatch(arn)
	if m == nil {
		return cdRef{}, cdInvalidArn(arn)
	}
	parts := strings.Split(m[3], "/")
	ref := cdRef{arn: arn}
	switch {
	case len(parts) == 3 && parts[0] == "schema" && parts[1] == "development":
		ref.kind, ref.name = "development", parts[2]
	case len(parts) == 4 && parts[0] == "schema" && parts[1] == "published":
		ref.kind, ref.name, ref.version = "published", parts[2], parts[3]
	case len(parts) == 2 && parts[0] == "directory":
		ref.kind, ref.dirID = "directory", parts[1]
	case len(parts) == 5 && parts[0] == "directory" && parts[2] == "schema":
		ref.kind, ref.dirID, ref.name, ref.version = "applied", parts[1], parts[3], parts[4]
	default:
		return cdRef{}, cdInvalidArn(arn)
	}
	for _, part := range parts {
		if part == "" {
			return cdRef{}, cdInvalidArn(arn)
		}
	}
	if !slices.Contains(kinds, ref.kind) {
		return cdRef{}, cdInvalidArn(arn)
	}
	if m[1] != q.region || m[2] != q.e.cfg.Account {
		return cdRef{}, cdNotFound("%s does not exist in this account and Region.", arn)
	}
	return ref, nil
}

func (q *request) cdARN(resource string) string {
	return "arn:aws:clouddirectory:" + q.region + ":" + q.e.cfg.Account + ":" + resource
}

func cdText(v any) string { s, _ := v.(string); return s }

func cdEncode(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// cdProject passes a result through the official output shape so only
// modeled members leave and timestamps take the wire form.
func (q *request) cdProject(out map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Amazon Cloud Directory output")
	}
	return value.(map[string]any), nil
}

func cdTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

// cdNewObjectID draws an opaque object identifier: 32 random bytes in
// unpadded base64url (the format is the simulator's choice).
func cdNewObjectID() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// cdPage returns the page size (MaxResults capped at the documented 30 page
// elements; 30 when absent) and the sequence number a NextToken continues after.
func (q *request) cdPage(scope string) (int, int64, error) {
	limit := cdPageElements
	if v, ok := q.input["MaxResults"]; ok {
		if n, _ := Number(v); n < float64(limit) {
			limit = int(n)
		}
	}
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, &fault{kind: "token", message: "The NextToken is not valid for this request."}
		}
	}
	return limit, after, nil
}

func (q *request) cdToken(scope string, last int64) string {
	return pageToken(q.op.Name, q.region, scope, last)
}

// ----- facets and their attributes -----

// cdFacet is one facet of a schema with the sequence number it pages by.
type cdFacet struct {
	Seq int64 `json:"Seq"`
	// Gen is the facet row's generation in a development schema; a
	// published or applied copy keeps the value it had when copied.
	Gen   int64          `json:"Gen"`
	Facet map[string]any `json:"Facet"`
}

func cdAttributes(facet map[string]any) []map[string]any {
	list, _ := facet["Attributes"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if attr, ok := item.(map[string]any); ok {
			out = append(out, attr)
		}
	}
	return out
}

func cdAttribute(facet map[string]any, name string) map[string]any {
	for _, attr := range cdAttributes(facet) {
		if attr["Name"] == name {
			return attr
		}
	}
	return nil
}

func cdAttrType(attr map[string]any) string {
	def, _ := attr["AttributeDefinition"].(map[string]any)
	return cdText(def["Type"])
}

// cdTypedValue validates a TypedAttributeValue against a facet attribute
// type and returns the stored form: one member, binary as base64 text and
// datetime as epoch milliseconds.
func cdTypedValue(value any, attrType, at string) (map[string]any, error) {
	v, _ := value.(map[string]any)
	if len(v) != 1 {
		return nil, invalid("%s must set exactly one value member.", at)
	}
	want := map[string]string{"STRING": "StringValue", "BINARY": "BinaryValue", "BOOLEAN": "BooleanValue", "NUMBER": "NumberValue", "DATETIME": "DatetimeValue"}[attrType]
	raw, ok := v[want]
	if !ok {
		return nil, cdFacetInvalid("%s must be a %s value for an attribute of type %s.", at, want, attrType)
	}
	switch attrType {
	case "STRING":
		text, _ := raw.(string)
		if len(text) > cdAttributeValueBytes {
			return nil, invalid("%s is longer than %d bytes.", at, cdAttributeValueBytes)
		}
		if strings.ContainsRune(text, 0) {
			return nil, invalid("%s cannot contain the NUL character.", at)
		}
		return map[string]any{want: text}, nil
	case "BINARY":
		data, _ := raw.([]byte)
		if len(data) > cdAttributeValueBytes {
			return nil, invalid("%s is longer than %d bytes.", at, cdAttributeValueBytes)
		}
		return map[string]any{want: base64.StdEncoding.EncodeToString(data)}, nil
	case "BOOLEAN":
		b, _ := raw.(bool)
		return map[string]any{want: b}, nil
	case "NUMBER":
		text, _ := raw.(string)
		if !cdNumberValue.MatchString(text) || len(text) > 128 {
			return nil, invalid("%s is not a decimal number.", at)
		}
		return map[string]any{want: text}, nil
	default: // DATETIME
		t, _ := raw.(time.Time)
		if t.Year() < 1 || t.Year() > 9999 {
			return nil, invalid("%s must be within the years 0001 to 9999.", at)
		}
		return map[string]any{want: t.UnixMilli()}, nil
	}
}

// cdWireValue renders a stored value for the official output shape.
func cdWireValue(stored map[string]any) map[string]any {
	if ms, ok := stored["DatetimeValue"]; ok {
		n, _ := Number(ms)
		return map[string]any{"DatetimeValue": cdTime(int64(n))}
	}
	return stored
}

func cdDecodeValue(text string) (map[string]any, error) {
	var out map[string]any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if err := decoder.Decode(&out); err != nil || len(out) != 1 {
		return nil, fmt.Errorf("stored Cloud Directory value is damaged: %q", text)
	}
	return out, nil
}

// cdFacetAttribute validates one facet attribute of CreateFacet or
// UpdateFacet and returns its stored form.
func cdFacetAttribute(item any, at string) (map[string]any, error) {
	attr, _ := item.(map[string]any)
	name := cdText(attr["Name"])
	if _, ok := attr["AttributeReference"]; ok {
		return nil, invalid("%s: attribute references are not implemented by the simulator.", at)
	}
	definition, ok := attr["AttributeDefinition"].(map[string]any)
	if !ok {
		return nil, cdFacetInvalid("%s needs an AttributeDefinition.", at)
	}
	attrType := cdText(definition["Type"])
	if attrType == "VARIANT" {
		return nil, invalid("%s: VARIANT attributes are not implemented by the simulator.", at)
	}
	if rules, ok := definition["Rules"].(map[string]any); ok && len(rules) > 0 {
		return nil, invalid("%s: attribute rules are not implemented by the simulator.", at)
	}
	stored := map[string]any{"Name": name}
	def := map[string]any{"Type": attrType}
	if value, ok := definition["DefaultValue"]; ok {
		typed, err := cdTypedValue(value, attrType, at+".AttributeDefinition.DefaultValue")
		if err != nil {
			return nil, err
		}
		def["DefaultValue"] = typed
	}
	if immutable, ok := definition["IsImmutable"].(bool); ok {
		def["IsImmutable"] = immutable
	}
	stored["AttributeDefinition"] = def
	if behavior, ok := attr["RequiredBehavior"].(string); ok {
		stored["RequiredBehavior"] = behavior
	}
	return stored, nil
}

// cdCheckFacetLimits applies the documented per-facet limits.
func cdCheckFacetLimits(attrs []map[string]any) error {
	if len(attrs) > cdAttributesPerFacet {
		return cdFault("limit", "LimitExceededException", "A facet can have at most %d attributes.", cdAttributesPerFacet)
	}
	required, defaults := 0, 0
	for _, attr := range attrs {
		if attr["RequiredBehavior"] == "REQUIRED_ALWAYS" {
			required++
		}
		if def, _ := attr["AttributeDefinition"].(map[string]any); def["DefaultValue"] != nil {
			defaults++
		}
	}
	if required > cdRequiredPerFacet {
		return cdFault("limit", "LimitExceededException", "A facet can have at most %d required attributes.", cdRequiredPerFacet)
	}
	if defaults > cdDefaultsPerFacet {
		return cdFault("limit", "LimitExceededException", "A facet can have at most %d attributes with default values.", cdDefaultsPerFacet)
	}
	return nil
}

// cdOutputAttribute is the FacetAttribute of ListFacetAttributes.
func cdOutputAttribute(attr map[string]any) map[string]any {
	out := map[string]any{"Name": attr["Name"]}
	if def, ok := attr["AttributeDefinition"].(map[string]any); ok {
		copied := map[string]any{"Type": def["Type"]}
		if v, ok := def["DefaultValue"].(map[string]any); ok {
			copied["DefaultValue"] = cdWireValue(v)
		}
		if v, ok := def["IsImmutable"]; ok {
			copied["IsImmutable"] = v
		}
		out["AttributeDefinition"] = copied
	}
	if v, ok := attr["RequiredBehavior"]; ok {
		out["RequiredBehavior"] = v
	}
	return out
}

// ----- schemas -----

// cdDevSchema reads a development schema row by its ARN.
func cdDevSchema(db querier, ref cdRef) (row, error) {
	found, err := findARN(db, cdModel, ref.arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, cdNotFound("Development schema %s does not exist.", ref.arn)
	}
	return found, err
}

// cdSchemaFacets returns the facets of any schema ARN in sequence order.
func (q *request) cdSchemaFacets(db querier, ref cdRef) ([]cdFacet, error) {
	if ref.kind == "development" {
		schema, err := cdDevSchema(db, ref)
		if err != nil {
			return nil, err
		}
		rows, err := list(db, cdModel, q.region, "facet", schema.ID)
		if err != nil {
			return nil, err
		}
		out := make([]cdFacet, 0, len(rows))
		for _, r := range rows {
			out = append(out, cdFacet{Seq: r.Seq, Gen: r.Generation, Facet: r.Document})
		}
		return out, nil
	}
	var text string
	err := db.QueryRow("SELECT facets FROM aws_cd_schemas WHERE arn=? AND region=?", ref.arn, q.region).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, cdNotFound("Schema %s does not exist.", ref.arn)
	}
	if err != nil {
		return nil, err
	}
	return cdDecodeFacets(text)
}

func cdDecodeFacets(text string) ([]cdFacet, error) {
	var facets []cdFacet
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if err := decoder.Decode(&facets); err != nil {
		return nil, fmt.Errorf("stored Cloud Directory schema facets are damaged: %w", err)
	}
	return facets, nil
}

func cdFacetNamed(facets []cdFacet, name string) (map[string]any, bool) {
	for _, f := range facets {
		if f.Facet["Name"] == name {
			return f.Facet, true
		}
	}
	return nil, false
}

func cdFacetMissing(schema, name string) error {
	return cdFault("notfound", "FacetNotFoundException", "Facet %s does not exist in schema %s.", name, schema)
}

// cdDevOnly refuses facet changes in published and applied schemas.
func cdDevOnly(ref cdRef) error {
	if ref.kind != "development" {
		return invalid("The simulator changes facets of development schemas only; %s is a %s schema.", ref.arn, ref.kind)
	}
	return nil
}

func (q *request) cdCreateFacet() (map[string]any, error) {
	arn := cdText(q.input["SchemaArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	ref, err := q.cdParse(arn, "development", "published", "applied")
	if err != nil {
		return nil, err
	}
	if err := cdDevOnly(ref); err != nil {
		return nil, err
	}
	name := cdText(q.input["Name"])
	list, _ := q.input["Attributes"].([]any)
	var attrs []any
	stored := make([]map[string]any, 0, len(list))
	seen := map[string]bool{}
	for i, item := range list {
		attr, err := cdFacetAttribute(item, fmt.Sprintf("Attributes[%d]", i))
		if err != nil {
			return nil, err
		}
		if seen[cdText(attr["Name"])] {
			return nil, cdFacetInvalid("Attribute %s is listed twice.", attr["Name"])
		}
		seen[cdText(attr["Name"])] = true
		stored = append(stored, attr)
		attrs = append(attrs, attr)
	}
	if err := cdCheckFacetLimits(stored); err != nil {
		return nil, err
	}
	document := map[string]any{"Name": name}
	for _, member := range []string{"ObjectType", "FacetStyle"} {
		if v, ok := q.input[member]; ok {
			document[member] = v
		}
	}
	if attrs != nil {
		document["Attributes"] = attrs
	}
	err = q.commit(func(tx *sql.Tx) error {
		schema, err := cdDevSchema(tx, ref)
		if err != nil {
			return err
		}
		taken, err := nameTaken(tx, cdModel, q.region, "facet", schema.ID, name)
		if err != nil {
			return err
		}
		if taken {
			return cdFault("conflict", "FacetAlreadyExistsException", "Facet %s already exists in schema %s.", name, arn)
		}
		count, err := countKind(tx, cdModel, q.region, "facet", schema.ID)
		if err != nil {
			return err
		}
		if count >= cdFacetsPerSchema {
			return cdFault("limit", "LimitExceededException", "A schema can have at most %d facets.", cdFacetsPerSchema)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return insertRow(tx, row{Service: cdModel, Region: q.region, Kind: "facet", Parent: schema.ID, ID: name, Name: name,
			ARN: schema.ARN + "/facet/" + name, Document: document, Tags: map[string]string{}, Seq: seq})
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// cdDevFacet reads a facet row of a development schema inside a transaction.
func (q *request) cdDevFacet(tx *sql.Tx, ref cdRef, name string) (row, error) {
	schema, err := cdDevSchema(tx, ref)
	if err != nil {
		return row{}, err
	}
	found, err := findARN(tx, cdModel, schema.ARN+"/facet/"+name)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, cdFacetMissing(ref.arn, name)
	}
	return found, err
}

func (q *request) cdUpdateFacet() (map[string]any, error) {
	arn := cdText(q.input["SchemaArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	ref, err := q.cdParse(arn, "development", "published", "applied")
	if err != nil {
		return nil, err
	}
	if err := cdDevOnly(ref); err != nil {
		return nil, err
	}
	updates, _ := q.input["AttributeUpdates"].([]any)
	type change struct {
		name, action string
		attr         map[string]any
	}
	changes := make([]change, 0, len(updates))
	seen := map[string]bool{}
	for i, item := range updates {
		update, _ := item.(map[string]any)
		at := fmt.Sprintf("AttributeUpdates[%d]", i)
		action, ok := update["Action"].(string)
		if !ok {
			return nil, invalid("%s needs an Action.", at)
		}
		raw, ok := update["Attribute"].(map[string]any)
		if !ok {
			return nil, invalid("%s needs an Attribute.", at)
		}
		name := cdText(raw["Name"])
		if seen[name] {
			return nil, cdFacetInvalid("Attribute %s is updated twice.", name)
		}
		seen[name] = true
		c := change{name: name, action: action}
		if action == "CREATE_OR_UPDATE" {
			attr, err := cdFacetAttribute(raw, at+".Attribute")
			if err != nil {
				return nil, err
			}
			c.attr = attr
		}
		changes = append(changes, c)
	}
	name := cdText(q.input["Name"])
	err = q.commit(func(tx *sql.Tx) error {
		current, err := q.cdDevFacet(tx, ref, name)
		if err != nil {
			return err
		}
		document := map[string]any{}
		for k, v := range current.Document {
			document[k] = v
		}
		if v, ok := q.input["ObjectType"]; ok {
			document["ObjectType"] = v
		}
		attrs := cdAttributes(document)
		for _, c := range changes {
			index := slices.IndexFunc(attrs, func(a map[string]any) bool { return a["Name"] == c.name })
			switch {
			case c.action == "DELETE" && index < 0:
				return cdFault("validation", "InvalidFacetUpdateException", "Facet %s has no attribute %s to delete.", name, c.name)
			case c.action == "DELETE":
				attrs = slices.Delete(attrs, index, index+1)
			case index >= 0:
				attrs[index] = c.attr
			default:
				attrs = append(attrs, c.attr)
			}
		}
		if err := cdCheckFacetLimits(attrs); err != nil {
			return err
		}
		list := make([]any, 0, len(attrs))
		for _, attr := range attrs {
			list = append(list, attr)
		}
		if len(list) > 0 {
			document["Attributes"] = list
		} else {
			delete(document, "Attributes")
		}
		current.Document = document
		return updateRow(tx, current)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) cdDeleteFacet() (map[string]any, error) {
	arn := cdText(q.input["SchemaArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	ref, err := q.cdParse(arn, "development", "published", "applied")
	if err != nil {
		return nil, err
	}
	if err := cdDevOnly(ref); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := q.cdDevFacet(tx, ref, cdText(q.input["Name"]))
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

// cdReadFacet authorizes and reads one facet of any schema.
func (q *request) cdReadFacet() (cdFacet, []cdFacet, error) {
	arn := cdText(q.input["SchemaArn"])
	if err := q.authorize(arn); err != nil {
		return cdFacet{}, nil, err
	}
	ref, err := q.cdParse(arn, "development", "published", "applied")
	if err != nil {
		return cdFacet{}, nil, err
	}
	facets, err := q.cdSchemaFacets(q.e.store.db, ref)
	if err != nil {
		return cdFacet{}, nil, err
	}
	name, ok := q.input["Name"].(string)
	if !ok {
		return cdFacet{}, facets, nil
	}
	for _, f := range facets {
		if f.Facet["Name"] == name {
			return f, facets, nil
		}
	}
	return cdFacet{}, nil, cdFacetMissing(arn, name)
}

func (q *request) cdGetFacet() (map[string]any, error) {
	found, _, err := q.cdReadFacet()
	if err != nil {
		return nil, err
	}
	facet := found.Facet
	out := map[string]any{"Name": facet["Name"]}
	for _, member := range []string{"ObjectType", "FacetStyle"} {
		if v, ok := facet[member]; ok {
			out[member] = v
		}
	}
	return q.cdProject(map[string]any{"Facet": out})
}

func (q *request) cdListFacetNames() (map[string]any, error) {
	_, facets, err := q.cdReadFacet()
	if err != nil {
		return nil, err
	}
	limit, after, err := q.cdPage(cdText(q.input["SchemaArn"]))
	if err != nil {
		return nil, err
	}
	names := []any{}
	out := map[string]any{}
	var last int64
	for _, f := range facets {
		if f.Seq <= after {
			continue
		}
		if len(names) == limit {
			out["NextToken"] = q.cdToken(cdText(q.input["SchemaArn"]), last)
			break
		}
		names, last = append(names, f.Facet["Name"]), f.Seq
	}
	out["FacetNames"] = names
	return q.cdProject(out)
}

func (q *request) cdListFacetAttributes() (map[string]any, error) {
	facet, _, err := q.cdReadFacet()
	if err != nil {
		return nil, err
	}
	// Attributes page by position; the token is bound to the facet's
	// generation, so a facet changed between pages refuses the old token
	// instead of skipping or repeating attributes.
	scope := fmt.Sprintf("%s\x00%s\x00%d\x00%d", cdText(q.input["SchemaArn"]), cdText(q.input["Name"]), facet.Seq, facet.Gen)
	limit, after, err := q.cdPage(scope)
	if err != nil {
		return nil, err
	}
	attrs := cdAttributes(facet.Facet)
	list := []any{}
	out := map[string]any{}
	// The position stays an int64: a slice is indexed with it directly, so
	// no token value is narrowed.
	for i := max(after, 0); i < int64(len(attrs)); i++ {
		if len(list) == limit {
			out["NextToken"] = q.cdToken(scope, i)
			break
		}
		list = append(list, cdOutputAttribute(attrs[i]))
	}
	out["Attributes"] = list
	return q.cdProject(out)
}

func (q *request) cdDeleteSchema() (map[string]any, error) {
	arn := cdText(q.input["SchemaArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	ref, err := q.cdParse(arn, "development", "published", "applied")
	if err != nil {
		return nil, err
	}
	if ref.kind == "applied" {
		return nil, invalid("Only development and published schemas can be deleted; %s is applied to a directory.", arn)
	}
	err = q.commit(func(tx *sql.Tx) error {
		if ref.kind == "published" {
			res, err := tx.Exec("DELETE FROM aws_cd_schemas WHERE arn=? AND region=? AND kind='published'", arn, q.region)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n == 0 {
				if err != nil {
					return err
				}
				return cdNotFound("Published schema %s does not exist.", arn)
			}
			return nil
		}
		schema, err := cdDevSchema(tx, ref)
		if err != nil {
			return err
		}
		if err := deleteChildren(tx, cdModel, q.region, schema.ID, []string{"facet"}); err != nil {
			return err
		}
		return deleteRow(tx, schema)
	})
	if err != nil {
		return nil, err
	}
	return q.cdProject(map[string]any{"SchemaArn": arn})
}

func (q *request) cdPublishSchema() (map[string]any, error) {
	arn := cdText(q.input["DevelopmentSchemaArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	ref, err := q.cdParse(arn, "development", "published", "applied")
	if err != nil {
		return nil, err
	}
	if err := cdDevOnly(ref); err != nil {
		return nil, err
	}
	if _, ok := q.input["MinorVersion"]; ok {
		return nil, invalid("MinorVersion is not implemented by the simulator: schemas are published with a major version only and are never upgraded in place.")
	}
	name, ok := q.input["Name"].(string)
	if !ok {
		name = ref.name
	}
	version := cdText(q.input["Version"])
	published := q.cdARN("schema/published/" + name + "/" + version)
	err = q.commit(func(tx *sql.Tx) error {
		facets, err := q.cdSchemaFacets(tx, ref)
		if err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_cd_schemas WHERE arn=?)", published).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return cdFault("conflict", "SchemaAlreadyPublishedException", "Schema %s is already published.", published)
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_cd_schemas WHERE region=? AND kind='published'", q.region).Scan(&count); err != nil {
			return err
		}
		if count >= cdPublishedSchemas {
			return cdFault("limit", "LimitExceededException", "A Region can have at most %d published schemas.", cdPublishedSchemas)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO aws_cd_schemas(arn, region, kind, name, version, facets, seq, created_ms) VALUES(?,?,?,?,?,?,?,?)",
			published, q.region, "published", name, version, cdEncode(facets), seq, q.now().UnixMilli())
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.cdProject(map[string]any{"PublishedSchemaArn": published})
}

func (q *request) cdListPublishedSchemaArns() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filter, filtered := q.input["SchemaArn"].(string)
	if filtered {
		if _, err := q.cdParse(filter, "published"); err != nil {
			return nil, err
		}
	}
	limit, after, err := q.cdPage(filter)
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT arn, seq FROM aws_cd_schemas WHERE region=? AND kind='published' AND (?='' OR arn=?) AND seq>? ORDER BY seq LIMIT ?",
		q.region, filter, filter, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	arns := []any{}
	out := map[string]any{}
	var last int64
	for rows.Next() {
		var arn string
		var seq int64
		if err := rows.Scan(&arn, &seq); err != nil {
			return nil, err
		}
		if len(arns) == limit {
			out["NextToken"] = q.cdToken(filter, last)
			break
		}
		arns, last = append(arns, arn), seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if filtered && len(arns) == 0 && after == 0 {
		return nil, cdNotFound("Published schema %s does not exist.", filter)
	}
	out["SchemaArns"] = arns
	return q.cdProject(out)
}
