package catalog

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Each hand-written rule refuses its input with the documented error and
// stores nothing.
func TestCloudDirectoryRefusalsStoreNothing(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	c.ok("CreateObject", w.group("a", "/", "a"))
	leaf := str(c.ok("CreateObject", w.user("x@example.com", "/a", "x"))["ObjectIdentifier"])
	value := func(v map[string]any) map[string]any {
		in := w.user("v@example.com", "", "")
		in["ObjectAttributeList"] = append(in["ObjectAttributeList"].([]any), map[string]any{"Key": w.key("user", "age"), "Value": v})
		return in
	}
	typed := func(name string, v map[string]any) map[string]any {
		in := w.user("v@example.com", "", "")
		in["ObjectAttributeList"] = append(in["ObjectAttributeList"].([]any), map[string]any{"Key": w.key("user", name), "Value": v})
		return in
	}
	update := func(name, action string, v map[string]any) map[string]any {
		a := map[string]any{"ObjectAttributeActionType": action}
		if v != nil {
			a["ObjectAttributeUpdateValue"] = v
		}
		return w.ref("ObjectReference", "$"+leaf, map[string]any{"AttributeUpdates": []any{map[string]any{"ObjectAttributeKey": w.key("user", name), "ObjectAttributeAction": a}}})
	}
	facet := func(attrs ...any) map[string]any {
		return map[string]any{"SchemaArn": w.dev, "Name": "f", "ObjectType": "NODE", "Attributes": attrs}
	}
	long := strings.Repeat("é", 33) // 66 UTF-8 bytes, 33 characters
	for _, tc := range []struct {
		name, op string
		input    map[string]any
		status   int
		code     string
	}{
		{"number with letters", "CreateObject", value(map[string]any{"NumberValue": "abc"}), 400, "ValidationException"},
		{"number with leading zero", "CreateObject", value(map[string]any{"NumberValue": "01"}), 400, "ValidationException"},
		{"number with a trailing dot", "CreateObject", value(map[string]any{"NumberValue": "1."}), 400, "ValidationException"},
		{"value of the wrong type", "CreateObject", value(map[string]any{"StringValue": "1"}), 400, "FacetValidationException"},
		{"two value members", "CreateObject", value(map[string]any{"NumberValue": "1", "StringValue": "1"}), 400, "ValidationException"},
		{"NUL in a string", "CreateObject", typed("badge", map[string]any{"StringValue": "a\x00b"}), 400, "ValidationException"},
		{"string over 2048 bytes", "CreateObject", typed("badge", map[string]any{"StringValue": strings.Repeat("a", 2049)}), 400, "ValidationException"},
		{"binary over 2048 bytes", "CreateObject", typed("avatar", map[string]any{"BinaryValue": strings.Repeat("AAAA", 683)}), 400, "ValidationException"},
		{"datetime before year 1", "CreateObject", typed("joined", map[string]any{"DatetimeValue": "0000-06-01T00:00:00Z"}), 400, "ValidationException"},
		{"attribute the facet lacks", "CreateObject", typed("nope", map[string]any{"StringValue": "x"}), 400, "FacetValidationException"},
		{"required attribute missing", "CreateObject", map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{map[string]any{"SchemaArn": w.applied, "FacetName": "user"}}}, 400, "FacetValidationException"},
		{"attribute set twice", "CreateObject", typed("email", map[string]any{"StringValue": "y@example.com"}), 400, "ValidationException"},
		{"facet listed twice", "CreateObject", map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{map[string]any{"SchemaArn": w.applied, "FacetName": "user"}, map[string]any{"SchemaArn": w.applied, "FacetName": "user"}}}, 400, "ValidationException"},
		{"facets of two object types", "CreateObject", map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{map[string]any{"SchemaArn": w.applied, "FacetName": "user"}, map[string]any{"SchemaArn": w.applied, "FacetName": "group"}}}, 400, "ValidationException"},
		{"facet outside the applied schema", "CreateObject", map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{map[string]any{"SchemaArn": w.applied, "FacetName": "nobody"}}}, 400, "FacetValidationException"},
		{"published schema in SchemaFacets", "CreateObject", map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{map[string]any{"SchemaArn": w.published, "FacetName": "user"}}}, 400, "FacetValidationException"},
		{"half a schema facet", "CreateObject", map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{map[string]any{"FacetName": "user"}}}, 400, "ValidationException"},
		{"no facets", "CreateObject", map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{}}, 400, "ValidationException"},
		{"parent without link name", "CreateObject", map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{map[string]any{"SchemaArn": w.applied, "FacetName": "group"}}, "ParentReference": map[string]any{"Selector": "/"}}, 400, "ValidationException"},
		{"link name with a control character", "CreateObject", w.group("c", "/", "a\x01b"), 400, "ValidationException"},
		{"link name with NUL", "CreateObject", w.group("c", "/", "a\x00b"), 400, "ValidationException"},
		{"link name over 64 bytes", "CreateObject", w.group("c", "/", long), 400, "ValidationException"},
		{"link name with a slash", "AttachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/"}, "ChildReference": map[string]any{"Selector": "$" + leaf}, "LinkName": "a/b"}, 400, "ValidationException"},
		{"immutable attribute", "UpdateObjectAttributes", update("badge", "CREATE_OR_UPDATE", map[string]any{"StringValue": "z"}), 400, "FacetValidationException"},
		{"deleting a required attribute", "UpdateObjectAttributes", update("email", "DELETE", nil), 400, "FacetValidationException"},
		{"update without a value", "UpdateObjectAttributes", update("age", "CREATE_OR_UPDATE", nil), 400, "ValidationException"},
		{"update of the wrong type", "UpdateObjectAttributes", update("age", "CREATE_OR_UPDATE", map[string]any{"BooleanValue": true}), 400, "FacetValidationException"},
		{"VARIANT attribute", "CreateFacet", facet(dirAttr("v", "VARIANT", nil)), 400, "ValidationException"},
		{"attribute rule", "CreateFacet", facet(dirAttr("r", "STRING", map[string]any{"Rules": map[string]any{"len": map[string]any{"Type": "STRING_LENGTH"}}})), 400, "ValidationException"},
		{"attribute reference", "CreateFacet", facet(map[string]any{"Name": "ref", "AttributeReference": map[string]any{"TargetFacetName": "user", "TargetAttributeName": "email"}}), 400, "ValidationException"},
		{"attribute without definition", "CreateFacet", facet(map[string]any{"Name": "bare"}), 400, "FacetValidationException"},
		{"default of the wrong type", "CreateFacet", facet(dirAttr("d", "NUMBER", map[string]any{"DefaultValue": map[string]any{"StringValue": "1"}})), 400, "FacetValidationException"},
		{"attribute named twice", "CreateFacet", facet(dirAttr("same", "STRING", nil), dirAttr("same", "NUMBER", nil)), 400, "FacetValidationException"},
		{"facet already exists", "CreateFacet", map[string]any{"SchemaArn": w.dev, "Name": "user", "ObjectType": "NODE"}, 400, "FacetAlreadyExistsException"},
		{"facet in a published schema", "CreateFacet", map[string]any{"SchemaArn": w.published, "Name": "f", "ObjectType": "NODE"}, 400, "ValidationException"},
		{"facet in an applied schema", "UpdateFacet", map[string]any{"SchemaArn": w.applied, "Name": "user", "ObjectType": "NODE"}, 400, "ValidationException"},
		{"deleting an attribute that is not there", "UpdateFacet", map[string]any{"SchemaArn": w.dev, "Name": "user", "AttributeUpdates": []any{map[string]any{"Action": "DELETE", "Attribute": map[string]any{"Name": "nope"}}}}, 400, "InvalidFacetUpdateException"},
		{"facet update of a missing facet", "UpdateFacet", map[string]any{"SchemaArn": w.dev, "Name": "nobody", "ObjectType": "NODE"}, 400, "FacetNotFoundException"},
		{"facet delete in a published schema", "DeleteFacet", map[string]any{"SchemaArn": w.published, "Name": "user"}, 400, "ValidationException"},
		{"missing facet", "GetFacet", map[string]any{"SchemaArn": w.dev, "Name": "nobody"}, 400, "FacetNotFoundException"},
		{"minor version", "PublishSchema", map[string]any{"DevelopmentSchemaArn": w.dev, "Version": "2", "MinorVersion": "0"}, 400, "ValidationException"},
		{"published twice", "PublishSchema", map[string]any{"DevelopmentSchemaArn": w.dev, "Version": "1"}, 400, "SchemaAlreadyPublishedException"},
		{"publishing a published schema", "PublishSchema", map[string]any{"DevelopmentSchemaArn": w.published, "Version": "2"}, 400, "ValidationException"},
		{"deleting an applied schema", "DeleteSchema", map[string]any{"SchemaArn": w.applied}, 400, "ValidationException"},
		{"directory from a development schema", "CreateDirectory", map[string]any{"SchemaArn": w.dev, "Name": "d2"}, 400, "ValidationException"},
		{"directory name taken", "CreateDirectory", map[string]any{"SchemaArn": w.published, "Name": "org-dir"}, 400, "DirectoryAlreadyExistsException"},
		{"directory from a missing published schema", "CreateDirectory", map[string]any{"SchemaArn": w.published + "x", "Name": "d3"}, 404, "ResourceNotFoundException"},
		{"malformed ARN", "GetDirectory", map[string]any{"DirectoryArn": "arn:aws:clouddirectory:us-east-1:000000000000:nothing"}, 400, "InvalidArnException"},
		{"schema ARN as a directory", "GetDirectory", map[string]any{"DirectoryArn": w.dev}, 400, "InvalidArnException"},
		{"tag on a schema", "TagResource", map[string]any{"ResourceArn": w.dev, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, 400, "InvalidTaggingRequestException"},
		{"tag without key", "TagResource", map[string]any{"ResourceArn": w.dir, "Tags": []any{map[string]any{"Value": "v"}}}, 400, "InvalidTaggingRequestException"},
		{"tag with NUL", "TagResource", map[string]any{"ResourceArn": w.dir, "Tags": []any{map[string]any{"Key": "k\x00", "Value": "v"}}}, 400, "InvalidTaggingRequestException"},
		{"tag list token", "ListTagsForResource", map[string]any{"ResourceArn": w.dir, "NextToken": "x"}, 400, "InvalidTaggingRequestException"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := c.dump()
			r := c.call(tc.op, tc.input)
			if r.status != tc.status || r.code() != tc.code {
				t.Fatalf("want %d %s, got %d %s: %s", tc.status, tc.code, r.status, r.code(), r.raw)
			}
			if c.dump() != before {
				t.Fatal("a refused request changed state")
			}
		})
	}
	// Accepted forms of the rules above.
	c.ok("CreateObject", value(map[string]any{"NumberValue": "-1.5e10"}))
	c.ok("CreateObject", w.group("c", "/", strings.Repeat("é", 32)))
	c.ok("UpdateObjectAttributes", update("age", "DELETE", nil))
	c.ok("CreateFacet", facet(dirAttr("d", "NUMBER", map[string]any{"DefaultValue": map[string]any{"NumberValue": "1"}})))
}

