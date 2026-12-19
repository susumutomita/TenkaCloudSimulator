package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type dirTest struct{ *harness }

func newDirTest(t *testing.T) *dirTest {
	t.Helper()
	c := &dirTest{newHarness(t, cloudDirectory)}
	// A clock with milliseconds, so a comparison in whole seconds would show.
	c.now = time.Date(2026, 12, 19, 9, 30, 0, 456_000_000, time.UTC)
	return c
}

// in sends one Cloud Directory operation signed for a Region, with the
// members the official model places in headers sent as headers.
func (c *dirTest) in(region, op string, input map[string]any) reply {
	c.t.Helper()
	b := c.binding(cdModel)
	official := b.model.Operations[op]
	if official == nil {
		c.t.Fatalf("no operation %s", op)
	}
	body := map[string]any{}
	headers := map[string]string{}
	shape := b.model.shape(official.Input)
	for k, v := range input {
		if member, ok := shape.Members[k]; ok && member.Location == "header" {
			headers[member.LocationName] = fmt.Sprint(v)
			continue
		}
		body[k] = v
	}
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(official.HTTP.Method, official.HTTP.RequestURI, bytes.NewReader(data))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	sign(req, "clouddirectory", region)
	return c.do(req)
}

func (c *dirTest) call(op string, input map[string]any) reply {
	c.t.Helper()
	return c.in("us-east-1", op, input)
}

func (c *dirTest) ok(op string, input map[string]any) map[string]any {
	c.t.Helper()
	r := c.call(op, input)
	expect(c.t, r, 200, "")
	return r.body
}

// restart builds a new engine on the same database, as a process restart does.
func (c *dirTest) restart(authorize Authorizer) {
	c.t.Helper()
	cfg := c.engine.cfg
	if authorize != nil {
		cfg.Authorize = authorize
	}
	engine, err := New(c.db, cfg, []*Service{cloudDirectory})
	if err != nil {
		c.t.Fatal(err)
	}
	c.engine = engine
}

// dump renders every Cloud Directory row, to prove a refusal changed nothing.
func (c *dirTest) dump() string {
	c.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT kind, parent, name, arn, document, tags, generation FROM aws_catalog_resources WHERE service='clouddirectory' ORDER BY arn",
		"SELECT * FROM aws_cd_schemas ORDER BY arn", "SELECT * FROM aws_cd_directories ORDER BY seq",
		"SELECT * FROM aws_cd_objects ORDER BY seq", "SELECT * FROM aws_cd_attributes ORDER BY seq", "SELECT * FROM aws_cd_links ORDER BY seq"} {
		rows, err := c.db.Query(query)
		if err != nil {
			c.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				c.t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
		fmt.Fprintln(&out, "--")
	}
	return out.String()
}

// refused asserts an error answer that changed nothing.
func (c *dirTest) refused(op string, input map[string]any, status int, code string) {
	c.t.Helper()
	before := c.dump()
	expect(c.t, c.call(op, input), status, code)
	if c.dump() != before {
		c.t.Fatalf("refused %s changed state", op)
	}
}

func dirAttr(name, attrType string, more map[string]any) map[string]any {
	def := map[string]any{"Type": attrType}
	out := map[string]any{"Name": name, "AttributeDefinition": def, "RequiredBehavior": "NOT_REQUIRED"}
	for k, v := range more {
		switch k {
		case "RequiredBehavior":
			out[k] = v
		default:
			def[k] = v
		}
	}
	return out
}

// dirWorld is a directory with a published "org" schema: facet "group"
// (NODE, required name) and facet "user" (LEAF_NODE with typed attributes).
type dirWorld struct {
	dev, published, dir, applied, root string
}

