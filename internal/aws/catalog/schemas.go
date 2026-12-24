package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// eventBridgeSchemas stores custom registries, their schemas and every version
// of a schema. A schema row holds its current version and the list of all; a
// schemaVersion row holds the content of one.
var eventBridgeSchemas = &Service{
	Model: "schemas", Title: "Amazon EventBridge Schemas", IAMPrefix: "schemas", Issues: []int{1078},
	Resources: []*Resource{
		{Kind: "registry", Shape: "DescribeRegistryResponse", Summary: "RegistrySummary", ID: "name",
			ARN:       "arn:{partition}:schemas:{region}:{account}:registry/{name}",
			ARNMember: "RegistryArn", NameMember: "RegistryName", Unique: true, Limit: 10, TagOnCreate: "TagResource"},
		{Kind: "schema", Shape: "DescribeSchemaResponse", Summary: "SchemaSummary", Parent: "registry", ID: "uuid",
			ARN:       "arn:{partition}:schemas:{region}:{account}:schema/{parentName}/{name}",
			ARNMember: "SchemaArn", NameMember: "SchemaName", Unique: true, Limit: 100, Cascade: true, TagOnCreate: "TagResource",
			Generate:        map[string]any{"RegistryName": "$parentName", "LastModified": "$now"},
			ProjectResponse: schemasCountVersions},
		// The ARN of a version is internal: the official one is that of the schema.
		{Kind: "schemaVersion", Shape: "SchemaVersionSummary", Parent: "schema", ID: "name",
			ARN:        "arn:{partition}:schemas:{region}:{account}:schema-version/{parent}/{name}",
			NameMember: "SchemaVersion", Unique: true, Limit: 100},
	},
	Ops: []Op{
		{Name: "CreateRegistry", Kind: Create, Resource: "registry", Check: schemasNames},
		{Name: "DescribeRegistry", Kind: Read, Resource: "registry", Lookup: "RegistryName"},
		{Name: "UpdateRegistry", Kind: Update, Resource: "registry", Lookup: "RegistryName", Fields: []string{"Description"}},
		{Name: "DeleteRegistry", Kind: Delete, Resource: "registry", Lookup: "RegistryName"},
		{Name: "ListRegistries", Kind: List, Resource: "registry", Accept: []string{"RegistryNamePrefix", "Scope"}, Check: schemasScope, Keep: schemasPrefix("RegistryName")},
		{Name: "CreateSchema", Kind: Create, Resource: "schema", Parent: "RegistryName", Check: schemasNames, Record: schemasRecordVersion},
		{Name: "DescribeSchema", Kind: Read, Resource: "schema", Lookup: "SchemaName", Parent: "RegistryName", Handle: schemasDescribe, Described: true},
		{Name: "UpdateSchema", Kind: Update, Resource: "schema", Lookup: "SchemaName", Parent: "RegistryName", Accept: []string{"ClientTokenId"},
			Fields: []string{"Content", "Description", "Type"}, Touch: []string{"LastModified"}, Record: schemasRecordVersion},
		{Name: "DeleteSchema", Kind: Delete, Resource: "schema", Lookup: "SchemaName", Parent: "RegistryName"},
		{Name: "ListSchemas", Kind: List, Resource: "schema", Parent: "RegistryName", Accept: []string{"SchemaNamePrefix"}, Keep: schemasPrefix("SchemaName")},
		{Name: "SearchSchemas", Kind: List, Resource: "schema", Parent: "RegistryName", Element: "SearchSchemaSummary", Accept: []string{"Keywords"}, Keep: schemasMatch},
		{Name: "ListSchemaVersions", Kind: List, Resource: "schemaVersion", Parent: "SchemaName", Ancestor: "RegistryName", AuthorizeParent: true},
		{Name: "DeleteSchemaVersion", Kind: Delete, Resource: "schemaVersion", Lookup: "SchemaVersion", Parent: "SchemaName", Ancestor: "RegistryName", AuthorizeParent: true, Record: schemasForgetVersion},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: schemasTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn", Check: schemasTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn", Check: schemasTaggable},
	},
	Bounds: []string{
		"Custom registries, schemas and schema versions are stored and served. The registries that AWS provides (aws.events and discovered-schemas) do not exist here: ListRegistries with the scope AWS is refused, and a registry name cannot begin with aws.",
		"Content must be one JSON object, and with the type OpenApi3 its openapi member must name a 3.x version; it is not checked further against either specification. No event is validated against a schema.",
		"UpdateSchema creates a version when the content or the type changes. Version numbers count up from 1 and are not used again. Deleting the current version makes the newest remaining one current; the only version cannot be deleted, use DeleteSchema.",
		"SearchSchemas returns the schemas of one registry whose name, description or current content contains every keyword, without regard to case.",
		"A Region holds 10 registries, a registry 100 schemas and a schema 100 versions, the default quotas of AWS. A schema is at most 64 KiB with its metadata, below the 100000 characters of the API.",
		"Discoverers, GetDiscoveredSchema, code bindings, ExportSchema and resource policies are not implemented and return HTTP 501.",
	},
}

var (
	schemasRegistryName = regexp.MustCompile(`^[0-9A-Za-z._-]{1,64}$`)
	schemasSchemaName   = regexp.MustCompile(`^[0-9A-Za-z._@-]{1,385}$`)
)

func schemasNames(input map[string]any) error {
	registry := dataText(input["RegistryName"])
	if !schemasRegistryName.MatchString(registry) || strings.HasPrefix(registry, "aws.") {
		return invalid("RegistryName must have 1 to 64 letters, digits, periods, hyphens or underscores and not begin with aws.")
	}
	if name, sent := input["SchemaName"]; sent && !schemasSchemaName.MatchString(dataText(name)) {
		return invalid("SchemaName must have 1 to 385 letters, digits, periods, hyphens, underscores or at signs.")
	}
	return nil
}