func TestCloudDirectoryAuthorizesTheDocumentedActionsBeforeAnyDisclosure(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	leaf := str(c.ok("CreateObject", w.user("x@example.com", "/", "x"))["ObjectIdentifier"])
	const p = "clouddirectory:"
	missing := strings.Replace(w.dir, "directory/", "directory/missing", 1)
	for name, tc := range map[string]struct {
		op     string
		input  map[string]any
		checks []string
	}{
		"create facet":          {"CreateFacet", map[string]any{"SchemaArn": w.dev, "Name": "n", "ObjectType": "NODE"}, []string{p + "CreateFacet " + w.dev}},
		"update facet":          {"UpdateFacet", map[string]any{"SchemaArn": w.dev, "Name": "user", "ObjectType": "LEAF_NODE"}, []string{p + "UpdateFacet " + w.dev}},
		"delete facet":          {"DeleteFacet", map[string]any{"SchemaArn": w.dev, "Name": "group"}, []string{p + "DeleteFacet " + w.dev}},
		"get facet":             {"GetFacet", map[string]any{"SchemaArn": w.applied, "Name": "user"}, []string{p + "GetFacet " + w.applied}},
		"list facets":           {"ListFacetNames", map[string]any{"SchemaArn": w.published}, []string{p + "ListFacetNames " + w.published}},
		"list facet attributes": {"ListFacetAttributes", map[string]any{"SchemaArn": w.dev, "Name": "user"}, []string{p + "ListFacetAttributes " + w.dev}},
		"publish":               {"PublishSchema", map[string]any{"DevelopmentSchemaArn": w.dev, "Version": "2"}, []string{p + "PublishSchema " + w.dev}},
		"list published":        {"ListPublishedSchemaArns", map[string]any{}, []string{p + "ListPublishedSchemaArns *"}},
		"delete schema":         {"DeleteSchema", map[string]any{"SchemaArn": w.published}, []string{p + "DeleteSchema " + w.published}},
		"create directory":      {"CreateDirectory", map[string]any{"SchemaArn": w.published, "Name": "two"}, []string{p + "CreateDirectory " + w.published}},
		"get directory":         {"GetDirectory", map[string]any{"DirectoryArn": w.dir}, []string{p + "GetDirectory " + w.dir}},
		"missing directory":     {"GetDirectory", map[string]any{"DirectoryArn": missing}, []string{p + "GetDirectory " + missing}},
		"list directories":      {"ListDirectories", map[string]any{}, []string{p + "ListDirectories *"}},
		"disable":               {"DisableDirectory", map[string]any{"DirectoryArn": w.dir}, []string{p + "DisableDirectory " + w.dir}},
		"enable":                {"EnableDirectory", map[string]any{"DirectoryArn": w.dir}, []string{p + "EnableDirectory " + w.dir}},
		"delete directory":      {"DeleteDirectory", map[string]any{"DirectoryArn": w.dir}, []string{p + "DeleteDirectory " + w.dir}},
		"applied schemas":       {"ListAppliedSchemaArns", map[string]any{"DirectoryArn": w.dir}, []string{p + "ListAppliedSchemaArns " + w.dir}},
		"create object":         {"CreateObject", w.group("g", "", ""), []string{p + "CreateObject " + w.dir}},
		"create attached":       {"CreateObject", w.group("g", "/", "g"), []string{p + "CreateObject " + w.dir, p + "AttachObject " + w.dir}},
		"attach":                {"AttachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/"}, "ChildReference": map[string]any{"Selector": "$" + leaf}, "LinkName": "y"}, []string{p + "AttachObject " + w.dir}},
		"detach":                {"DetachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/"}, "LinkName": "x"}, []string{p + "DetachObject " + w.dir}},
		"delete object":         {"DeleteObject", w.ref("ObjectReference", "/x", nil), []string{p + "DeleteObject " + w.dir}},
		"object information":    {"GetObjectInformation", w.ref("ObjectReference", "/x", nil), []string{p + "GetObjectInformation " + w.dir}},
		"object attributes":     {"GetObjectAttributes", w.ref("ObjectReference", "/x", map[string]any{"SchemaFacet": map[string]any{"SchemaArn": w.applied, "FacetName": "user"}, "AttributeNames": []any{"email"}}), []string{p + "GetObjectAttributes " + w.dir}},
		"list attributes":       {"ListObjectAttributes", w.ref("ObjectReference", "/x", nil), []string{p + "ListObjectAttributes " + w.dir}},
		"update attributes":     {"UpdateObjectAttributes", w.ref("ObjectReference", "/x", map[string]any{"AttributeUpdates": []any{}}), []string{p + "UpdateObjectAttributes " + w.dir}},
		"children":              {"ListObjectChildren", w.ref("ObjectReference", "/", nil), []string{p + "ListObjectChildren " + w.dir}},
		"parents":               {"ListObjectParents", w.ref("ObjectReference", "/x", nil), []string{p + "ListObjectParents " + w.dir}},
		"paths":                 {"ListObjectParentPaths", w.ref("ObjectReference", "/x", nil), []string{p + "ListObjectParentPaths " + w.dir}},
		"tag":                   {"TagResource", map[string]any{"ResourceArn": w.dir, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, []string{p + "TagResource " + w.dir}},
		"untag":                 {"UntagResource", map[string]any{"ResourceArn": w.dir, "TagKeys": []any{"k"}}, []string{p + "UntagResource " + w.dir}},
		"list tags":             {"ListTagsForResource", map[string]any{"ResourceArn": w.dir}, []string{p + "ListTagsForResource " + w.dir}},
	} {
		t.Run(name, func(t *testing.T) {
			var calls []string
			recorded := dirPolicy(nil, false, &calls)
			// A function of a test: the harness then sends each request once.
			c.restart(func(ctx context.Context, principal, action, resource string) (string, error) {
				return recorded(ctx, principal, action, resource)
			})
			before := c.dump()
			r := c.call(tc.op, tc.input)
			if fmt.Sprint(calls) != fmt.Sprint(tc.checks) {
				t.Fatalf("checked %v\nwant    %v (%d %s)", calls, tc.checks, r.status, r.raw)
			}
			// Deny each check in turn, implicitly and explicitly: the answer
			// is AccessDeniedException (HTTP 403) and nothing changes,
			// whether or not the directory exists.
			for _, check := range tc.checks {
				for _, explicit := range []bool{false, true} {
					after := c.dump()
					c.restart(dirPolicy(map[string]bool{check: true}, explicit, nil))
					r := c.call(tc.op, tc.input)
					if r.status != 403 || r.code() != "AccessDeniedException" || c.dump() != after {
						t.Fatalf("denied %s (explicit %v): %d %s", check, explicit, r.status, r.raw)
					}
				}
			}
			_ = before
		})
	}
	c.restart(dirPolicy(nil, false, nil))
}