func (c *dirTest) world(name string) dirWorld {
	c.t.Helper()
	w := dirWorld{}
	w.dev = str(c.ok("CreateSchema", map[string]any{"Name": name})["SchemaArn"])
	c.ok("CreateFacet", map[string]any{"SchemaArn": w.dev, "Name": "group", "ObjectType": "NODE", "FacetStyle": "STATIC",
		"Attributes": []any{dirAttr("name", "STRING", map[string]any{"RequiredBehavior": "REQUIRED_ALWAYS"})}})
	c.ok("CreateFacet", map[string]any{"SchemaArn": w.dev, "Name": "user", "ObjectType": "LEAF_NODE", "Attributes": []any{
		dirAttr("email", "STRING", map[string]any{"RequiredBehavior": "REQUIRED_ALWAYS"}),
		dirAttr("active", "BOOLEAN", map[string]any{"DefaultValue": map[string]any{"BooleanValue": true}}),
		dirAttr("age", "NUMBER", nil),
		dirAttr("joined", "DATETIME", nil),
		dirAttr("avatar", "BINARY", nil),
		dirAttr("badge", "STRING", map[string]any{"IsImmutable": true}),
	}})
	w.published = str(c.ok("PublishSchema", map[string]any{"DevelopmentSchemaArn": w.dev, "Version": "1"})["PublishedSchemaArn"])
	created := c.ok("CreateDirectory", map[string]any{"SchemaArn": w.published, "Name": name + "-dir"})
	w.dir, w.applied, w.root = str(created["DirectoryArn"]), str(created["AppliedSchemaArn"]), str(created["ObjectIdentifier"])
	return w
}

func (w dirWorld) group(name, parent, link string) map[string]any {
	in := map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{map[string]any{"SchemaArn": w.applied, "FacetName": "group"}},
		"ObjectAttributeList": []any{map[string]any{"Key": map[string]any{"SchemaArn": w.applied, "FacetName": "group", "Name": "name"}, "Value": map[string]any{"StringValue": name}}}}
	if parent != "" {
		in["ParentReference"], in["LinkName"] = map[string]any{"Selector": parent}, link
	}
	return in
}

func (w dirWorld) user(email, parent, link string) map[string]any {
	in := map[string]any{"DirectoryArn": w.dir, "SchemaFacets": []any{map[string]any{"SchemaArn": w.applied, "FacetName": "user"}},
		"ObjectAttributeList": []any{map[string]any{"Key": map[string]any{"SchemaArn": w.applied, "FacetName": "user", "Name": "email"}, "Value": map[string]any{"StringValue": email}}}}
	if parent != "" {
		in["ParentReference"], in["LinkName"] = map[string]any{"Selector": parent}, link
	}
	return in
}

func (w dirWorld) ref(member, selector string, more map[string]any) map[string]any {
	in := map[string]any{"DirectoryArn": w.dir, member: map[string]any{"Selector": selector}}
	for k, v := range more {
		in[k] = v
	}
	return in
}

func (w dirWorld) key(facet, name string) map[string]any {
	return map[string]any{"SchemaArn": w.applied, "FacetName": facet, "Name": name}
}