func schemasScope(input map[string]any) error {
	scope, sent := input["Scope"]
	if !sent || strings.EqualFold(dataText(scope), "Local") {
		return nil
	}
	if strings.EqualFold(dataText(scope), "AWS") {
		return &fault{kind: "unsupported", message: "The simulator does not have the registries that AWS provides."}
	}
	return invalid("Scope must be Local or AWS.")
}

// schemasTaggable keeps the internal ARN of a version out of the tag operations.
func schemasTaggable(input map[string]any) error {
	if arn := dataText(input["ResourceArn"]); strings.Contains(arn, ":schema-version/") {
		return &fault{kind: "notfound", message: fmt.Sprintf("The resource %s does not exist.", arn)}
	}
	return nil
}

// schemasPrefix selects the documents whose name begins with the request
// member of the same name with the suffix Prefix.
func schemasPrefix(member string) func(input, document map[string]any) bool {
	return func(input, document map[string]any) bool {
		return strings.HasPrefix(dataText(document[member]), dataText(input[member+"Prefix"]))
	}
}

func schemasMatch(input, document map[string]any) bool {
	text := strings.ToLower(dataText(document["SchemaName"]) + "\n" + dataText(document["Description"]) + "\n" + dataText(document["Content"]))
	keywords := strings.Fields(strings.ToLower(dataText(input["Keywords"])))
	return len(keywords) > 0 && !slices.ContainsFunc(keywords, func(keyword string) bool { return !strings.Contains(text, keyword) })
}

func schemasCountVersions(document map[string]any) {
	versions, _ := document["SchemaVersions"].([]any)
	document["VersionCount"] = int64(len(versions))
}

func schemasCheckContent(document map[string]any) error {
	content, err := parseEventDocument(dataText(document["Content"]))
	if err != nil {
		return invalid("Content must be one JSON object.")
	}
	if document["Type"] == "OpenApi3" && !strings.HasPrefix(dataText(content["openapi"]), "3.") {
		return invalid("Content of the type OpenApi3 must have an openapi member that names a 3.x version.")
	}
	return nil
}

// schemasRecordVersion stores the content of a created schema, or the changed
// content of an updated one, as the next version and makes it current.
func schemasRecordVersion(q *request, tx *sql.Tx, r *row) error {
	if q.op.Kind == Update {
		previous, err := findARN(tx, r.Service, r.ARN)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err != nil || previous.Document["Content"] == r.Document["Content"] && previous.Document["Type"] == r.Document["Type"] {
			return nil // The write of a schema that is gone fails by itself.
		}
	}
	if err := schemasCheckContent(r.Document); err != nil {
		return err
	}
	last, _ := Number(r.Document["LastVersion"])
	number := int64(last) + 1
	version, now := strconv.FormatInt(number, 10), q.now().Format(time.RFC3339Nano)
	r.Document["LastVersion"], r.Document["SchemaVersion"], r.Document["VersionCreatedDate"] = number, version, now
	versions, _ := r.Document["SchemaVersions"].([]any)
	r.Document["SchemaVersions"] = append(versions, map[string]any{"SchemaVersion": version, "Type": r.Document["Type"], "CreatedDate": now})
	stored := row{Service: r.Service, Region: r.Region, Kind: "schemaVersion", Parent: r.ID, ID: version, Name: version, Tags: map[string]string{}, Document: map[string]any{}}
	for _, member := range []string{"SchemaArn", "SchemaName", "SchemaVersion", "Type", "Content", "VersionCreatedDate"} {
		stored.Document[member] = r.Document[member]
	}
	res := q.b.spec.resource(stored.Kind)
	stored.ARN = q.formatARN(res, version, version, r)
	return insertNewResource(tx, res, &stored, nil)
}

// schemasForgetVersion takes a deleted version out of its schema. When it was
// the current one, the newest version that remains becomes current.
func schemasForgetVersion(q *request, tx *sql.Tx, r *row) error {
	schema, err := find(tx, r.Service, r.Region, "schema", q.ancestorRow.ID, r.Parent)
	if err != nil {
		return err
	}
	versions, _ := schema.Document["SchemaVersions"].([]any)
	versions = slices.DeleteFunc(versions, func(version any) bool {
		item, _ := version.(map[string]any)
		return item["SchemaVersion"] == r.Name
	})
	if len(versions) == 0 {
		return invalid("Version %s is the only version of the schema; use DeleteSchema.", r.Name)
	}
	schema.Document["SchemaVersions"], schema.Document["LastModified"] = versions, q.now().Format(time.RFC3339Nano)
	if schema.Document["SchemaVersion"] == r.Name {
		newest, _ := versions[len(versions)-1].(map[string]any)
		current, err := find(tx, r.Service, r.Region, r.Kind, r.Parent, dataText(newest["SchemaVersion"]))
		if err != nil {
			return err
		}
		maps.Copy(schema.Document, current.Document)
	}
	return updateRow(tx, schema)
}

// schemasDescribe reads a schema as it is in its current version or in the
// version that the request names.
func schemasDescribe(q *request) (map[string]any, error) {
	r, parent, err := q.lookup()
	if err != nil {
		return nil, err
	}
	if version, sent := q.input["SchemaVersion"].(string); sent {
		stored, err := find(q.readStore(), r.Service, r.Region, "schemaVersion", r.ID, version)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &fault{kind: "notfound", message: fmt.Sprintf("Version %s of the schema %s does not exist.", version, r.Name)}
		}
		if err != nil {
			return nil, err
		}
		maps.Copy(r.Document, stored.Document)
	}
	return q.output(r, parent), nil
}