func TestCloudDirectoryPagesFollowTheirTokens(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	for i := 0; i < 33; i++ {
		c.ok("CreateObject", w.user(fmt.Sprintf("u%02d@example.com", i), "/", fmt.Sprintf("u%02d", i)))
	}
	// A page holds at most 30 elements, also for a larger MaxResults.
	first := c.ok("ListObjectChildren", w.ref("ObjectReference", "/", map[string]any{"MaxResults": 100}))
	if len(first["Children"].(map[string]any)) != 30 || first["NextToken"] == nil {
		t.Fatalf("first page %d %v", len(first["Children"].(map[string]any)), first["NextToken"])
	}
	rest := c.ok("ListObjectChildren", w.ref("ObjectReference", "/", map[string]any{"NextToken": first["NextToken"]}))
	if len(rest["Children"].(map[string]any)) != 3 || rest["NextToken"] != nil {
		t.Fatalf("second page %v", rest)
	}
	// MaxResults 1, Next twice, sees every child once in link order.
	seen := []string{}
	token := any(nil)
	for {
		in := w.ref("ObjectReference", "/", map[string]any{"MaxResults": 1})
		if token != nil {
			in["NextToken"] = token
		}
		page := c.ok("ListObjectChildren", in)
		seen = append(seen, dirKeys(page["Children"])...)
		if token = page["NextToken"]; token == nil {
			break
		}
	}
	if len(seen) != 33 || seen[0] != "u00" || seen[32] != "u32" {
		t.Fatalf("paged children %v", seen)
	}
	// A token of another operation, scope or Region is refused.
	expect(t, c.call("ListObjectChildren", w.ref("ObjectReference", "/", map[string]any{"NextToken": "nonsense"})), 400, "InvalidNextTokenException")
	expect(t, c.call("ListObjectParents", w.ref("ObjectReference", "/u00", map[string]any{"NextToken": first["NextToken"]})), 400, "InvalidNextTokenException")
	expect(t, c.call("ListDirectories", map[string]any{"NextToken": first["NextToken"]}), 400, "InvalidNextTokenException")

	// Directories, published schemas, facet names, attributes and paths page too.
	for i := 0; i < 31; i++ {
		c.ok("CreateDirectory", map[string]any{"SchemaArn": w.published, "Name": fmt.Sprint("d", i)})
	}
	dirs := c.ok("ListDirectories", map[string]any{})
	if len(dirs["Directories"].([]any)) != 30 || dirs["NextToken"] == nil {
		t.Fatalf("directory page %v", dirs["NextToken"])
	}
	if more := c.ok("ListDirectories", map[string]any{"NextToken": dirs["NextToken"]}); len(more["Directories"].([]any)) != 2 || more["NextToken"] != nil {
		t.Fatalf("second directory page %v", more)
	}
	expect(t, c.call("ListDirectories", map[string]any{"NextToken": dirs["NextToken"], "state": "DISABLED"}), 400, "InvalidNextTokenException")
	c.ok("PublishSchema", map[string]any{"DevelopmentSchemaArn": w.dev, "Version": "2"})
	pub := c.ok("ListPublishedSchemaArns", map[string]any{"MaxResults": 1})
	if len(pub["SchemaArns"].([]any)) != 1 || pub["NextToken"] == nil {
		t.Fatalf("published page %v", pub)
	}
	if more := c.ok("ListPublishedSchemaArns", map[string]any{"MaxResults": 1, "NextToken": pub["NextToken"]}); fmt.Sprint(more["SchemaArns"]) != "["+strings.Replace(w.published, "/1", "/2", 1)+"]" || more["NextToken"] != nil {
		t.Fatalf("published second page %v", more)
	}
	names := c.ok("ListFacetNames", map[string]any{"SchemaArn": w.applied, "MaxResults": 1})
	if fmt.Sprint(names["FacetNames"]) != "[group]" || names["NextToken"] == nil {
		t.Fatalf("facet names %v", names)
	}
	if more := c.ok("ListFacetNames", map[string]any{"SchemaArn": w.applied, "MaxResults": 1, "NextToken": names["NextToken"]}); fmt.Sprint(more["FacetNames"]) != "[user]" || more["NextToken"] != nil {
		t.Fatalf("facet names page 2 %v", more)
	}
	attrs := c.ok("ListFacetAttributes", map[string]any{"SchemaArn": w.dev, "Name": "user", "MaxResults": 4})
	if len(attrs["Attributes"].([]any)) != 4 || attrs["NextToken"] == nil {
		t.Fatalf("facet attributes %v", attrs)
	}
	if more := c.ok("ListFacetAttributes", map[string]any{"SchemaArn": w.dev, "Name": "user", "NextToken": attrs["NextToken"]}); len(more["Attributes"].([]any)) != 2 || more["NextToken"] != nil {
		t.Fatalf("facet attributes page 2 %v", more)
	}
	objAttrs := c.ok("ListObjectAttributes", w.ref("ObjectReference", "/u00", map[string]any{"MaxResults": 1}))
	if len(objAttrs["Attributes"].([]any)) != 1 || objAttrs["NextToken"] == nil {
		t.Fatalf("object attributes %v", objAttrs)
	}
	if more := c.ok("ListObjectAttributes", w.ref("ObjectReference", "/u00", map[string]any{"NextToken": objAttrs["NextToken"]})); len(more["Attributes"].([]any)) != 1 || more["NextToken"] != nil {
		t.Fatalf("object attributes page 2 %v", more)
	}
	// A leaf with three parents pages its parents and its paths.
	g := str(c.ok("CreateObject", w.group("g", "/", "g"))["ObjectIdentifier"])
	for _, link := range []string{"again", "third"} {
		c.ok("AttachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/g"}, "ChildReference": map[string]any{"Selector": "/u00"}, "LinkName": link})
	}
	parents := c.ok("ListObjectParents", w.ref("ObjectReference", "/u00", map[string]any{"MaxResults": 1}))
	if fmt.Sprint(parents["Parents"]) != fmt.Sprint(map[string]any{w.root: "u00"}) || parents["NextToken"] == nil {
		t.Fatalf("parents %v", parents)
	}
	if more := c.ok("ListObjectParents", w.ref("ObjectReference", "/u00", map[string]any{"MaxResults": 1, "NextToken": parents["NextToken"]})); fmt.Sprint(more["Parents"]) != fmt.Sprint(map[string]any{g: "again"}) || more["NextToken"] != nil {
		t.Fatalf("parents page 2 %v", more)
	}
	paths := c.ok("ListObjectParentPaths", w.ref("ObjectReference", "/u00", map[string]any{"MaxResults": 2}))
	if len(paths["PathToObjectIdentifiersList"].([]any)) != 2 || paths["NextToken"] == nil {
		t.Fatalf("paths %v", paths)
	}
	if more := c.ok("ListObjectParentPaths", w.ref("ObjectReference", "/u00", map[string]any{"NextToken": paths["NextToken"]})); fmt.Sprint(more["PathToObjectIdentifiersList"]) != fmt.Sprint([]any{map[string]any{"ObjectIdentifiers": []any{w.root, g, str(c.ok("GetObjectInformation", w.ref("ObjectReference", "/u00", nil))["ObjectIdentifier"])}, "Path": "/g/third"}}) || more["NextToken"] != nil {
		t.Fatalf("paths page 2 %v", more)
	}
}