func dirKeys(m any) []string {
	out := []string{}
	for k := range m.(map[string]any) {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// dirEpoch asserts the rest-json wire type of a timestamp: epoch seconds as a
// number, with the engine clock's milliseconds.
func dirEpoch(t *testing.T, value any, want time.Time) {
	t.Helper()
	n, ok := value.(json.Number)
	if !ok {
		t.Fatalf("timestamp %v (%T) is not epoch seconds", value, value)
	}
	seconds, err := n.Float64()
	if err != nil || int64(math.Round(seconds*1000)) != want.UnixMilli() {
		t.Fatalf("timestamp %s, want %s", n, want)
	}
}

func TestCloudDirectoryWorkflowOverTheWire(t *testing.T) {
	c := newDirTest(t)
	created := c.now
	w := c.world("org")
	if w.published != "arn:aws:clouddirectory:us-east-1:000000000000:schema/published/org/1" {
		t.Fatalf("published %s", w.published)
	}
	if !strings.HasPrefix(w.dir, "arn:aws:clouddirectory:us-east-1:000000000000:directory/") || w.applied != w.dir+"/schema/org/1" || w.root == "" {
		t.Fatalf("directory %s applied %s root %s", w.dir, w.applied, w.root)
	}
	got := c.ok("GetDirectory", map[string]any{"DirectoryArn": w.dir})["Directory"].(map[string]any)
	if got["Name"] != "org-dir" || got["State"] != "ENABLED" || got["DirectoryArn"] != w.dir {
		t.Fatalf("directory %v", got)
	}
	dirEpoch(t, got["CreationDateTime"], created)

	// Build /people (node) with two users; one user is also linked under /admins.
	people := str(c.ok("CreateObject", w.group("people", "/", "people"))["ObjectIdentifier"])
	admins := str(c.ok("CreateObject", w.group("admins", "/", "admins"))["ObjectIdentifier"])
	joined := time.Date(2025, 3, 4, 5, 6, 7, 890_000_000, time.UTC)
	alice := w.user("alice@example.com", "/people", "alice")
	alice["ObjectAttributeList"] = append(alice["ObjectAttributeList"].([]any),
		map[string]any{"Key": w.key("user", "age"), "Value": map[string]any{"NumberValue": "41.5"}},
		map[string]any{"Key": w.key("user", "joined"), "Value": map[string]any{"DatetimeValue": json.Number("1741064767.890")}},
		map[string]any{"Key": w.key("user", "avatar"), "Value": map[string]any{"BinaryValue": "AAEC"}},
		map[string]any{"Key": w.key("user", "badge"), "Value": map[string]any{"StringValue": "b1"}})
	aliceID := str(c.ok("CreateObject", alice)["ObjectIdentifier"])
	bobID := str(c.ok("CreateObject", w.user("bob@example.com", "/people", "bob"))["ObjectIdentifier"])
	if got := c.ok("AttachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/admins"},
		"ChildReference": map[string]any{"Selector": "$" + aliceID}, "LinkName": "alice-admin"}); got["AttachedObjectIdentifier"] != aliceID {
		t.Fatalf("attach %v", got)
	}

	// Paths and identifiers name the same objects, quoted or not.
	for _, selector := range []string{"/people/alice", "$" + aliceID, `$"` + aliceID + `"`, "/admins/alice-admin"} {
		info := c.ok("GetObjectInformation", w.ref("ObjectReference", selector, map[string]any{"ConsistencyLevel": "EVENTUAL"}))
		if info["ObjectIdentifier"] != aliceID || fmt.Sprint(info["SchemaFacets"]) != fmt.Sprint([]any{map[string]any{"FacetName": "user", "SchemaArn": w.applied}}) {
			t.Fatalf("%s: %v", selector, info)
		}
	}
	if children := c.ok("ListObjectChildren", w.ref("ObjectReference", "/", nil))["Children"]; fmt.Sprint(dirKeys(children)) != "[admins people]" || children.(map[string]any)["people"] != people {
		t.Fatalf("root children %v", children)
	}
	if children := c.ok("ListObjectChildren", w.ref("ObjectReference", "$"+people, nil))["Children"].(map[string]any); children["alice"] != aliceID || children["bob"] != bobID || len(children) != 2 {
		t.Fatalf("people children %v", children)
	}
	if parents := c.ok("ListObjectParents", w.ref("ObjectReference", "$"+aliceID, nil))["Parents"].(map[string]any); parents[people] != "alice" || parents[admins] != "alice-admin" || len(parents) != 2 {
		t.Fatalf("parents %v", parents)
	}
	paths := c.ok("ListObjectParentPaths", w.ref("ObjectReference", "$"+aliceID, nil))["PathToObjectIdentifiersList"].([]any)
	if len(paths) != 2 || paths[0].(map[string]any)["Path"] != "/people/alice" || paths[1].(map[string]any)["Path"] != "/admins/alice-admin" ||
		fmt.Sprint(paths[0].(map[string]any)["ObjectIdentifiers"]) != fmt.Sprint([]any{w.root, people, aliceID}) {
		t.Fatalf("paths %v", paths)
	}
	if root := c.ok("ListObjectParentPaths", w.ref("ObjectReference", "/", nil))["PathToObjectIdentifiersList"]; fmt.Sprint(root) != fmt.Sprint([]any{map[string]any{"ObjectIdentifiers": []any{w.root}, "Path": "/"}}) {
		t.Fatalf("root path %v", root)
	}

	// Typed attributes on the wire, including the default and the datetime.
	attrs := c.ok("ListObjectAttributes", w.ref("ObjectReference", "/people/alice", nil))["Attributes"].([]any)
	values := map[string]any{}
	for _, item := range attrs {
		a := item.(map[string]any)
		key := a["Key"].(map[string]any)
		if key["SchemaArn"] != w.applied || key["FacetName"] != "user" {
			t.Fatalf("key %v", key)
		}
		values[str(key["Name"])] = a["Value"]
	}
	if fmt.Sprint(dirKeys(values)) != "[active age avatar badge email joined]" || values["active"].(map[string]any)["BooleanValue"] != true ||
		values["age"].(map[string]any)["NumberValue"] != "41.5" || values["avatar"].(map[string]any)["BinaryValue"] != "AAEC" {
		t.Fatalf("attributes %v", values)
	}
	dirEpoch(t, values["joined"].(map[string]any)["DatetimeValue"], joined)
	got2 := c.ok("GetObjectAttributes", w.ref("ObjectReference", "$"+bobID, map[string]any{"SchemaFacet": map[string]any{"SchemaArn": w.applied, "FacetName": "user"}, "AttributeNames": []any{"email", "age"}}))
	if fmt.Sprint(got2["Attributes"]) != fmt.Sprint([]any{map[string]any{"Key": map[string]any{"FacetName": "user", "Name": "email", "SchemaArn": w.applied}, "Value": map[string]any{"StringValue": "bob@example.com"}}}) {
		t.Fatalf("get attributes %v", got2)
	}
	if got := c.ok("UpdateObjectAttributes", w.ref("ObjectReference", "$"+bobID, map[string]any{"AttributeUpdates": []any{
		map[string]any{"ObjectAttributeKey": w.key("user", "age"), "ObjectAttributeAction": map[string]any{"ObjectAttributeActionType": "CREATE_OR_UPDATE", "ObjectAttributeUpdateValue": map[string]any{"NumberValue": "7"}}},
		map[string]any{"ObjectAttributeKey": w.key("user", "active"), "ObjectAttributeAction": map[string]any{"ObjectAttributeActionType": "DELETE"}},
	}})); got["ObjectIdentifier"] != bobID {
		t.Fatalf("update %v", got)
	}
	bob := c.ok("ListObjectAttributes", w.ref("ObjectReference", "$"+bobID, map[string]any{"FacetFilter": map[string]any{"SchemaArn": w.applied, "FacetName": "user"}}))["Attributes"].([]any)
	if len(bob) != 2 || !strings.Contains(fmt.Sprint(bob), "NumberValue:7") || strings.Contains(fmt.Sprint(bob), "active") {
		t.Fatalf("bob after update %v", bob)
	}

	// Schemas read back: development, published and applied.
	for _, arn := range []string{w.dev, w.published, w.applied} {
		if names := c.ok("ListFacetNames", map[string]any{"SchemaArn": arn})["FacetNames"]; fmt.Sprint(names) != "[group user]" {
			t.Fatalf("%s facets %v", arn, names)
		}
		if facet := c.ok("GetFacet", map[string]any{"SchemaArn": arn, "Name": "user"})["Facet"]; fmt.Sprint(facet) != "map[Name:user ObjectType:LEAF_NODE]" {
			t.Fatalf("facet %v", facet)
		}
	}
	listed := c.ok("ListFacetAttributes", map[string]any{"SchemaArn": w.applied, "Name": "user"})["Attributes"].([]any)
	if len(listed) != 6 || fmt.Sprint(listed[1]) != fmt.Sprint(map[string]any{"AttributeDefinition": map[string]any{"DefaultValue": map[string]any{"BooleanValue": true}, "Type": "BOOLEAN"}, "Name": "active", "RequiredBehavior": "NOT_REQUIRED"}) {
		t.Fatalf("facet attributes %v", listed)
	}
	if got := c.ok("ListPublishedSchemaArns", map[string]any{})["SchemaArns"]; fmt.Sprint(got) != "["+w.published+"]" {
		t.Fatalf("published %v", got)
	}
	for _, filter := range []any{nil, w.published, w.applied} {
		in := map[string]any{"DirectoryArn": w.dir}
		if filter != nil {
			in["SchemaArn"] = filter
		}
		if got := c.ok("ListAppliedSchemaArns", in)["SchemaArns"]; fmt.Sprint(got) != "["+w.applied+"]" {
			t.Fatalf("applied %v", got)
		}
	}

	// Tags apply to directories.
	c.ok("TagResource", map[string]any{"ResourceArn": w.dir, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}, map[string]any{"Key": "env", "Value": "dev"}}})
	c.ok("UntagResource", map[string]any{"ResourceArn": w.dir, "TagKeys": []any{"env"}})
	if tags := c.ok("ListTagsForResource", map[string]any{"ResourceArn": w.dir, "MaxResults": 50})["Tags"]; fmt.Sprint(tags) != "[map[Key:team Value:a]]" {
		t.Fatalf("tags %v", tags)
	}

	// Everything survives a restart.
	c.restart(nil)
	if got := c.ok("ListObjectParentPaths", w.ref("ObjectReference", "$"+aliceID, nil))["PathToObjectIdentifiersList"]; fmt.Sprint(got) != fmt.Sprint(paths) {
		t.Fatalf("paths after restart %v", got)
	}

	// Detach and delete, then the directory lifecycle.
	expect(t, c.call("DeleteObject", w.ref("ObjectReference", "$"+bobID, nil)), 400, "ObjectNotDetachedException")
	if got := c.ok("DetachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/people"}, "LinkName": "bob"}); got["DetachedObjectIdentifier"] != bobID {
		t.Fatalf("detach %v", got)
	}
	c.ok("DeleteObject", w.ref("ObjectReference", "$"+bobID, nil))
	expect(t, c.call("GetObjectInformation", w.ref("ObjectReference", "$"+bobID, nil)), 404, "ResourceNotFoundException")
	expect(t, c.call("DeleteDirectory", map[string]any{"DirectoryArn": w.dir}), 400, "DirectoryNotDisabledException")
	c.ok("DisableDirectory", map[string]any{"DirectoryArn": w.dir})
	c.ok("DisableDirectory", map[string]any{"DirectoryArn": w.dir})
	expect(t, c.call("ListObjectChildren", w.ref("ObjectReference", "/", nil)), 400, "DirectoryNotEnabledException")
	expect(t, c.call("CreateObject", w.group("x", "/", "x")), 400, "DirectoryNotEnabledException")
	c.ok("EnableDirectory", map[string]any{"DirectoryArn": w.dir})
	c.ok("ListObjectChildren", w.ref("ObjectReference", "/", nil))
	c.ok("DisableDirectory", map[string]any{"DirectoryArn": w.dir})
	if got := c.ok("DeleteDirectory", map[string]any{"DirectoryArn": w.dir}); got["DirectoryArn"] != w.dir {
		t.Fatalf("delete %v", got)
	}
	for _, op := range []string{"EnableDirectory", "DisableDirectory", "DeleteDirectory"} {
		c.refused(op, map[string]any{"DirectoryArn": w.dir}, 400, "DirectoryDeletedException")
	}
	if got := c.ok("GetDirectory", map[string]any{"DirectoryArn": w.dir})["Directory"].(map[string]any); got["State"] != "DELETED" {
		t.Fatalf("deleted directory %v", got)
	}
	if got := c.ok("ListDirectories", map[string]any{"state": "DELETED"})["Directories"].([]any); len(got) != 1 {
		t.Fatalf("deleted list %v", got)
	}
	if got := c.ok("ListDirectories", map[string]any{"state": "ENABLED"})["Directories"].([]any); len(got) != 0 {
		t.Fatalf("enabled list %v", got)
	}
	expect(t, c.call("ListObjectChildren", w.ref("ObjectReference", "/", nil)), 404, "ResourceNotFoundException")
	expect(t, c.call("ListTagsForResource", map[string]any{"ResourceArn": w.dir}), 404, "ResourceNotFoundException")
	c.refused("TagResource", map[string]any{"ResourceArn": w.dir, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, 404, "ResourceNotFoundException")
	expect(t, c.call("GetFacet", map[string]any{"SchemaArn": w.applied, "Name": "user"}), 404, "ResourceNotFoundException")
	for _, table := range []string{"aws_cd_objects", "aws_cd_attributes", "aws_cd_links"} {
		var n int
		_ = c.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n)
		if n != 0 {
			t.Fatalf("%s keeps %d rows of a deleted directory", table, n)
		}
	}
	// The name is free again and the published schema is still there.
	c.ok("CreateDirectory", map[string]any{"SchemaArn": w.published, "Name": "org-dir"})
	c.ok("DeleteSchema", map[string]any{"SchemaArn": w.published})
	c.ok("DeleteSchema", map[string]any{"SchemaArn": w.dev})
	expect(t, c.call("DeleteSchema", map[string]any{"SchemaArn": w.published}), 404, "ResourceNotFoundException")
}