func TestCloudDirectoryRegionsAndDirectoriesAreIsolated(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	other := c.ok("CreateDirectory", map[string]any{"SchemaArn": w.published, "Name": "other"})
	otherDir := str(other["DirectoryArn"])
	inOther := str(c.ok("CreateObject", map[string]any{"DirectoryArn": otherDir, "SchemaFacets": []any{map[string]any{"SchemaArn": other["AppliedSchemaArn"], "FacetName": "group"}},
		"ObjectAttributeList": []any{map[string]any{"Key": map[string]any{"SchemaArn": other["AppliedSchemaArn"], "FacetName": "group", "Name": "name"}, "Value": map[string]any{"StringValue": "o"}}}})["ObjectIdentifier"])
	// An object of another directory is never found, and another directory's
	// applied schema is not this directory's.
	c.refused("GetObjectInformation", w.ref("ObjectReference", "$"+inOther, nil), 404, "ResourceNotFoundException")
	c.refused("AttachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/"}, "ChildReference": map[string]any{"Selector": "$" + inOther}, "LinkName": "o"}, 404, "ResourceNotFoundException")
	c.refused("CreateObject", map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{map[string]any{"SchemaArn": other["AppliedSchemaArn"], "FacetName": "group"}}}, 400, "FacetValidationException")
	// Another Region sees none of it, and an ARN of another Region or
	// account is not found here.
	tokyo := func(op string, input map[string]any) reply { return c.in("ap-northeast-1", op, input) }
	for _, r := range []reply{
		tokyo("EnableDirectory", map[string]any{"DirectoryArn": w.dir}),
		tokyo("ListObjectChildren", w.ref("ObjectReference", "/", nil)),
		tokyo("GetFacet", map[string]any{"SchemaArn": w.dev, "Name": "user"}),
		tokyo("TagResource", map[string]any{"ResourceArn": w.dir, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}),
		c.call("ListAppliedSchemaArns", map[string]any{"DirectoryArn": strings.Replace(w.dir, "000000000000", "111111111111", 1)}),
		c.call("ListTagsForResource", map[string]any{"ResourceArn": strings.Replace(w.dir, "us-east-1", "eu-west-1", 1)}),
	} {
		expect(t, r, 404, "ResourceNotFoundException")
	}
	// GetDirectory models no not-found error, so it answers ValidationException.
	expect(t, tokyo("GetDirectory", map[string]any{"DirectoryArn": w.dir}), 400, "ValidationException")
	expect(t, c.call("GetDirectory", map[string]any{"DirectoryArn": strings.Replace(w.dir, "000000000000", "111111111111", 1)}), 400, "ValidationException")
	if got := tokyo("ListDirectories", map[string]any{}); len(got.body["Directories"].([]any)) != 0 {
		t.Fatalf("Tokyo lists %v", got.body)
	}
	if got := tokyo("ListPublishedSchemaArns", map[string]any{}); len(got.body["SchemaArns"].([]any)) != 0 {
		t.Fatalf("Tokyo published %v", got.body)
	}
	// The same names are free in another Region.
	tdev := str(tokyo("CreateSchema", map[string]any{"Name": "org"}).body["SchemaArn"])
	if !strings.Contains(tdev, ":ap-northeast-1:") {
		t.Fatalf("Tokyo schema %s", tdev)
	}
}

// Rows written by the previous release (generic development schemas and
// facets without attributes, any FacetStyle and ObjectType) still load.
func TestCloudDirectoryReadsRowsOfThePreviousRelease(t *testing.T) {
	c := newDirTest(t)
	const dev = "arn:aws:clouddirectory:us-east-1:000000000000:schema/development/legacy"
	for _, stmt := range []string{
		`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES
 ('clouddirectory','us-east-1','schema','','legacy','legacy','` + dev + `','{"Name":"legacy","SchemaArn":"` + dev + `"}','{}',1,1)`,
		`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES
 ('clouddirectory','us-east-1','facet','legacy','person','person','` + dev + `/facet/person','{"FacetStyle":"DYNAMIC","Name":"person","ObjectType":"NODE"}','{}',2,1)`,
		`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES
 ('clouddirectory','us-east-1','facet','legacy','policy','policy','` + dev + `/facet/policy','{"Name":"policy","ObjectType":"POLICY"}','{}',3,2)`,
		`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES
 ('clouddirectory','us-east-1','facet','legacy','plain','plain','` + dev + `/facet/plain','{"Name":"plain","ObjectType":"LEAF_NODE"}','{}',4,1)`,
	} {
		if _, err := c.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	c.restart(nil)
	if got := c.ok("ListDevelopmentSchemaArns", map[string]any{})["SchemaArns"]; fmt.Sprint(got) != "["+dev+"]" {
		t.Fatalf("legacy schemas %v", got)
	}
	if got := c.ok("GetFacet", map[string]any{"SchemaArn": dev, "Name": "person"})["Facet"]; fmt.Sprint(got) != "map[FacetStyle:DYNAMIC Name:person ObjectType:NODE]" {
		t.Fatalf("legacy facet %v", got)
	}
	if got := c.ok("ListFacetAttributes", map[string]any{"SchemaArn": dev, "Name": "person"})["Attributes"].([]any); len(got) != 0 {
		t.Fatalf("legacy attributes %v", got)
	}
	c.ok("UpdateFacet", map[string]any{"SchemaArn": dev, "Name": "plain", "AttributeUpdates": []any{map[string]any{"Action": "CREATE_OR_UPDATE", "Attribute": dirAttr("title", "STRING", nil)}}})
	published := str(c.ok("PublishSchema", map[string]any{"DevelopmentSchemaArn": dev, "Version": "1"})["PublishedSchemaArn"])
	created := c.ok("CreateDirectory", map[string]any{"SchemaArn": published, "Name": "legacy"})
	dir, applied := created["DirectoryArn"], created["AppliedSchemaArn"]
	object := func(facet string) map[string]any {
		return map[string]any{"DirectoryArn": dir, "SchemaFacets": []any{map[string]any{"SchemaArn": applied, "FacetName": facet}}}
	}
	// A DYNAMIC facet and a POLICY facet stay stored but make no object.
	expect(t, c.call("CreateObject", object("person")), 400, "ValidationException")
	expect(t, c.call("CreateObject", object("policy")), 400, "ValidationException")
	in := object("plain")
	in["ObjectAttributeList"] = []any{map[string]any{"Key": map[string]any{"SchemaArn": applied, "FacetName": "plain", "Name": "title"}, "Value": map[string]any{"StringValue": "t"}}}
	c.ok("CreateObject", in)
	c.ok("DeleteFacet", map[string]any{"SchemaArn": dev, "Name": "policy"})
	c.ok("DeleteSchema", map[string]any{"SchemaArn": dev})
}

func TestCloudDirectoryDocumentedAndSimulatorLimits(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	// Facets per schema: 30.
	for i := 2; i < cdFacetsPerSchema; i++ {
		c.ok("CreateFacet", map[string]any{"SchemaArn": w.dev, "Name": fmt.Sprint("f", i), "ObjectType": "LEAF_NODE"})
	}
	c.refused("CreateFacet", map[string]any{"SchemaArn": w.dev, "Name": "one-too-many", "ObjectType": "NODE"}, 400, "LimitExceededException")
	// Per facet: 1000 attributes, 30 required, 10 defaults.
	attrs := func(n int, more map[string]any) []any {
		out := []any{}
		for i := 0; i < n; i++ {
			out = append(out, dirAttr(fmt.Sprint("a", i), "STRING", more))
		}
		return out
	}
	other := str(c.ok("CreateSchema", map[string]any{"Name": "limits"})["SchemaArn"])
	c.refused("CreateFacet", map[string]any{"SchemaArn": other, "Name": "f", "ObjectType": "NODE", "Attributes": attrs(31, map[string]any{"RequiredBehavior": "REQUIRED_ALWAYS"})}, 400, "LimitExceededException")
	c.refused("CreateFacet", map[string]any{"SchemaArn": other, "Name": "f", "ObjectType": "NODE", "Attributes": attrs(11, map[string]any{"DefaultValue": map[string]any{"StringValue": "d"}})}, 400, "LimitExceededException")
	// The engine's request-size bound keeps one request well below 1000
	// attributes, so the facet grows in batches.
	c.ok("CreateFacet", map[string]any{"SchemaArn": other, "Name": "f", "ObjectType": "LEAF_NODE"})
	batch := func(from, n int) map[string]any {
		updates := []any{}
		for i := from; i < from+n; i++ {
			updates = append(updates, map[string]any{"Action": "CREATE_OR_UPDATE", "Attribute": map[string]any{"Name": fmt.Sprint("a", i), "AttributeDefinition": map[string]any{"Type": "STRING"}}})
		}
		return map[string]any{"SchemaArn": other, "Name": "f", "AttributeUpdates": updates}
	}
	for from := 0; from < cdAttributesPerFacet; from += 200 {
		c.ok("UpdateFacet", batch(from, 200))
	}
	c.refused("UpdateFacet", batch(cdAttributesPerFacet, 1), 400, "LimitExceededException")
	c.ok("CreateFacet", map[string]any{"SchemaArn": other, "Name": "r", "ObjectType": "LEAF_NODE", "Attributes": attrs(30, map[string]any{"RequiredBehavior": "REQUIRED_ALWAYS"})})
	c.ok("CreateFacet", map[string]any{"SchemaArn": other, "Name": "d", "ObjectType": "LEAF_NODE", "Attributes": attrs(10, map[string]any{"DefaultValue": map[string]any{"StringValue": "d"}})})
	c.refused("UpdateFacet", map[string]any{"SchemaArn": other, "Name": "d", "AttributeUpdates": []any{map[string]any{"Action": "CREATE_OR_UPDATE", "Attribute": dirAttr("extra", "STRING", map[string]any{"DefaultValue": map[string]any{"StringValue": "d"}})}}}, 400, "LimitExceededException")
	// Facets per object: 5.
	for i := 0; i < 6; i++ {
		c.ok("CreateFacet", map[string]any{"SchemaArn": other, "Name": fmt.Sprint("leaf", i), "ObjectType": "LEAF_NODE"})
	}
	published := str(c.ok("PublishSchema", map[string]any{"DevelopmentSchemaArn": other, "Version": "1"})["PublishedSchemaArn"])
	made := c.ok("CreateDirectory", map[string]any{"SchemaArn": published, "Name": "limits"})
	six := []any{}
	for i := 0; i < 6; i++ {
		six = append(six, map[string]any{"SchemaArn": made["AppliedSchemaArn"], "FacetName": fmt.Sprint("leaf", i)})
	}
	c.refused("CreateObject", map[string]any{"DirectoryArn": made["DirectoryArn"], "SchemaFacets": six}, 400, "LimitExceededException")
	c.ok("CreateObject", map[string]any{"DirectoryArn": made["DirectoryArn"], "SchemaFacets": six[:5]})
	// Published schemas: 20 per Region.
	for i := 2; i <= cdPublishedSchemas-1; i++ {
		c.ok("PublishSchema", map[string]any{"DevelopmentSchemaArn": w.dev, "Version": fmt.Sprint(i)})
	}
	c.refused("PublishSchema", map[string]any{"DevelopmentSchemaArn": w.dev, "Version": "99"}, 400, "LimitExceededException")
	// Tags: 50 per directory.
	tags := []any{}
	for i := 0; i <= cdTagsPerDirectory; i++ {
		tags = append(tags, map[string]any{"Key": fmt.Sprint("k", i), "Value": "v"})
	}
	c.refused("TagResource", map[string]any{"ResourceArn": w.dir, "Tags": tags}, 400, "LimitExceededException")
	c.ok("TagResource", map[string]any{"ResourceArn": w.dir, "Tags": tags[:cdTagsPerDirectory]})
	// Simulator bounds: objects per directory and attribute bytes per Region.
	objects, budget := cdObjectsPerDirectory, cdAttributeBytesRegion
	t.Cleanup(func() { cdObjectsPerDirectory, cdAttributeBytesRegion = objects, budget })
	cdObjectsPerDirectory = 2 // the root and one object
	c.ok("CreateObject", w.group("one", "", ""))
	c.refused("CreateObject", w.group("two", "", ""), 400, "LimitExceededException")
	cdObjectsPerDirectory = objects
	var used int64
	_ = c.db.QueryRow("SELECT sum(length(value)) FROM aws_cd_attributes").Scan(&used)
	cdAttributeBytesRegion = used + 20
	c.refused("CreateObject", w.group(strings.Repeat("n", 40), "", ""), 400, "LimitExceededException")
	c.ok("CreateObject", w.group("n", "", ""))
}

func TestCloudDirectoryDirectoriesAreBoundedAndDeletedOnesExpire(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	for i := 1; i < cdDirectories; i++ {
		c.ok("CreateDirectory", map[string]any{"SchemaArn": w.published, "Name": fmt.Sprint("d", i)})
	}
	c.refused("CreateDirectory", map[string]any{"SchemaArn": w.published, "Name": "one-too-many"}, 400, "LimitExceededException")
	// A deleted directory no longer counts; the most recent deleted ones are kept.
	kept := cdDeletedDirectoriesKept
	t.Cleanup(func() { cdDeletedDirectoriesKept = kept })
	cdDeletedDirectoriesKept = 2
	var deleted []string
	for i := 1; i <= 3; i++ {
		arn := str(c.ok("ListDirectories", map[string]any{"state": "ENABLED", "MaxResults": 1})["Directories"].([]any)[0].(map[string]any)["DirectoryArn"])
		c.ok("DisableDirectory", map[string]any{"DirectoryArn": arn})
		c.tick()
		c.ok("DeleteDirectory", map[string]any{"DirectoryArn": arn})
		deleted = append(deleted, arn)
	}
	got := c.ok("ListDirectories", map[string]any{"state": "DELETED"})["Directories"].([]any)
	if len(got) != 2 || got[0].(map[string]any)["DirectoryArn"] != deleted[1] || got[1].(map[string]any)["DirectoryArn"] != deleted[2] {
		t.Fatalf("kept deleted directories %v", got)
	}
	expect(t, c.call("EnableDirectory", map[string]any{"DirectoryArn": deleted[0]}), 404, "ResourceNotFoundException")
	c.ok("CreateDirectory", map[string]any{"SchemaArn": w.published, "Name": "after-delete"})
}

func (c *dirTest) tick() { c.now = c.now.Add(1500 * 1e6) }

func TestCloudDirectoryUnboundOperationsAnswer501(t *testing.T) {
	c := newDirTest(t)
	const cd = "/amazonclouddirectory/2017-01-11"
	for _, route := range [][2]string{
		{"PUT", "/policy/attach"}, {"POST", "/batchread"}, {"PUT", "/batchwrite"}, {"PUT", "/index"}, {"PUT", "/schema/apply"},
		{"POST", "/schema/json"}, {"PUT", "/schema/json"}, {"PUT", "/object/facets"}, {"PUT", "/object/facets/delete"},
		{"PUT", "/typedlink/facet/create"}, {"PUT", "/typedlink/attach"}, {"POST", "/schema/managed"}, {"PUT", "/schema/upgradeapplied"},
		{"PUT", "/schema/upgradepublished"}, {"POST", "/schema/getappliedschema"}, {"PUT", "/schema/update"}, {"POST", "/policy/lookup"}, {"POST", "/index/targets"},
	} {
		expect(t, c.rest(cdModel, route[0], cd+route[1], map[string]any{}), 501, "UnknownOperationException")
	}
}

// Each list filter narrows its result, and a facet changed between pages
// refuses the old token instead of skipping attributes.
func TestCloudDirectoryFiltersAndStaleFacetTokens(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	c.ok("CreateObject", w.user("x@example.com", "/", "x"))
	if got := c.ok("ListObjectAttributes", w.ref("ObjectReference", "/x", map[string]any{"FacetFilter": map[string]any{"SchemaArn": w.applied, "FacetName": "group"}}))["Attributes"].([]any); len(got) != 0 {
		t.Fatalf("group filter on a user %v", got)
	}
	expect(t, c.call("ListObjectAttributes", w.ref("ObjectReference", "/x", map[string]any{"FacetFilter": map[string]any{"SchemaArn": w.published, "FacetName": "user"}})), 400, "FacetValidationException")
	expect(t, c.call("ListObjectAttributes", w.ref("ObjectReference", "/x", map[string]any{"FacetFilter": map[string]any{"FacetName": "user"}})), 400, "ValidationException")
	second := str(c.ok("PublishSchema", map[string]any{"DevelopmentSchemaArn": w.dev, "Version": "2"})["PublishedSchemaArn"])
	if got := c.ok("ListAppliedSchemaArns", map[string]any{"DirectoryArn": w.dir, "SchemaArn": second})["SchemaArns"].([]any); len(got) != 0 {
		t.Fatalf("applied filtered by another published schema %v", got)
	}
	if got := c.ok("ListPublishedSchemaArns", map[string]any{"SchemaArn": second})["SchemaArns"]; fmt.Sprint(got) != "["+second+"]" {
		t.Fatalf("published filter %v", got)
	}
	expect(t, c.call("ListPublishedSchemaArns", map[string]any{"SchemaArn": second + "0"}), 404, "ResourceNotFoundException")
	c.ok("DisableDirectory", map[string]any{"DirectoryArn": w.dir})
	if got := c.ok("ListDirectories", map[string]any{"state": "DISABLED"})["Directories"].([]any); len(got) != 1 {
		t.Fatalf("disabled filter %v", got)
	}
	if got := c.ok("ListDirectories", map[string]any{"state": "ENABLED"})["Directories"].([]any); len(got) != 0 {
		t.Fatalf("enabled filter %v", got)
	}
	page := c.ok("ListFacetAttributes", map[string]any{"SchemaArn": w.dev, "Name": "user", "MaxResults": 2})
	c.ok("UpdateFacet", map[string]any{"SchemaArn": w.dev, "Name": "user", "AttributeUpdates": []any{map[string]any{"Action": "DELETE", "Attribute": map[string]any{"Name": "email"}}}})
	expect(t, c.call("ListFacetAttributes", map[string]any{"SchemaArn": w.dev, "Name": "user", "NextToken": page["NextToken"]}), 400, "InvalidNextTokenException")
}

// Members the model leaves optional, and lookups of things that are not there.
func TestCloudDirectoryOptionalMembersAndMissingTargets(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	user := str(c.ok("CreateObject", w.user("x@example.com", "/", "x"))["ObjectIdentifier"])
	loose := str(c.ok("CreateObject", w.group("loose", "", ""))["ObjectIdentifier"])
	upd := func(updates ...any) map[string]any {
		return map[string]any{"SchemaArn": w.dev, "Name": "user", "AttributeUpdates": updates}
	}
	objUpd := func(updates ...any) map[string]any {
		return w.ref("ObjectReference", "$"+user, map[string]any{"AttributeUpdates": updates})
	}
	set := map[string]any{"ObjectAttributeActionType": "CREATE_OR_UPDATE", "ObjectAttributeUpdateValue": map[string]any{"NumberValue": "1"}}
	for _, tc := range []struct {
		name, op string
		input    map[string]any
		status   int
		code     string
	}{
		{"not an ARN", "GetDirectory", map[string]any{"DirectoryArn": "directory"}, 400, "InvalidArnException"},
		{"ARN with an empty part", "ListTagsForResource", map[string]any{"ResourceArn": "arn:aws:clouddirectory:us-east-1:000000000000:directory/"}, 400, "InvalidArnException"},
		{"tag a missing directory", "TagResource", map[string]any{"ResourceArn": w.dir + "x", "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, 404, "ResourceNotFoundException"},
		{"published filter that is not published", "ListPublishedSchemaArns", map[string]any{"SchemaArn": w.dev}, 400, "InvalidArnException"},
		{"applied filter that is no schema", "ListAppliedSchemaArns", map[string]any{"DirectoryArn": w.dir, "SchemaArn": w.dir}, 400, "InvalidArnException"},
		{"applied list token", "ListAppliedSchemaArns", map[string]any{"DirectoryArn": w.dir, "NextToken": "x"}, 400, "InvalidNextTokenException"},
		{"facet of a missing published schema", "GetFacet", map[string]any{"SchemaArn": w.published + "0", "Name": "user"}, 404, "ResourceNotFoundException"},
		{"facet of a missing development schema", "ListFacetNames", map[string]any{"SchemaArn": w.dev + "0"}, 404, "ResourceNotFoundException"},
		{"facet update without action", "UpdateFacet", upd(map[string]any{"Attribute": map[string]any{"Name": "age"}}), 400, "ValidationException"},
		{"facet update without attribute", "UpdateFacet", upd(map[string]any{"Action": "DELETE"}), 400, "ValidationException"},
		{"facet attribute updated twice", "UpdateFacet", upd(map[string]any{"Action": "DELETE", "Attribute": map[string]any{"Name": "age"}}, map[string]any{"Action": "DELETE", "Attribute": map[string]any{"Name": "age"}}), 400, "FacetValidationException"},
		{"facet update with a bad attribute", "UpdateFacet", upd(map[string]any{"Action": "CREATE_OR_UPDATE", "Attribute": dirAttr("v", "VARIANT", nil)}), 400, "ValidationException"},
		{"missing selector", "GetObjectInformation", map[string]any{"DirectoryArn": w.dir, "ObjectReference": map[string]any{}}, 400, "ValidationException"},
		{"half a schema facet to read", "GetObjectAttributes", w.ref("ObjectReference", "/x", map[string]any{"SchemaFacet": map[string]any{"FacetName": "user"}, "AttributeNames": []any{"email"}}), 400, "ValidationException"},
		{"attribute of another facet", "GetObjectAttributes", w.ref("ObjectReference", "/x", map[string]any{"SchemaFacet": map[string]any{"SchemaArn": w.applied, "FacetName": "group"}, "AttributeNames": []any{"name"}}), 400, "FacetValidationException"},
		{"attribute of another schema", "GetObjectAttributes", w.ref("ObjectReference", "/x", map[string]any{"SchemaFacet": map[string]any{"SchemaArn": w.published, "FacetName": "user"}, "AttributeNames": []any{"email"}}), 400, "FacetValidationException"},
		{"update without key", "UpdateObjectAttributes", objUpd(map[string]any{"ObjectAttributeAction": set}), 400, "ValidationException"},
		{"update without action type", "UpdateObjectAttributes", objUpd(map[string]any{"ObjectAttributeKey": w.key("user", "age"), "ObjectAttributeAction": map[string]any{}}), 400, "ValidationException"},
		{"update twice", "UpdateObjectAttributes", objUpd(map[string]any{"ObjectAttributeKey": w.key("user", "age"), "ObjectAttributeAction": set}, map[string]any{"ObjectAttributeKey": w.key("user", "age"), "ObjectAttributeAction": set}), 400, "ValidationException"},
		{"update of another facet", "UpdateObjectAttributes", objUpd(map[string]any{"ObjectAttributeKey": w.key("group", "name"), "ObjectAttributeAction": set}), 400, "FacetValidationException"},
		{"attach under a missing parent", "CreateObject", w.group("g", "/missing", "g"), 404, "ResourceNotFoundException"},
		{"attach a missing child", "AttachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/"}, "ChildReference": map[string]any{"Selector": "/missing"}, "LinkName": "m"}, 404, "ResourceNotFoundException"},
		{"attach with a control character", "AttachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/"}, "ChildReference": map[string]any{"Selector": "$" + loose}, "LinkName": "a\x7f"}, 400, "ValidationException"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := c.dump()
			r := c.call(tc.op, tc.input)
			if r.status != tc.status || r.code() != tc.code {
				t.Fatalf("want %d %s, got %d %s: %s", tc.status, tc.code, r.status, r.code(), r.raw)
			}
			if c.dump() != before {
				t.Fatal("a refused request changed state")
			}
		})
	}
	names := []any{}
	for i := 0; i <= cdNamedAttributesPerRead; i++ {
		names = append(names, "email")
	}
	c.refused("GetObjectAttributes", w.ref("ObjectReference", "/x", map[string]any{"SchemaFacet": map[string]any{"SchemaArn": w.applied, "FacetName": "user"}, "AttributeNames": names}), 400, "LimitExceededException")
	// Replacing an attribute definition keeps its place.
	c.ok("UpdateFacet", upd(map[string]any{"Action": "CREATE_OR_UPDATE", "Attribute": dirAttr("age", "STRING", nil)}))
	if got := c.ok("ListFacetAttributes", map[string]any{"SchemaArn": w.dev, "Name": "user"})["Attributes"].([]any); fmt.Sprint(got[2]) != "map[AttributeDefinition:map[Type:STRING] Name:age RequiredBehavior:NOT_REQUIRED]" {
		t.Fatalf("replaced attribute %v", got)
	}
	// Deleting a facet's last attribute leaves a facet without attributes.
	c.ok("CreateFacet", map[string]any{"SchemaArn": w.dev, "Name": "one", "ObjectType": "NODE", "Attributes": []any{dirAttr("only", "STRING", nil)}})
	c.ok("UpdateFacet", map[string]any{"SchemaArn": w.dev, "Name": "one", "AttributeUpdates": []any{map[string]any{"Action": "DELETE", "Attribute": map[string]any{"Name": "only"}}}})
	if got := c.ok("ListFacetAttributes", map[string]any{"SchemaArn": w.dev, "Name": "one"})["Attributes"].([]any); len(got) != 0 {
		t.Fatalf("attributes after the last delete %v", got)
	}
	var document string
	_ = c.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE name='one'").Scan(&document)
	if strings.Contains(document, "Attributes") {
		t.Fatalf("an empty attribute list is stored: %s", document)
	}
	// A leaf under a detached node has no path through it.
	c.ok("AttachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "$" + loose}, "ChildReference": map[string]any{"Selector": "$" + user}, "LinkName": "u"})
	if got := c.ok("ListObjectParentPaths", w.ref("ObjectReference", "$"+user, nil))["PathToObjectIdentifiersList"].([]any); len(got) != 1 || got[0].(map[string]any)["Path"] != "/x" {
		t.Fatalf("paths through a detached node %v", got)
	}
}