func TestCloudDirectoryGraphRules(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	a := str(c.ok("CreateObject", w.group("a", "/", "a"))["ObjectIdentifier"])
	b := str(c.ok("CreateObject", w.group("b", "/a", "b"))["ObjectIdentifier"])
	leaf := str(c.ok("CreateObject", w.user("l@example.com", "/a/b", "leaf"))["ObjectIdentifier"])
	loose := str(c.ok("CreateObject", w.group("loose", "", ""))["ObjectIdentifier"])
	attach := func(parent, child, link string) map[string]any {
		return map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": parent}, "ChildReference": map[string]any{"Selector": child}, "LinkName": link}
	}
	// A node keeps one parent, a leaf takes no children, the root no parent,
	// and a node cannot go below itself.
	c.refused("AttachObject", attach("/", "$"+b, "b2"), 400, "InvalidAttachmentException")
	c.refused("AttachObject", attach("$"+leaf, "$"+loose, "x"), 400, "InvalidAttachmentException")
	c.refused("AttachObject", attach("$"+loose, "/", "root"), 400, "InvalidAttachmentException")
	c.refused("AttachObject", attach("$"+b, "$"+a, "up"), 400, "InvalidAttachmentException")
	c.refused("AttachObject", attach("$"+loose, "$"+loose, "self"), 400, "InvalidAttachmentException")
	c.refused("AttachObject", attach("/a", "$"+loose, "b"), 400, "LinkNameAlreadyInUseException")
	c.refused("CreateObject", w.group("dup", "/a", "b"), 400, "LinkNameAlreadyInUseException")
	c.refused("CreateObject", w.group("under-leaf", "$"+leaf, "x"), 400, "ValidationException")
	// A leaf takes several parents and several links to one parent.
	c.ok("AttachObject", attach("/", "$"+leaf, "top"))
	c.ok("AttachObject", attach("/", "$"+leaf, "top2"))
	if got := c.ok("ListObjectParents", w.ref("ObjectReference", "$"+leaf, nil))["Parents"].(map[string]any); len(got) != 2 || got[w.root] != "top" {
		t.Fatalf("parents once each %v", got)
	}
	links := c.ok("ListObjectParents", w.ref("ObjectReference", "$"+leaf, map[string]any{"IncludeAllLinksToEachParent": true}))["ParentLinks"].([]any)
	if len(links) != 3 {
		t.Fatalf("parent links %v", links)
	}
	if got := c.ok("ListObjectParentPaths", w.ref("ObjectReference", "$"+leaf, nil))["PathToObjectIdentifiersList"].([]any); len(got) != 3 {
		t.Fatalf("leaf paths %v", got)
	}
	expect(t, c.call("ListObjectChildren", w.ref("ObjectReference", "$"+leaf, nil)), 400, "NotNodeException")
	expect(t, c.call("ListObjectParents", w.ref("ObjectReference", "/", nil)), 400, "CannotListParentOfRootException")
	// A detached chain has no path from the root.
	if got := c.ok("ListObjectParentPaths", w.ref("ObjectReference", "$"+loose, nil))["PathToObjectIdentifiersList"].([]any); len(got) != 0 {
		t.Fatalf("detached paths %v", got)
	}
	c.refused("DetachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "$" + leaf}, "LinkName": "x"}, 400, "NotNodeException")
	c.refused("DetachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/a"}, "LinkName": "missing"}, 404, "ResourceNotFoundException")
	c.refused("DeleteObject", w.ref("ObjectReference", "/", nil), 400, "ValidationException")
	c.refused("DeleteObject", w.ref("ObjectReference", "/a", nil), 400, "ObjectNotDetachedException")
	// Selectors that name nothing, or that the simulator does not resolve.
	c.refused("GetObjectInformation", w.ref("ObjectReference", "/a/missing", nil), 404, "ResourceNotFoundException")
	c.refused("GetObjectInformation", w.ref("ObjectReference", "/a//b", nil), 400, "ValidationException")
	c.refused("GetObjectInformation", w.ref("ObjectReference", "#batch", nil), 400, "ValidationException")
	c.refused("GetObjectInformation", w.ref("ObjectReference", "a/b", nil), 400, "ValidationException")
	c.refused("GetObjectInformation", w.ref("ObjectReference", "$nothing", nil), 404, "ResourceNotFoundException")

	// Path depth: the root and fifteen links are the longest chain.
	parent := "/"
	path := ""
	for i := 1; i <= 15; i++ {
		c.ok("CreateObject", w.group(fmt.Sprint("d", i), parent, fmt.Sprint("d", i)))
		path += fmt.Sprint("/d", i)
		parent = path
	}
	c.refused("CreateObject", w.group("too-deep", parent, "x"), 400, "LimitExceededException")
	c.refused("CreateObject", w.user("deep@example.com", parent, "x"), 400, "LimitExceededException")
	// Attaching a subtree counts its height: loose has one child.
	c.ok("CreateObject", w.group("loose-child", "$"+loose, "c"))
	c.refused("AttachObject", attach("/d1/d2/d3/d4/d5/d6/d7/d8/d9/d10/d11/d12/d13/d14", "$"+loose, "x"), 400, "LimitExceededException")
	c.ok("AttachObject", attach("/d1/d2/d3/d4/d5/d6/d7/d8/d9/d10/d11/d12/d13", "$"+loose, "x"))
}