// Damaged stored rows answer HTTP 500 and stay as they are; a cycle written
// directly into the link table is bounded instead of looping.
func TestCloudDirectoryDamagedRowsAreReportedNotRepaired(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	user := str(c.ok("CreateObject", w.user("x@example.com", "/", "x"))["ObjectIdentifier"])
	a := str(c.ok("CreateObject", w.group("a", "", ""))["ObjectIdentifier"])
	b := str(c.ok("CreateObject", w.group("b", "$"+a, "b"))["ObjectIdentifier"])
	damage := func(stmt string, op string, input map[string]any) {
		t.Helper()
		if _, err := c.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
		before := c.dump()
		expect(t, c.call(op, input), 500, "")
		if c.dump() != before {
			t.Fatalf("%s changed damaged state", op)
		}
	}
	damage("UPDATE aws_cd_attributes SET value='{' WHERE object_id='"+user+"'", "ListObjectAttributes", w.ref("ObjectReference", "/x", nil))
	damage("UPDATE aws_cd_objects SET facets='{' WHERE id='"+user+"'", "GetObjectInformation", w.ref("ObjectReference", "/x", nil))
	damage("UPDATE aws_cd_schemas SET facets='[' WHERE kind='published'", "ListFacetNames", map[string]any{"SchemaArn": w.published})
	damage("UPDATE aws_cd_directories SET tags='[' WHERE arn='"+w.dir+"'", "GetDirectory", map[string]any{"DirectoryArn": w.dir})
	if _, err := c.db.Exec("UPDATE aws_cd_directories SET tags='{}'"); err != nil {
		t.Fatal(err)
	}
	// a -> b -> a: a chain without a root.
	if _, err := c.db.Exec("INSERT INTO aws_cd_links(region, directory_id, parent_id, link_name, child_id, seq) SELECT region, directory_id, ?, 'loop', ?, 999999 FROM aws_cd_objects WHERE id=?", b, a, a); err != nil {
		t.Fatal(err)
	}
	if got := c.ok("ListObjectParentPaths", w.ref("ObjectReference", "$"+b, nil))["PathToObjectIdentifiersList"].([]any); len(got) != 0 {
		t.Fatalf("paths in a cycle %v", got)
	}
	c.refused("CreateObject", w.user("y@example.com", "$"+b, "y"), 400, "LimitExceededException")
	extra := str(c.ok("CreateObject", w.group("c", "", ""))["ObjectIdentifier"])
	c.refused("AttachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "$" + b}, "ChildReference": map[string]any{"Selector": "$" + extra}, "LinkName": "c"}, 400, "LimitExceededException")
}