// Many requests attach under one link name at once: exactly one wins and
// the rest are refused, never HTTP 500.
func TestCloudDirectoryConcurrentAttachIsAtomic(t *testing.T) {
	c := newDirTest(t)
	w := c.world("org")
	var ids []string
	for i := 0; i < 12; i++ {
		ids = append(ids, str(c.ok("CreateObject", w.user(fmt.Sprintf("u%d@example.com", i), "", ""))["ObjectIdentifier"]))
	}
	var wg sync.WaitGroup
	results := make([]reply, len(ids))
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			results[i] = c.call("AttachObject", map[string]any{"DirectoryArn": w.dir, "ParentReference": map[string]any{"Selector": "/"},
				"ChildReference": map[string]any{"Selector": "$" + id}, "LinkName": "same"})
		}(i, id)
	}
	wg.Wait()
	won := 0
	for _, r := range results {
		switch {
		case r.status == 200:
			won++
		case r.status != 400 || r.code() != "LinkNameAlreadyInUseException":
			t.Fatalf("concurrent attach: %d %s", r.status, r.raw)
		}
	}
	if won != 1 {
		t.Fatalf("%d attaches won", won)
	}
}

// dirPolicy records each check and denies the listed ones, implicitly or explicitly.
func dirPolicy(deny map[string]bool, explicit bool, calls *[]string) Authorizer {
	var mu sync.Mutex
	return func(_ context.Context, _, action, resource string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if calls != nil {
			*calls = append(*calls, action+" "+resource)
		}
		if deny[action+" "+resource] {
			if explicit {
				return "explicitDeny", nil
			}
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
}
