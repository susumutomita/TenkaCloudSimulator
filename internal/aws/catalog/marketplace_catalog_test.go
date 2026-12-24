package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func (h *harness) mpcIn(region, op string, input map[string]any) reply {
	h.t.Helper()
	method, path := "POST", "/"+op
	var body any = input
	switch op {
	case "DescribeEntity":
		method, path, body = "GET", "/DescribeEntity?catalog="+mpcCatalogOf(input)+"&entityId="+str(input["EntityId"]), nil
	case "DescribeChangeSet":
		method, path, body = "GET", "/DescribeChangeSet?catalog="+mpcCatalogOf(input)+"&changeSetId="+str(input["ChangeSetId"]), nil
	case "CancelChangeSet":
		method, path, body = "PATCH", "/CancelChangeSet?catalog="+mpcCatalogOf(input)+"&changeSetId="+str(input["ChangeSetId"]), nil
	}
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(data))
	sign(req, "aws-marketplace", region)
	return h.do(req)
}

func mpcCatalogOf(input map[string]any) string {
	if catalog, ok := input["Catalog"].(string); ok {
		return catalog
	}
	return mpcCatalog
}

func (h *harness) mpc(op string, input map[string]any) reply {
	h.t.Helper()
	if _, ok := input["Catalog"]; !ok && op != "TagResource" && op != "UntagResource" && op != "ListTagsForResource" && op != "BatchDescribeEntities" {
		input["Catalog"] = mpcCatalog
	}
	return h.mpcIn("us-east-1", op, input)
}

func mpcCreate(title string) map[string]any {
	document := map[string]any{}
	if title != "" {
		document["ProductTitle"] = title
	}
	return map[string]any{"ChangeType": "CreateProduct", "Entity": map[string]any{"Type": "SaaSProduct@1.0"}, "DetailsDocument": document}
}

func mpcUpdate(identifier string, document map[string]any) map[string]any {
	return map[string]any{"ChangeType": "UpdateInformation", "Entity": map[string]any{"Type": "SaaSProduct@1.0", "Identifier": identifier}, "DetailsDocument": document}
}

func mpcFullInformation() map[string]any {
	return map[string]any{
		"ProductTitle": "Local Product", "ShortDescription": "Short.", "LongDescription": "Long description.",
		"Sku": "SKU-1", "LogoUrl": "https://awsmp-logos.s3.amazonaws.com/logo.png", "VideoUrls": []any{"https://example.com/my-video"},
		"Highlights": []any{"Fast"}, "AdditionalResources": []any{map[string]any{"Text": "Docs", "Url": "https://example.com/docs"}},
		"SupportDescription": "Email support.", "Categories": []any{"Operating Systems"}, "SearchKeywords": []any{"local"},
	}
}

func (h *harness) mpcStart(changes ...any) string {
	h.t.Helper()
	r := h.mpc("StartChangeSet", map[string]any{"ChangeSet": changes})
	expect(h.t, r, 200, "")
	return str(r.body["ChangeSetId"])
}

func (h *harness) mpcChangeSet(id string) map[string]any {
	h.t.Helper()
	r := h.mpc("DescribeChangeSet", map[string]any{"ChangeSetId": id})
	expect(h.t, r, 200, "")
	return r.body
}

// mpcProduct creates one SaaS product and settles it.
func (h *harness) mpcProduct(title string) string {
	h.t.Helper()
	id := h.mpcStart(mpcCreate(title))
	h.now = h.now.Add(mpcPrepareWindow)
	described := h.mpcChangeSet(id)
	if described["Status"] != "SUCCEEDED" {
		h.t.Fatalf("product change set: %v", described)
	}
	entity := described["ChangeSet"].([]any)[0].(map[string]any)["Entity"].(map[string]any)
	product, _, _ := strings.Cut(str(entity["Identifier"]), "@")
	return product
}

func (h *harness) mpcCount(table string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *harness) mpcSnapshot() string {
	h.t.Helper()
	var out []string
	for _, query := range []string{
		"SELECT id||revision||details||modified_ms FROM aws_mpc_entities ORDER BY seq",
		"SELECT id||status||changes||coalesce(end_ms,'') FROM aws_mpc_change_sets ORDER BY seq",
		"SELECT change_set||entity FROM aws_mpc_change_entities ORDER BY change_set,entity",
		"SELECT arn||key||value FROM aws_mpc_tags ORDER BY arn,key",
	} {
		rows, err := h.db.Query(query)
		if err != nil {
			h.t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				h.t.Fatal(err)
			}
			out = append(out, s)
		}
		rows.Close()
	}
	return strings.Join(out, "\n")
}

func TestMarketplaceCatalogProductLifecycleOverHTTP(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	h.now = h.now.Add(123 * time.Millisecond)
	start := h.now
	created := h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcCreate("Local Product")}, "ChangeSetName": "create local"})
	expect(t, created, 200, "")
	id := str(created.body["ChangeSetId"])
	if len(id) != 25 || created.body["ChangeSetArn"] != "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/ChangeSet/"+id {
		t.Fatalf("start output %v", created.body)
	}
	pending := h.mpcChangeSet(id)
	if pending["Status"] != "PREPARING" || pending["StartTime"] != start.Format(mpcTimeFormat) || pending["EndTime"] != nil || pending["ChangeSetName"] != "create local" || pending["Intent"] != "APPLY" {
		t.Fatalf("pending change set %v", pending)
	}
	if entity := pending["ChangeSet"].([]any)[0].(map[string]any)["Entity"].(map[string]any); entity["Identifier"] != nil {
		t.Fatalf("an unapplied CreateProduct has no product identifier: %v", entity)
	}
	if h.mpcCount("aws_mpc_entities") != 0 {
		t.Fatal("a PREPARING change set must not create its product")
	}
	// One millisecond before the due time the change set is still open.
	h.now = start.Add(mpcPrepareWindow - time.Millisecond)
	if h.mpcChangeSet(id)["Status"] != "PREPARING" {
		t.Fatal("change set settled before its due time")
	}
	h.now = start.Add(time.Hour)
	done := h.mpcChangeSet(id)
	due := start.Add(mpcPrepareWindow)
	if done["Status"] != "SUCCEEDED" || done["EndTime"] != due.Format(mpcTimeFormat) {
		t.Fatalf("settled change set %v", done)
	}
	identifier := str(done["ChangeSet"].([]any)[0].(map[string]any)["Entity"].(map[string]any)["Identifier"])
	product, revision, _ := strings.Cut(identifier, "@")
	if !mpcProductID(product) || revision != "1" {
		t.Fatalf("created identifier %s", identifier)
	}
	var modified int64
	if err := h.db.QueryRow("SELECT modified_ms FROM aws_mpc_entities WHERE id=?", product).Scan(&modified); err != nil || modified != due.UnixMilli() {
		t.Fatalf("stored modification %d %v, want the due time %d", modified, err, due.UnixMilli())
	}
	described := h.mpc("DescribeEntity", map[string]any{"EntityId": product})
	expect(t, described, 200, "")
	document := described.body["DetailsDocument"].(map[string]any)
	description := document["Description"].(map[string]any)
	if described.body["EntityType"] != "SaaSProduct@1.0" || described.body["EntityIdentifier"] != product+"@1" ||
		described.body["EntityArn"] != "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/"+product ||
		described.body["LastModifiedDate"] != due.Format(mpcTimeFormat) || description["ProductTitle"] != "Local Product" ||
		description["Visibility"] != "Draft" || len(str(description["ProductCode"])) != 25 {
		t.Fatalf("described entity %v", described.body)
	}
	var fromString map[string]any
	if err := json.Unmarshal([]byte(str(described.body["Details"])), &fromString); err != nil || !reflect.DeepEqual(fromString["Description"], map[string]any{"ProductTitle": "Local Product", "ProductCode": description["ProductCode"], "Visibility": "Draft"}) {
		t.Fatalf("Details string %v %v", described.body["Details"], err)
	}

	// The first UpdateInformation populates every required field.
	full := mpcFullInformation()
	update := h.mpcStart(mpcUpdate(product, full))
	if name := h.mpcChangeSet(update)["ChangeSetName"]; name != "Submitted by 000000000000" {
		t.Fatalf("default change set name %v", name)
	}
	h.now = h.now.Add(mpcPrepareWindow)
	if status := h.mpcChangeSet(update)["Status"]; status != "SUCCEEDED" {
		t.Fatalf("full update %v", h.mpcChangeSet(update))
	}
	got := h.mpc("DescribeEntity", map[string]any{"EntityId": product}).body
	document = got["DetailsDocument"].(map[string]any)
	description = document["Description"].(map[string]any)
	promotional := document["PromotionalResources"].(map[string]any)
	if got["EntityIdentifier"] != product+"@2" || description["ShortDescription"] != "Short." || description["Sku"] != "SKU-1" ||
		!reflect.DeepEqual(description["Highlights"], []any{"Fast"}) || promotional["LogoUrl"] != full["LogoUrl"] ||
		!reflect.DeepEqual(promotional["Videos"], []any{map[string]any{"Url": "https://example.com/my-video"}}) ||
		!reflect.DeepEqual(promotional["AdditionalResources"], []any{map[string]any{"Text": "Docs", "Url": "https://example.com/docs"}}) ||
		document["SupportInformation"].(map[string]any)["Description"] != "Email support." || description["Visibility"] != "Draft" {
		t.Fatalf("updated entity %v", got)
	}
	// A later partial update changes only the named fields; a null Sku unsets it.
	partial := h.mpcStart(mpcUpdate(product+"@2", map[string]any{"ShortDescription": "Shorter.", "Sku": nil, "AssociatedProducts": nil, "PromotionalMedia": nil}))
	h.now = h.now.Add(mpcPrepareWindow)
	if h.mpcChangeSet(partial)["Status"] != "SUCCEEDED" {
		t.Fatalf("partial update %v", h.mpcChangeSet(partial))
	}
	got = h.mpc("DescribeEntity", map[string]any{"EntityId": product}).body
	description = got["DetailsDocument"].(map[string]any)["Description"].(map[string]any)
	if got["EntityIdentifier"] != product+"@3" || description["ShortDescription"] != "Shorter." || description["Sku"] != nil || description["LongDescription"] != "Long description." {
		t.Fatalf("partial update result %v", got)
	}

	// State survives a restart.
	reopened, err := New(h.db, h.engine.cfg, []*Service{marketplaceCatalog})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if again := h.mpc("DescribeEntity", map[string]any{"EntityId": product}).body; !reflect.DeepEqual(again, got) {
		t.Fatalf("after restart %v, want %v", again, got)
	}
	if h.mpcChangeSet(id)["Status"] != "SUCCEEDED" {
		t.Fatal("change set lost on restart")
	}
}

func TestMarketplaceCatalogRestartSettlesAnOpenChangeSet(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	id := h.mpcStart(mpcCreate("Before restart"))
	reopened, err := New(h.db, h.engine.cfg, []*Service{marketplaceCatalog})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if h.mpcChangeSet(id)["Status"] != "PREPARING" {
		t.Fatal("restart settled an open change set early")
	}
	h.now = h.now.Add(48 * time.Hour)
	if h.mpcChangeSet(id)["Status"] != "SUCCEEDED" || h.mpcCount("aws_mpc_entities") != 1 {
		t.Fatal("change set did not settle after the restart")
	}
}

func TestMarketplaceCatalogAsynchronousFailuresApplyNothing(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	product := h.mpcProduct("Draft")
	before := h.mpc("DescribeEntity", map[string]any{"EntityId": product}).body
	tagged := mpcUpdate(product, map[string]any{"ShortDescription": "Only this."})
	tagged["EntityTags"] = []any{map[string]any{"Key": "team", "Value": "a"}}
	id := h.mpcStart(tagged)
	h.now = h.now.Add(mpcPrepareWindow)
	failed := h.mpcChangeSet(id)
	if failed["Status"] != "FAILED" || failed["FailureCode"] != "CLIENT_ERROR" || failed["FailureDescription"] != mpcFailedMessage || failed["EndTime"] == nil {
		t.Fatalf("failed change set %v", failed)
	}
	var codes []string
	for _, e := range failed["ChangeSet"].([]any)[0].(map[string]any)["ErrorDetailList"].([]any) {
		codes = append(codes, str(e.(map[string]any)["ErrorCode"])+" "+str(e.(map[string]any)["ErrorMessage"]))
	}
	want := []string{"INVALID_INPUT Provide LogoUrl.", "INVALID_INPUT Provide LongDescription.", "INVALID_INPUT Provide SupportDescription.",
		"INVALID_INPUT Provide at least one search keyword.", "INVALID_INPUT Provide at least one highlight.", "INVALID_INPUT Provide between 1 and 3 product categories."}
	if !reflect.DeepEqual(codes, want) {
		t.Fatalf("errors %v, want %v", codes, want)
	}
	if after := h.mpc("DescribeEntity", map[string]any{"EntityId": product}).body; !reflect.DeepEqual(after, before) {
		t.Fatalf("a failed change set changed the entity: %v", after)
	}
	tags := h.mpc("ListTagsForResource", map[string]any{"ResourceArn": str(before["EntityArn"])})
	if len(tags.body["Tags"].([]any)) != 0 {
		t.Fatalf("a failed change set tagged the entity: %v", tags.body)
	}
	listed := h.mpc("ListChangeSets", map[string]any{"FilterList": []any{map[string]any{"Name": "Status", "ValueList": []any{"FAILED"}}}})
	if list := listed.body["ChangeSetSummaryList"].([]any); len(list) != 1 || list[0].(map[string]any)["FailureCode"] != "CLIENT_ERROR" {
		t.Fatalf("failed summary %v", listed.body)
	}

	check := func(document map[string]any, code, message string) {
		t.Helper()
		id := h.mpcStart(mpcUpdate(product, document))
		h.now = h.now.Add(mpcPrepareWindow)
		got := h.mpcChangeSet(id)
		for _, e := range got["ChangeSet"].([]any)[0].(map[string]any)["ErrorDetailList"].([]any) {
			if e.(map[string]any)["ErrorCode"] == code && strings.Contains(str(e.(map[string]any)["ErrorMessage"]), message) {
				if got["Status"] != "FAILED" {
					t.Fatalf("status %v", got["Status"])
				}
				return
			}
		}
		t.Fatalf("want %s %s in %v", code, message, got)
	}
	check(map[string]any{}, "MISSING_DATA", "No data provided")
	full := mpcFullInformation()
	full["SearchKeywords"] = []any{strings.Repeat("a", 50), strings.Repeat("b", 50), strings.Repeat("c", 50), strings.Repeat("d", 50), strings.Repeat("e", 50), "f"}
	check(full, "INVALID_INPUT", "250 combined characters")
	// Exactly 250 combined keyword characters are accepted.
	full = mpcFullInformation()
	full["SearchKeywords"] = []any{strings.Repeat("a", 50), strings.Repeat("b", 50), strings.Repeat("c", 50), strings.Repeat("d", 50), strings.Repeat("e", 50)}
	ok := h.mpcStart(mpcUpdate(product, full))
	h.now = h.now.Add(mpcPrepareWindow)
	if h.mpcChangeSet(ok)["Status"] != "SUCCEEDED" {
		t.Fatalf("250 keyword characters %v", h.mpcChangeSet(ok))
	}
	// A change set with one failing change applies none of its changes.
	other := h.mpcProduct("Other")
	mixed := h.mpcStart(mpcUpdate(product, map[string]any{"ShortDescription": "Changed."}), mpcUpdate(other, map[string]any{"ShortDescription": "Incomplete."}))
	h.now = h.now.Add(mpcPrepareWindow)
	if h.mpcChangeSet(mixed)["Status"] != "FAILED" {
		t.Fatal("mixed change set should fail")
	}
	if d := h.mpc("DescribeEntity", map[string]any{"EntityId": product}).body["DetailsDocument"].(map[string]any)["Description"].(map[string]any); d["ShortDescription"] != "Short." {
		t.Fatalf("the valid change of a failed change set was applied: %v", d)
	}
}

func TestMarketplaceCatalogCancelAndLocks(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	product := h.mpcProduct("Locked")
	first := h.mpcStart(mpcUpdate(product, mpcFullInformation()))
	expect(t, h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcUpdate(product, map[string]any{"ShortDescription": "x"})}}), 423, "ResourceInUseException")
	// Within one change set the same change type cannot run twice on an entity.
	expect(t, h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcUpdate(product, map[string]any{"Sku": "a"}), mpcUpdate(product, map[string]any{"Sku": "b"})}}), 422, "ValidationException")
	h.now = h.now.Add(time.Second)
	cancelled := h.mpc("CancelChangeSet", map[string]any{"ChangeSetId": first})
	expect(t, cancelled, 200, "")
	if cancelled.body["ChangeSetId"] != first || cancelled.body["ChangeSetArn"] != "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/ChangeSet/"+first {
		t.Fatalf("cancel output %v", cancelled.body)
	}
	got := h.mpcChangeSet(first)
	if got["Status"] != "CANCELLED" || got["EndTime"] != h.now.Format(mpcTimeFormat) {
		t.Fatalf("cancelled %v", got)
	}
	expect(t, h.mpc("CancelChangeSet", map[string]any{"ChangeSetId": first}), 423, "ResourceInUseException")
	h.now = h.now.Add(time.Hour)
	if got := h.mpc("DescribeEntity", map[string]any{"EntityId": product}).body; got["EntityIdentifier"] != product+"@1" {
		t.Fatalf("a cancelled change set was applied: %v", got)
	}
	// The lock is gone once the change set is cancelled.
	second := h.mpcStart(mpcUpdate(product, mpcFullInformation()))
	h.now = h.now.Add(mpcPrepareWindow)
	expect(t, h.mpc("CancelChangeSet", map[string]any{"ChangeSetId": second}), 423, "ResourceInUseException")
	if h.mpcChangeSet(second)["Status"] != "SUCCEEDED" {
		t.Fatal("a due change set must settle instead of being cancelled")
	}
	// A cancelled CreateProduct creates nothing.
	create := h.mpcStart(mpcCreate("Never"))
	expect(t, h.mpc("CancelChangeSet", map[string]any{"ChangeSetId": create}), 200, "")
	h.now = h.now.Add(time.Hour)
	if n := h.mpcCount("aws_mpc_entities"); n != 1 {
		t.Fatalf("entities %d", n)
	}
	expect(t, h.mpc("CancelChangeSet", map[string]any{"ChangeSetId": "missing"}), 404, "ResourceNotFoundException")
	expect(t, h.mpc("DescribeChangeSet", map[string]any{"ChangeSetId": "missing"}), 404, "ResourceNotFoundException")
}

func TestMarketplaceCatalogRevisionPinning(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	product := h.mpcProduct("Pinned")
	id := h.mpcStart(mpcUpdate(product+"@1", mpcFullInformation()))
	h.now = h.now.Add(mpcPrepareWindow)
	if h.mpcChangeSet(id)["Status"] != "SUCCEEDED" {
		t.Fatal("pinned latest revision was refused")
	}
	stale := h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcUpdate(product+"@1", map[string]any{"Sku": "x"})}})
	expect(t, stale, 422, "ValidationException")
	if !strings.Contains(stale.raw, product+"@2") {
		t.Fatalf("the stale revision error must name the latest revision: %s", stale.raw)
	}
	for _, bad := range []string{product + "@0", product + "@01", product + "@x"} {
		expect(t, h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcUpdate(bad, map[string]any{"Sku": "x"})}}), 422, "ValidationException")
	}
	expect(t, h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcUpdate("prod-aaaaaaaaaaaaa", map[string]any{"Sku": "x"})}}), 404, "ResourceNotFoundException")
	expect(t, h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcUpdate("other-id", map[string]any{"Sku": "x"})}}), 404, "ResourceNotFoundException")
	expect(t, h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcUpdate("prod-AAAAAAAAAAAAA", map[string]any{"Sku": "x"})}}), 404, "ResourceNotFoundException")
	expect(t, h.mpc("DescribeEntity", map[string]any{"EntityId": "prod-aaaaaaaaaaaaa"}), 404, "ResourceNotFoundException")
	if h.mpcCount("aws_mpc_change_sets") != 2 {
		t.Fatal("refused change sets were stored")
	}
}

func TestMarketplaceCatalogRefusesUnsupportedOrInvalidChangesWithoutSideEffects(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	product := h.mpcProduct("Valid")
	snapshot := h.mpcSnapshot()
	update := func(document map[string]any) map[string]any {
		return map[string]any{"ChangeSet": []any{mpcUpdate(product, document)}}
	}
	withFull := func(key string, value any) map[string]any {
		full := mpcFullInformation()
		full[key] = value
		return update(full)
	}
	release := mpcUpdate(product, map[string]any{})
	release["ChangeType"] = "ReleaseProduct"
	ami := mpcCreate("x")
	ami["Entity"] = map[string]any{"Type": "AmiProduct@1.0"}
	both := mpcCreate("x")
	both["Details"] = `{"ProductTitle":"x"}`
	neither := mpcCreate("x")
	delete(neither, "DetailsDocument")
	trailing := mpcCreate("x")
	delete(trailing, "DetailsDocument")
	trailing["Details"] = `{"ProductTitle":"x"}]`
	array := mpcCreate("x")
	delete(array, "DetailsDocument")
	array["Details"] = `{"a":1} {"b":2}`
	identified := mpcCreate("x")
	identified["Entity"] = map[string]any{"Type": "SaaSProduct@1.0", "Identifier": product}
	extra := mpcCreate("x")
	extra["DetailsDocument"] = map[string]any{"ProductTitle": "x", "ShortDescription": "y"}
	reference := mpcUpdate(product, map[string]any{"ShortDescription": "$create.Entity.Identifier"})
	reference["Details"] = `{"ShortDescription":"$create.Entity.Identifier"}`
	delete(reference, "DetailsDocument")
	noIdentifier := mpcUpdate(product, map[string]any{"Sku": "a"})
	noIdentifier["Entity"] = map[string]any{"Type": "SaaSProduct@1.0"}
	tooManyTags := mpcCreate("x")
	var tags []any
	for i := 0; i <= mpcMaxTags; i++ {
		tags = append(tags, map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"})
	}
	tooManyTags["EntityTags"] = tags
	duplicateTags := mpcCreate("x")
	duplicateTags["EntityTags"] = []any{map[string]any{"Key": "a", "Value": "1"}, map[string]any{"Key": "a", "Value": "2"}}
	fromDetails := func(details string) map[string]any {
		change := mpcCreate("x")
		delete(change, "DetailsDocument")
		change["Details"] = details
		return map[string]any{"ChangeSet": []any{change}}
	}
	cases := map[string]map[string]any{
		"details number range":   fromDetails(`{"ProductTitle":1e999}`),
		"details nested number":  fromDetails(`{"ProductTitle":{"a":[1, 2.5]}}`),
		"details null":           fromDetails(`null`),
		"release":                {"ChangeSet": []any{release}},
		"ami":                    {"ChangeSet": []any{ami}},
		"validate intent":        {"ChangeSet": []any{mpcCreate("x")}, "Intent": "VALIDATE"},
		"details and document":   {"ChangeSet": []any{both}},
		"no details":             {"ChangeSet": []any{neither}},
		"trailing details":       {"ChangeSet": []any{trailing}},
		"two details objects":    {"ChangeSet": []any{array}},
		"create identifier":      {"ChangeSet": []any{identified}},
		"create extra field":     {"ChangeSet": []any{extra}},
		"create long title":      {"ChangeSet": []any{mpcCreate(strings.Repeat("t", 73))}},
		"create control":         {"ChangeSet": []any{mpcCreate("a\x01b")}},
		"reference":              {"ChangeSet": []any{reference}},
		"update no identifier":   {"ChangeSet": []any{noIdentifier}},
		"title 73":               update(map[string]any{"ProductTitle": strings.Repeat("t", 73)}),
		"short 1001":             update(map[string]any{"ShortDescription": strings.Repeat("s", 1001)}),
		"long 5001":              update(map[string]any{"LongDescription": strings.Repeat("l", 5001)}),
		"sku 101":                update(map[string]any{"Sku": strings.Repeat("k", 101)}),
		"support 2001":           update(map[string]any{"SupportDescription": strings.Repeat("s", 2001)}),
		"control 0x1f":           update(map[string]any{"ShortDescription": "a\x1fb"}),
		"control 0x00":           update(map[string]any{"LongDescription": "a\x00b"}),
		"logo http":              update(map[string]any{"LogoUrl": "http://example.com/logo.png"}),
		"logo no tld":            update(map[string]any{"LogoUrl": "https://localhost/logo.png"}),
		"video two":              update(map[string]any{"VideoUrls": []any{"https://example.com/a", "https://example.com/b"}}),
		"video http":             update(map[string]any{"VideoUrls": []any{"http://example.com/a"}}),
		"highlights empty":       update(map[string]any{"Highlights": []any{}}),
		"highlights four":        update(map[string]any{"Highlights": []any{"a", "b", "c", "d"}}),
		"highlight 501":          update(map[string]any{"Highlights": []any{strings.Repeat("h", 501)}}),
		"categories four":        update(map[string]any{"Categories": []any{"a", "b", "c", "d"}}),
		"keywords sixteen":       update(map[string]any{"SearchKeywords": []any{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15", "16"}}),
		"keyword 51":             update(map[string]any{"SearchKeywords": []any{strings.Repeat("k", 51)}}),
		"keyword number":         update(map[string]any{"SearchKeywords": []any{float64(1)}}),
		"resources four":         withFull("AdditionalResources", []any{map[string]any{"Text": "a", "Url": "https://a.com"}, map[string]any{"Text": "a", "Url": "https://a.com"}, map[string]any{"Text": "a", "Url": "https://a.com"}, map[string]any{"Text": "a", "Url": "https://a.com"}}),
		"resource without url":   withFull("AdditionalResources", []any{map[string]any{"Text": "a"}}),
		"resource extra member":  withFull("AdditionalResources", []any{map[string]any{"Text": "a", "Url": "https://a.com", "Type": "Link"}}),
		"resource text blank":    withFull("AdditionalResources", []any{map[string]any{"Text": " ", "Url": "https://a.com"}}),
		"resource text empty":    withFull("AdditionalResources", []any{map[string]any{"Text": "", "Url": "https://a.com"}}),
		"resource url scheme":    withFull("AdditionalResources", []any{map[string]any{"Text": "a", "Url": "ftp://a.com/x"}}),
		"resource url no tld":    withFull("AdditionalResources", []any{map[string]any{"Text": "a", "Url": "https://localhost/x"}}),
		"resource url trailer":   withFull("AdditionalResources", []any{map[string]any{"Text": "a", "Url": "https://a.com/x|y"}}),
		"resource url long":      withFull("AdditionalResources", []any{map[string]any{"Text": "a", "Url": "https://a.com/" + strings.Repeat("x", 2035)}}),
		"create title blank":     {"ChangeSet": []any{mpcCreate(" ")}},
		"create title padded":    {"ChangeSet": []any{mpcCreate(" padded")}},
		"title padded":           update(map[string]any{"ProductTitle": " padded"}),
		"title empty":            update(map[string]any{"ProductTitle": ""}),
		"short padded":           update(map[string]any{"ShortDescription": " x"}),
		"long ideographic space": update(map[string]any{"LongDescription": "\u3000x"}),
		"long newline first":     update(map[string]any{"LongDescription": "\nx"}),
		"support empty":          update(map[string]any{"SupportDescription": ""}),
		"sku empty":              update(map[string]any{"Sku": ""}),
		"sku padded":             update(map[string]any{"Sku": "\tx"}),
		"nested reference":       update(map[string]any{"AdditionalResources": []any{map[string]any{"Text": "$create.Entity.Identifier", "Url": "https://a.com"}}}),
		"details unterminated":   fromDetails(`{"ProductTitle":`),
		"duplicate set tags":     {"ChangeSet": []any{mpcCreate("x")}, "ChangeSetTags": []any{map[string]any{"Key": "a", "Value": "1"}, map[string]any{"Key": "a", "Value": "2"}}},
		"resource text 501":      withFull("AdditionalResources", []any{map[string]any{"Text": strings.Repeat("r", 501), "Url": "https://a.com"}}),
		"associated products":    update(map[string]any{"AssociatedProducts": []any{"prod-aaaaaaaaaaaaa"}}),
		"promotional media":      update(map[string]any{"PromotionalMedia": []any{map[string]any{"Type": "Image", "Url": "https://a.com/x.png", "Title": "x"}}}),
		"trust center":           update(map[string]any{"TrustCenter": map[string]any{"Provider": "Vanta", "Url": "https://trust.example.com"}}),
		"trust center null":      update(map[string]any{"TrustCenter": nil}),
		"unknown field":          update(map[string]any{"Manufacturer": "x"}),
		"title not string":       update(map[string]any{"ProductTitle": float64(3)}),
		"too many entity tags":   {"ChangeSet": []any{tooManyTags}},
		"duplicate entity tags":  {"ChangeSet": []any{duplicateTags}},
		"wrong catalog":          {"ChangeSet": []any{mpcCreate("x")}, "Catalog": "Other"},
		"empty change set":       {"ChangeSet": []any{}},
		"token pattern":          {"ChangeSet": []any{mpcCreate("x")}, "ClientRequestToken": "has space"},
		"change set name symbol": {"ChangeSet": []any{mpcCreate("x")}, "ChangeSetName": "a#b"},
	}
	for name, input := range cases {
		r := h.mpc("StartChangeSet", input)
		if r.status != 422 || r.code() != "ValidationException" {
			t.Fatalf("%s: want 422 ValidationException, got %d %s", name, r.status, r.raw)
		}
		if after := h.mpcSnapshot(); after != snapshot {
			t.Fatalf("%s changed the store", name)
		}
	}
	// The boundary values are accepted.
	ok := h.mpc("StartChangeSet", update(map[string]any{"ProductTitle": strings.Repeat("t", 72), "Sku": strings.Repeat("k", 100), "ShortDescription": "tab\tand\nnewline", "LogoUrl": "https://www.example.com/logo.png", "ChangeName": nil}))
	if ok.status == 200 {
		t.Fatal("a null ChangeName inside the document is an unknown UpdateInformation field")
	}
	expect(t, h.mpc("StartChangeSet", update(map[string]any{"ProductTitle": strings.Repeat("t", 72), "Sku": strings.Repeat("k", 100), "ShortDescription": "tab\tand\nnewline", "LogoUrl": "https://www.example.com/logo.png"})), 200, "")
	// A value that starts with $ but names no change is text, and the published
	// URL patterns admit http resources, spaces in their path and underscores in
	// a logo host.
	h.now = h.now.Add(mpcPrepareWindow)
	dollars := mpcFullInformation()
	dollars["ShortDescription"] = "$5 per month"
	dollars["LogoUrl"] = "https://my_bucket.s3.amazonaws.com/logo.png"
	dollars["AdditionalResources"] = []any{map[string]any{"Text": "$ docs", "Url": "http://example.com/a b"}}
	// A reference is $ChangeName followed by a dot and a path; $Name alone is text.
	dollars["Sku"] = "$Name"
	dollars["Highlights"] = []any{"$Name and no path"}
	accepted := h.mpc("StartChangeSet", update(dollars))
	expect(t, accepted, 200, "")
	h.now = h.now.Add(mpcPrepareWindow)
	if got := h.mpcChangeSet(str(accepted.body["ChangeSetId"])); got["Status"] != "SUCCEEDED" {
		t.Fatalf("dollar text %v", got)
	}
	stored := h.mpc("DescribeEntity", map[string]any{"EntityId": product}).body["DetailsDocument"].(map[string]any)["Description"].(map[string]any)
	if stored["Sku"] != "$Name" || !reflect.DeepEqual(stored["Highlights"], []any{"$Name and no path"}) {
		t.Fatalf("dollar text stored as %v", stored)
	}
	details := mpcCreate("x")
	delete(details, "DetailsDocument")
	details["Details"] = ` {"ProductTitle":"From string"} `
	details["ChangeName"] = "createFromString"
	r := h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{details}})
	expect(t, r, 200, "")
	summary := h.mpcChangeSet(str(r.body["ChangeSetId"]))["ChangeSet"].([]any)[0].(map[string]any)
	if summary["Details"] != ` {"ProductTitle":"From string"} ` || !reflect.DeepEqual(summary["DetailsDocument"], map[string]any{"ProductTitle": "From string"}) || summary["ChangeName"] != "createFromString" {
		t.Fatalf("details echo %v", summary)
	}
}

func TestMarketplaceCatalogRegionAndUnboundOperations(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	r := h.mpcIn("ap-northeast-1", "StartChangeSet", map[string]any{"Catalog": mpcCatalog, "ChangeSet": []any{mpcCreate("Tokyo")}})
	expect(t, r, 422, "ValidationException")
	expect(t, h.mpcIn("ap-northeast-1", "ListEntities", map[string]any{"Catalog": mpcCatalog, "EntityType": "SaaSProduct"}), 422, "ValidationException")
	if h.mpcCount("aws_mpc_change_sets") != 0 {
		t.Fatal("a request for another Region stored a change set")
	}
	if len(h.policy.calls) != 0 {
		t.Fatalf("a request for another Region was authorized: %v", h.policy.calls)
	}
	arn := "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/prod-aaaaaaaaaaaaa"
	for _, req := range []struct{ method, path, body string }{
		{"POST", "/PutResourcePolicy", `{"ResourceArn":"` + arn + `","Policy":"{}"}`},
		{"GET", "/GetResourcePolicy?resourceArn=" + arn, ""},
		{"DELETE", "/DeleteResourcePolicy?resourceArn=" + arn, ""},
	} {
		request := httptest.NewRequest(req.method, req.path, strings.NewReader(req.body))
		sign(request, "aws-marketplace", "us-east-1")
		expect(t, h.do(request), 501, "UnknownOperationException")
	}
	// Other entity types and ownership are refused rather than listed empty.
	expect(t, h.mpc("ListEntities", map[string]any{"EntityType": "AmiProduct"}), 422, "ValidationException")
	expect(t, h.mpc("ListEntities", map[string]any{"EntityType": "SaaSProduct@1.0"}), 422, "ValidationException")
	expect(t, h.mpc("ListEntities", map[string]any{"EntityType": "SaaSProduct", "OwnershipType": "SHARED"}), 422, "ValidationException")
	expect(t, h.mpc("ListEntities", map[string]any{"EntityType": "SaaSProduct", "Catalog": "Other"}), 422, "ValidationException")
	expect(t, h.mpc("DescribeEntity", map[string]any{"EntityId": "prod-aaaaaaaaaaaaa", "Catalog": "Other"}), 422, "ValidationException")
}

func TestMarketplaceCatalogAuthorization(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	product := h.mpcProduct("Guarded")
	entityARN := "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/" + product
	snapshot := h.mpcSnapshot()

	// Exactly the documented actions are checked, in order.
	h.policy.calls = nil
	tagged := mpcUpdate(product, mpcFullInformation())
	tagged["EntityTags"] = []any{map[string]any{"Key": "env", "Value": "dev"}}
	r := h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{tagged}, "ChangeSetTags": []any{map[string]any{"Key": "by", "Value": "test"}}})
	expect(t, r, 200, "")
	setARN := str(r.body["ChangeSetArn"])
	want := []string{
		"simulator-admin aws-marketplace:StartChangeSet " + entityARN,
		"simulator-admin aws-marketplace:DescribeEntity " + entityARN,
		"simulator-admin aws-marketplace:TagResource " + entityARN,
		"simulator-admin aws-marketplace:TagResource " + setARN,
		"simulator-admin aws-marketplace:DescribeChangeSet " + setARN,
		"simulator-admin aws-marketplace:DescribeAgreement *",
		"simulator-admin aws-marketplace:GetAgreementTerms *",
	}
	if !reflect.DeepEqual(h.policy.calls, want) {
		t.Fatalf("authorized %v, want %v", h.policy.calls, want)
	}
	expect(t, h.mpc("CancelChangeSet", map[string]any{"ChangeSetId": str(r.body["ChangeSetId"])}), 200, "")
	h.policy.calls = nil
	r = h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcCreate("Untagged")}})
	expect(t, r, 200, "")
	if len(h.policy.calls) != 4 || !strings.HasPrefix(h.policy.calls[0], "simulator-admin aws-marketplace:StartChangeSet arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/prod-") ||
		h.policy.calls[1] != "simulator-admin aws-marketplace:DescribeChangeSet "+str(r.body["ChangeSetArn"]) ||
		h.policy.calls[2] != "simulator-admin aws-marketplace:DescribeAgreement *" || h.policy.calls[3] != "simulator-admin aws-marketplace:GetAgreementTerms *" {
		t.Fatalf("an untagged CreateProduct checks StartChangeSet on the new entity, DescribeChangeSet and the agreement actions: %v", h.policy.calls)
	}
	expect(t, h.mpc("CancelChangeSet", map[string]any{"ChangeSetId": str(r.body["ChangeSetId"])}), 200, "")
	snapshot = h.mpcSnapshot()

	deny := func(rule string, call func() reply, status int, code string) {
		t.Helper()
		h.policy.deny = map[string]bool{rule: true}
		expect(t, call(), status, code)
		h.policy.deny = map[string]bool{}
		if h.mpcSnapshot() != snapshot {
			t.Fatalf("a request denied by %s changed the store", rule)
		}
	}
	start := func(change map[string]any) func() reply {
		return func() reply { return h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{change}}) }
	}
	deny("aws-marketplace:StartChangeSet "+entityARN, start(mpcUpdate(product, mpcFullInformation())), 403, "AccessDeniedException")
	deny("aws-marketplace:DescribeEntity "+entityARN, start(mpcUpdate(product, mpcFullInformation())), 403, "AccessDeniedException")
	deny("aws-marketplace:StartChangeSet", start(mpcCreate("Denied")), 403, "AccessDeniedException")
	deny("aws-marketplace:TagResource "+entityARN, start(tagged), 403, "AccessDeniedException")
	deny("aws-marketplace:TagResource", func() reply {
		return h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcCreate("x")}, "ChangeSetTags": []any{map[string]any{"Key": "a", "Value": "b"}}})
	}, 403, "AccessDeniedException")
	// Authorization precedes disclosure: a denied caller cannot learn that an entity is missing.
	missing := "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/prod-aaaaaaaaaaaaa"
	deny("aws-marketplace:DescribeEntity "+missing, func() reply { return h.mpc("DescribeEntity", map[string]any{"EntityId": "prod-aaaaaaaaaaaaa"}) }, 403, "AccessDeniedException")
	deny("aws-marketplace:StartChangeSet "+missing, start(mpcUpdate("prod-aaaaaaaaaaaaa", mpcFullInformation())), 403, "AccessDeniedException")
	deny("aws-marketplace:DescribeChangeSet", func() reply { return h.mpc("DescribeChangeSet", map[string]any{"ChangeSetId": "missing"}) }, 403, "AccessDeniedException")
	deny("aws-marketplace:CancelChangeSet", func() reply { return h.mpc("CancelChangeSet", map[string]any{"ChangeSetId": "missing"}) }, 403, "AccessDeniedException")
	deny("aws-marketplace:ListChangeSets *", func() reply { return h.mpc("ListChangeSets", map[string]any{}) }, 403, "AccessDeniedException")
	deny("aws-marketplace:ListEntities *", func() reply { return h.mpc("ListEntities", map[string]any{"EntityType": "SaaSProduct"}) }, 403, "AccessDeniedException")
	deny("aws-marketplace:DescribeEntity arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/*", func() reply { return h.mpc("ListEntities", map[string]any{"EntityType": "SaaSProduct"}) }, 403, "AccessDeniedException")
	for _, action := range []string{"DescribeChangeSet", "DescribeAgreement", "GetAgreementTerms"} {
		deny("aws-marketplace:"+action, start(mpcCreate("Denied")), 403, "AccessDeniedException")
	}
	deny("aws-marketplace:TagResource "+entityARN, func() reply {
		return h.mpc("TagResource", map[string]any{"ResourceArn": entityARN, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}})
	}, 403, "AccessDeniedException")
	deny("aws-marketplace:UntagResource "+entityARN, func() reply {
		return h.mpc("UntagResource", map[string]any{"ResourceArn": entityARN, "TagKeys": []any{"a"}})
	}, 403, "AccessDeniedException")
	deny("aws-marketplace:ListTagsForResource "+missing, func() reply { return h.mpc("ListTagsForResource", map[string]any{"ResourceArn": missing}) }, 403, "AccessDeniedException")
	// A denied read leaves a due change set unsettled: the denied caller changes nothing.
	open := h.mpcStart(mpcCreate("Open"))
	h.now = h.now.Add(mpcPrepareWindow)
	snapshot = h.mpcSnapshot()
	deny("aws-marketplace:DescribeChangeSet", func() reply { return h.mpc("DescribeChangeSet", map[string]any{"ChangeSetId": open}) }, 403, "AccessDeniedException")
	if h.mpcChangeSet(open)["Status"] != "SUCCEEDED" {
		t.Fatal("allowed read should settle")
	}
	// An allow on a different entity does not grant this one, and the real authorizer's implicit deny is refused.
	h.policy.calls = nil
	h.policy.deny = map[string]bool{"aws-marketplace:DescribeEntity " + entityARN: true}
	other := h.mpcProduct("Other")
	expect(t, h.mpc("DescribeEntity", map[string]any{"EntityId": other}), 200, "")
	expect(t, h.mpc("DescribeEntity", map[string]any{"EntityId": product}), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
}

func TestMarketplaceCatalogBatchDescribeEntities(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	a, b := h.mpcProduct("A"), h.mpcProduct("B")
	h.policy.deny["aws-marketplace:DescribeEntity arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/"+b] = true
	r := h.mpc("BatchDescribeEntities", map[string]any{"EntityRequestList": []any{
		map[string]any{"Catalog": mpcCatalog, "EntityId": a}, map[string]any{"Catalog": mpcCatalog, "EntityId": a},
		map[string]any{"Catalog": mpcCatalog, "EntityId": b}, map[string]any{"Catalog": mpcCatalog, "EntityId": "prod-aaaaaaaaaaaaa"},
		map[string]any{"Catalog": "Other", "EntityId": "prod-bbbbbbbbbbbbb"},
	}})
	expect(t, r, 200, "")
	details, failures := r.body["EntityDetails"].(map[string]any), r.body["Errors"].(map[string]any)
	if len(details) != 1 || details[a].(map[string]any)["EntityIdentifier"] != a+"@1" || details[a].(map[string]any)["Details"] != nil {
		t.Fatalf("details %v", details)
	}
	code := func(id string) any { return failures[id].(map[string]any)["ErrorCode"] }
	if len(failures) != 3 || code(b) != "AccessDeniedException" || code("prod-aaaaaaaaaaaaa") != "ResourceNotFoundException" || code("prod-bbbbbbbbbbbbb") != "ValidationException" {
		t.Fatalf("errors %v", failures)
	}
	var list []any
	for i := 0; i < 21; i++ {
		list = append(list, map[string]any{"Catalog": mpcCatalog, "EntityId": a})
	}
	expect(t, h.mpc("BatchDescribeEntities", map[string]any{"EntityRequestList": list}), 422, "ValidationException")
}

func TestMarketplaceCatalogListEntitiesFiltersSortsAndPages(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	var ids []string
	for i := 0; i < 23; i++ {
		ids = append(ids, h.mpcProduct(fmt.Sprintf("Product %02d", i)))
	}
	list := func(input map[string]any) reply {
		input["EntityType"] = "SaaSProduct"
		return h.mpc("ListEntities", input)
	}
	names := func(r reply) []string {
		var out []string
		for _, item := range r.body["EntitySummaryList"].([]any) {
			out = append(out, str(item.(map[string]any)["Name"]))
		}
		return out
	}
	first := list(map[string]any{})
	expect(t, first, 200, "")
	if got := names(first); len(got) != 20 || got[0] != "Product 22" || got[19] != "Product 03" || first.body["NextToken"] == nil {
		t.Fatalf("default page (newest first) %v", got)
	}
	summary := first.body["EntitySummaryList"].([]any)[0].(map[string]any)
	if summary["EntityType"] != "SaaSProduct" || summary["Visibility"] != "Draft" || summary["EntityId"] != ids[22] ||
		!reflect.DeepEqual(summary["SaaSProductSummary"], map[string]any{"ProductTitle": "Product 22", "Visibility": "Draft"}) {
		t.Fatalf("summary %v", summary)
	}
	second := list(map[string]any{"NextToken": first.body["NextToken"]})
	if got := names(second); !reflect.DeepEqual(got, []string{"Product 02", "Product 01", "Product 00"}) || second.body["NextToken"] != nil {
		t.Fatalf("second page %v %v", got, second.body["NextToken"])
	}
	// A token is bound to its request.
	expect(t, list(map[string]any{"NextToken": first.body["NextToken"], "MaxResults": 5}), 422, "ValidationException")
	expect(t, list(map[string]any{"NextToken": "abc"}), 422, "ValidationException")
	expect(t, list(map[string]any{"MaxResults": 51}), 422, "ValidationException")
	// Ascending by title, paged by 10 twice.
	ascending := map[string]any{"EntityTypeSort": map[string]any{"SaaSProductSort": map[string]any{"SortBy": "ProductTitle", "SortOrder": "ASCENDING"}}, "MaxResults": 10}
	page := list(ascending)
	ascending["NextToken"] = page.body["NextToken"]
	page2 := list(ascending)
	if got := names(page2); got[0] != "Product 10" || len(got) != 10 {
		t.Fatalf("ascending second page %v", got)
	}
	byID := list(map[string]any{"Sort": map[string]any{"SortBy": "EntityId", "SortOrder": "ASCENDING"}, "MaxResults": 50})
	var gotIDs []string
	for _, item := range byID.body["EntitySummaryList"].([]any) {
		gotIDs = append(gotIDs, str(item.(map[string]any)["EntityId"]))
	}
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	if !reflect.DeepEqual(gotIDs, sorted) {
		t.Fatalf("sorted by id %v", gotIDs)
	}
	expect(t, list(map[string]any{"EntityTypeSort": map[string]any{"SaaSProductSort": map[string]any{"SortBy": "DeliveryOptionTypes"}}}), 422, "ValidationException")
	expect(t, list(map[string]any{"EntityTypeSort": map[string]any{"AmiProductSort": map[string]any{"SortBy": "EntityId"}}}), 422, "ValidationException")
	filter := func(filters map[string]any) []string {
		return names(list(map[string]any{"EntityTypeFilters": map[string]any{"SaaSProductFilters": filters}, "MaxResults": 50}))
	}
	if got := filter(map[string]any{"ProductTitle": map[string]any{"WildCardValue": "uct 1"}}); len(got) != 10 {
		t.Fatalf("wildcard %v", got)
	}
	if got := filter(map[string]any{"ProductTitle": map[string]any{"ValueList": []any{"Product 05", "Missing"}}}); !reflect.DeepEqual(got, []string{"Product 05"}) {
		t.Fatalf("title values %v", got)
	}
	if got := filter(map[string]any{"EntityId": map[string]any{"ValueList": []any{ids[3], ids[4]}}}); !reflect.DeepEqual(got, []string{"Product 04", "Product 03"}) {
		t.Fatalf("id filter %v", got)
	}
	if got := filter(map[string]any{"Visibility": map[string]any{"ValueList": []any{"Public"}}}); len(got) != 0 {
		t.Fatalf("no product is public %v", got)
	}
	if got := filter(map[string]any{"Visibility": map[string]any{"ValueList": []any{"Draft"}}}); len(got) != 23 {
		t.Fatalf("draft %v", got)
	}
	// Product i was settled at start+(i+1)*window.
	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	after := base.Add(20 * mpcPrepareWindow).Format(mpcTimeFormat)
	before := base.Add(23 * mpcPrepareWindow).Format(mpcTimeFormat)
	if got := filter(map[string]any{"LastModifiedDate": map[string]any{"DateRange": map[string]any{"AfterValue": after, "BeforeValue": before}}}); !reflect.DeepEqual(got, []string{"Product 22", "Product 21", "Product 20", "Product 19"}) {
		t.Fatalf("date range bounds are inclusive: %v", got)
	}
	exact := base.Add(6 * mpcPrepareWindow).Format(mpcTimeFormat)
	if got := filter(map[string]any{"LastModifiedDate": map[string]any{"DateRange": map[string]any{"AfterValue": exact, "BeforeValue": exact}}}); !reflect.DeepEqual(got, []string{"Product 05"}) {
		t.Fatalf("equal inclusive bounds %v", got)
	}
	if got := filter(map[string]any{"LastModifiedDate": map[string]any{"DateRange": map[string]any{"AfterValue": exact}}}); len(got) != 18 {
		t.Fatalf("inclusive lower bound alone %v", got)
	}
	if got := filter(map[string]any{"LastModifiedDate": map[string]any{"DateRange": map[string]any{"BeforeValue": exact}}}); len(got) != 6 {
		t.Fatalf("inclusive upper bound alone %v", got)
	}
	byVisibility := list(map[string]any{"EntityTypeSort": map[string]any{"SaaSProductSort": map[string]any{"SortBy": "Visibility", "SortOrder": "ASCENDING"}}, "MaxResults": 50})
	if got := names(byVisibility); len(got) != 23 || got[0] != "Product 00" || got[22] != "Product 22" {
		t.Fatalf("sorted by visibility, then creation order: %v", got)
	}
	expect(t, list(map[string]any{"FilterList": []any{map[string]any{"Name": "EntityId"}}}), 422, "ValidationException")
	expect(t, list(map[string]any{"EntityTypeFilters": map[string]any{"SaaSProductFilters": map[string]any{"LastModifiedDate": map[string]any{"DateRange": map[string]any{"AfterValue": "2026-02-30T00:00:00Z"}}}}}), 422, "ValidationException")
	expect(t, list(map[string]any{"EntityTypeFilters": map[string]any{"OfferFilters": map[string]any{}}}), 422, "ValidationException")
	if got := names(list(map[string]any{"FilterList": []any{map[string]any{"Name": "EntityId", "ValueList": []any{ids[0]}}}})); !reflect.DeepEqual(got, []string{"Product 00"}) {
		t.Fatalf("FilterList %v", got)
	}
	expect(t, list(map[string]any{"FilterList": []any{map[string]any{"Name": "Visibility", "ValueList": []any{"Draft"}}}}), 422, "ValidationException")
}

func TestMarketplaceCatalogListChangeSetsFiltersAndPages(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	product := h.mpcProduct("Subject")
	var ids []string
	for i := 0; i < 5; i++ {
		r := h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcUpdate(product, mpcFullInformation())}, "ChangeSetName": fmt.Sprintf("update %d", i)})
		expect(t, r, 200, "")
		ids = append(ids, str(r.body["ChangeSetId"]))
		h.now = h.now.Add(mpcPrepareWindow)
	}
	open := h.mpcStart(mpcCreate("Pending"))
	list := func(input map[string]any) reply { return h.mpc("ListChangeSets", input) }
	idsOf := func(r reply) []string {
		var out []string
		for _, item := range r.body["ChangeSetSummaryList"].([]any) {
			out = append(out, str(item.(map[string]any)["ChangeSetId"]))
		}
		return out
	}
	var seen []string
	input := map[string]any{"MaxResults": 2}
	for pages := 0; ; pages++ {
		r := list(input)
		expect(t, r, 200, "")
		seen = append(seen, idsOf(r)...)
		if r.body["NextToken"] == nil {
			break
		}
		input["NextToken"] = r.body["NextToken"]
	}
	if len(seen) != 7 || seen[0] != open || seen[1] != ids[4] {
		t.Fatalf("newest first over pages: %v", seen)
	}
	filter := func(name string, values ...any) []string {
		return idsOf(list(map[string]any{"FilterList": []any{map[string]any{"Name": name, "ValueList": values}}}))
	}
	if got := filter("Status", "PREPARING"); !reflect.DeepEqual(got, []string{open}) {
		t.Fatalf("status %v", got)
	}
	if got := filter("ChangeSetName", "update 1", "update 3"); !reflect.DeepEqual(got, []string{ids[3], ids[1]}) {
		t.Fatalf("names %v", got)
	}
	// An open CreateProduct names no entity yet; the settled one does.
	if got := filter("EntityId", product); len(got) != 6 {
		t.Fatalf("entity filter %v", got)
	}
	start := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	if got := filter("AfterStartTime", start.Add(2*mpcPrepareWindow).Format(mpcTimeFormat)); len(got) != 4 {
		t.Fatalf("after start %v", got)
	}
	if got := filter("BeforeStartTime", start.Add(2*mpcPrepareWindow).Format(mpcTimeFormat)); len(got) != 2 {
		t.Fatalf("before start %v", got)
	}
	if got := filter("BeforeEndTime", start.Add(3*mpcPrepareWindow).Format(mpcTimeFormat)); len(got) != 2 {
		t.Fatalf("before end %v", got)
	}
	if got := filter("AfterEndTime", start.Add(5*mpcPrepareWindow).Format(mpcTimeFormat)); len(got) != 1 {
		t.Fatalf("after end %v", got)
	}
	both := idsOf(list(map[string]any{"FilterList": []any{map[string]any{"Name": "Status", "ValueList": []any{"SUCCEEDED"}}, map[string]any{"Name": "ChangeSetName", "ValueList": []any{"update 0"}}}}))
	if !reflect.DeepEqual(both, []string{ids[0]}) {
		t.Fatalf("filters combine with AND: %v", both)
	}
	ascending := idsOf(list(map[string]any{"Sort": map[string]any{"SortBy": "EndTime", "SortOrder": "ASCENDING"}}))
	if ascending[len(ascending)-1] != open {
		t.Fatalf("an open change set sorts last by end time: %v", ascending)
	}
	for _, bad := range []map[string]any{
		{"FilterList": []any{map[string]any{"Name": "Visibility", "ValueList": []any{"x"}}}},
		{"FilterList": []any{map[string]any{"Name": "Status", "ValueList": []any{"DONE"}}}},
		{"FilterList": []any{map[string]any{"Name": "AfterStartTime", "ValueList": []any{"yesterday"}}}},
		{"FilterList": []any{map[string]any{"Name": "AfterStartTime", "ValueList": []any{"2026-11-06T12:00:00Z", "2026-11-06T12:00:01Z"}}}},
		{"FilterList": []any{map[string]any{"Name": "Status", "ValueList": []any{"FAILED"}}, map[string]any{"Name": "Status", "ValueList": []any{"FAILED"}}}},
		{"Sort": map[string]any{"SortBy": "Name"}},
		{"FilterList": []any{map[string]any{"Name": "Status"}}},
		{"MaxResults": 21},
		{"NextToken": "0123456789abcdef0123456789abcdef"},
	} {
		expect(t, list(bad), 422, "ValidationException")
	}
}

func TestMarketplaceCatalogTags(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	product := h.mpcProduct("Tagged")
	entityARN := "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/" + product
	r := h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcCreate("x")}, "ChangeSetTags": []any{map[string]any{"Key": "by", "Value": "me"}}})
	setARN := str(r.body["ChangeSetArn"])
	tagsOf := func(arn string) []any {
		r := h.mpc("ListTagsForResource", map[string]any{"ResourceArn": arn})
		expect(t, r, 200, "")
		if r.body["ResourceArn"] != arn {
			t.Fatalf("ListTagsForResource %v", r.body)
		}
		return r.body["Tags"].([]any)
	}
	if got := tagsOf(setARN); !reflect.DeepEqual(got, []any{map[string]any{"Key": "by", "Value": "me"}}) {
		t.Fatalf("change set tags %v", got)
	}
	expect(t, h.mpc("TagResource", map[string]any{"ResourceArn": entityARN, "Tags": []any{map[string]any{"Key": "a", "Value": "1"}, map[string]any{"Key": "b", "Value": ""}}}), 200, "")
	expect(t, h.mpc("TagResource", map[string]any{"ResourceArn": entityARN, "Tags": []any{map[string]any{"Key": "a", "Value": "2"}}}), 200, "")
	expect(t, h.mpc("UntagResource", map[string]any{"ResourceArn": entityARN, "TagKeys": []any{"b", "never"}}), 200, "")
	if got := tagsOf(entityARN); !reflect.DeepEqual(got, []any{map[string]any{"Key": "a", "Value": "2"}}) {
		t.Fatalf("entity tags %v", got)
	}
	missing := "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/prod-aaaaaaaaaaaaa"
	expect(t, h.mpc("TagResource", map[string]any{"ResourceArn": missing, "Tags": []any{map[string]any{"Key": "a", "Value": "1"}}}), 404, "ResourceNotFoundException")
	expect(t, h.mpc("ListTagsForResource", map[string]any{"ResourceArn": "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/Offer/offer-1"}), 404, "ResourceNotFoundException")
	expect(t, h.mpc("UntagResource", map[string]any{"ResourceArn": "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/ChangeSet/missing", "TagKeys": []any{"a"}}), 404, "ResourceNotFoundException")
	var many []any
	for i := 0; i < mpcMaxTags; i++ {
		many = append(many, map[string]any{"Key": fmt.Sprintf("k%02d", i), "Value": "v"})
	}
	// 49 new keys plus the existing "a" reach 50; one more is refused without a partial write.
	expect(t, h.mpc("TagResource", map[string]any{"ResourceArn": entityARN, "Tags": many[:49]}), 200, "")
	if len(tagsOf(entityARN)) != mpcMaxTags {
		t.Fatal("50 tags expected")
	}
	expect(t, h.mpc("TagResource", map[string]any{"ResourceArn": entityARN, "Tags": many[49:]}), 422, "ValidationException")
	expect(t, h.mpc("TagResource", map[string]any{"ResourceArn": entityARN, "Tags": append(many, map[string]any{"Key": "z", "Value": "v"})}), 422, "ValidationException")
	expect(t, h.mpc("TagResource", map[string]any{"ResourceArn": entityARN, "Tags": []any{map[string]any{"Key": "d", "Value": "1"}, map[string]any{"Key": "d", "Value": "2"}}}), 422, "ValidationException")
	if len(tagsOf(entityARN)) != mpcMaxTags {
		t.Fatal("a refused tag request wrote tags")
	}
	// EntityTags of a successful change set tag the entity.
	tagged := mpcCreate("Tagged on create")
	tagged["EntityTags"] = []any{map[string]any{"Key": "stage", "Value": "draft"}}
	id := h.mpcStart(tagged)
	h.now = h.now.Add(mpcPrepareWindow)
	identifier := str(h.mpcChangeSet(id)["ChangeSet"].([]any)[0].(map[string]any)["Entity"].(map[string]any)["Identifier"])
	created, _, _ := strings.Cut(identifier, "@")
	if got := tagsOf("arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/" + created); !reflect.DeepEqual(got, []any{map[string]any{"Key": "stage", "Value": "draft"}}) {
		t.Fatalf("entity tags on create %v", got)
	}
}

func TestMarketplaceCatalogRetentionAndQuotas(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	r := h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcCreate("Kept")}, "ChangeSetTags": []any{map[string]any{"Key": "a", "Value": "b"}}})
	expect(t, r, 200, "")
	id, setARN := str(r.body["ChangeSetId"]), str(r.body["ChangeSetArn"])
	h.now = h.now.Add(mpcPrepareWindow + mpcRetention)
	// Exactly 90 days after the end time the change set is still retained.
	if h.mpcChangeSet(id)["Status"] != "SUCCEEDED" {
		t.Fatal("retained change set")
	}
	h.now = h.now.Add(time.Millisecond)
	expect(t, h.mpc("DescribeChangeSet", map[string]any{"ChangeSetId": id}), 404, "ResourceNotFoundException")
	expect(t, h.mpc("ListTagsForResource", map[string]any{"ResourceArn": setARN}), 404, "ResourceNotFoundException")
	if h.mpcCount("aws_mpc_tags") != 0 || h.mpcCount("aws_mpc_change_entities") != 0 || h.mpcCount("aws_mpc_entities") != 1 {
		t.Fatal("retention must delete the change set rows and keep the entity")
	}
	// The documented quota of 250 open change sets.
	for i := 0; i < mpcMaxOpen; i++ {
		h.mpcStart(mpcCreate(""))
	}
	full := h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcCreate("one too many")}})
	expect(t, full, 402, "ServiceQuotaExceededException")
	if h.mpcCount("aws_mpc_change_sets") != mpcMaxOpen {
		t.Fatal("the refused change set was stored")
	}
	// Once they settle the quota is free again, a period later and two periods later.
	h.now = h.now.Add(mpcPrepareWindow)
	h.mpcStart(mpcCreate("after one period"))
	h.now = h.now.Add(2 * mpcPrepareWindow)
	h.mpcStart(mpcCreate("after two periods"))
	if n := h.mpcCount("aws_mpc_entities"); n != mpcMaxOpen+2 {
		t.Fatalf("entities %d", n)
	}
}

func TestMarketplaceCatalogEntityAndRetainedLimits(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	insert := func(n int, query func(i int) string) {
		t.Helper()
		tx, err := h.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			if _, err := tx.Exec(query(i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	insert(mpcMaxEntities-1, func(i int) string {
		return fmt.Sprintf(`INSERT INTO aws_mpc_entities(id,region,type,revision,details,created_ms,modified_ms) VALUES('prod-%013d','us-east-1','SaaSProduct',1,'{"Description":{}}',0,0)`, i)
	})
	// One product fits; a second pending create would exceed 1000.
	h.mpcStart(mpcCreate("last"))
	expect(t, h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcCreate("over")}}), 402, "ServiceQuotaExceededException")
	h.now = h.now.Add(mpcPrepareWindow)
	expect(t, h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcCreate("over")}}), 402, "ServiceQuotaExceededException")
	expect(t, h.mpc("ListChangeSets", map[string]any{}), 200, "")
	if h.mpcCount("aws_mpc_entities") != mpcMaxEntities {
		t.Fatal("entity limit")
	}
	insert(mpcMaxChangeSets-1, func(i int) string {
		return fmt.Sprintf(`INSERT INTO aws_mpc_change_sets(id,region,name,fingerprint,status,changes,start_ms,due_ms,end_ms) VALUES('x%024d','us-east-1','n','f','CANCELLED','[{"ChangeType":"CreateProduct","EntityId":"prod-aaaaaaaaaaaaa"}]',%d,%d,%d)`, i, h.now.UnixMilli(), h.now.UnixMilli(), h.now.UnixMilli())
	})
	product := "prod-0000000000000"
	expect(t, h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcUpdate(product, map[string]any{"Sku": "x"})}}), 402, "ServiceQuotaExceededException")
}

func TestMarketplaceCatalogClientRequestToken(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	input := map[string]any{"ChangeSet": []any{mpcCreate("Once")}, "ClientRequestToken": "token-1"}
	first := h.mpc("StartChangeSet", input)
	expect(t, first, 200, "")
	h.now = h.now.Add(time.Hour)
	again := h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcCreate("Once")}, "ClientRequestToken": "token-1"})
	expect(t, again, 200, "")
	if again.body["ChangeSetId"] != first.body["ChangeSetId"] || h.mpcCount("aws_mpc_change_sets") != 1 || h.mpcCount("aws_mpc_entities") != 1 {
		t.Fatalf("replay %v %v", again.body, first.body)
	}
	expect(t, h.mpc("StartChangeSet", map[string]any{"ChangeSet": []any{mpcCreate("Different")}, "ClientRequestToken": "token-1"}), 422, "ValidationException")
	if h.mpcCount("aws_mpc_change_sets") != 1 {
		t.Fatal("a mismatched replay stored a change set")
	}
}

func TestMarketplaceCatalogConcurrentStartsLockOneEntity(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	h.faults = nil // Requests run at the same time.
	product := h.mpcProduct("Contended")
	var wg sync.WaitGroup
	statuses := make(chan int, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			data, _ := json.Marshal(map[string]any{"Catalog": mpcCatalog, "ChangeSet": []any{mpcUpdate(product, map[string]any{"Sku": fmt.Sprint(i)})}})
			req := httptest.NewRequest("POST", "/StartChangeSet", bytes.NewReader(data))
			sign(req, "aws-marketplace", "us-east-1")
			recorder := httptest.NewRecorder()
			h.engine.ServeHTTP(recorder, req)
			statuses <- recorder.Code
		}(i)
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[200] != 1 || counts[423] != 15 {
		t.Fatalf("concurrent starts %v", counts)
	}
	// Concurrent reads settle the change set exactly once.
	h.now = h.now.Add(mpcPrepareWindow)
	codes := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("GET", "/DescribeEntity?catalog=AWSMarketplace&entityId="+product, nil)
			sign(req, "aws-marketplace", "us-east-1")
			recorder := httptest.NewRecorder()
			h.engine.ServeHTTP(recorder, req)
			codes <- recorder.Code
		}()
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != 200 {
			t.Fatalf("concurrent settlement answered %d", code)
		}
	}
	var revision int
	if err := h.db.QueryRow("SELECT revision FROM aws_mpc_entities WHERE id=?", product).Scan(&revision); err != nil || revision != 1 {
		// The single update lacks the required fields, so it fails and the revision stays 1.
		t.Fatalf("revision %d %v", revision, err)
	}
	var failed int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_mpc_change_sets WHERE status='FAILED'").Scan(&failed); err != nil || failed != 1 {
		t.Fatalf("settled %d %v", failed, err)
	}
}

func TestMarketplaceCatalogDamagedRowsAnswerInternalErrorWithoutChange(t *testing.T) {
	h := newHarness(t, marketplaceCatalog)
	product := h.mpcProduct("Damaged")
	id := h.mpcStart(mpcCreate("open"))
	inject(t, h.db, "UPDATE aws_mpc_entities SET details='not json' WHERE id='"+product+"'")
	expect(t, h.mpc("DescribeEntity", map[string]any{"EntityId": product}), 500, "InternalServiceException")
	expect(t, h.mpc("ListEntities", map[string]any{"EntityType": "SaaSProduct"}), 500, "InternalServiceException")
	inject(t, h.db, "UPDATE aws_mpc_change_sets SET changes='[]' WHERE id='"+id+"'")
	snapshot := h.mpcSnapshot()
	h.now = h.now.Add(mpcPrepareWindow)
	expect(t, h.mpc("DescribeChangeSet", map[string]any{"ChangeSetId": id}), 500, "InternalServiceException")
	expect(t, h.mpc("ListChangeSets", map[string]any{}), 500, "InternalServiceException")
	if h.mpcSnapshot() != snapshot {
		t.Fatal("a failed settlement changed the store")
	}
}

func mpcDirect(t *testing.T, db *sql.DB, clock *time.Time) func(string, map[string]any) (map[string]any, error) {
	cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return *clock },
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
	e, err := New(db, cfg, []*Service{marketplaceCatalog})
	if err != nil {
		t.Fatal(err)
	}
	b := e.bindings[0]
	return func(op string, input map[string]any) (map[string]any, error) {
		return (&request{e: e, b: b, op: b.ops[op], official: b.model.Operations[op], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "us-east-1", input: input}).execute()
	}
}

func TestMarketplaceCatalogRequestsUnderStorageFaults(t *testing.T) {
	type call = func(string, map[string]any) (map[string]any, error)
	must := func(t *testing.T, c call, op string, in map[string]any) map[string]any {
		t.Helper()
		out, err := c(op, in)
		if err != nil {
			t.Fatal(op, err)
		}
		return out
	}
	tag := []any{map[string]any{"Key": "k", "Value": "v"}}
	// prepare stores a settled product with a tag and a due, tagged update.
	prepare := func(t *testing.T, c call, clock *time.Time) (product, open string) {
		created := must(t, c, "StartChangeSet", map[string]any{"Catalog": mpcCatalog, "ChangeSet": []any{mpcCreate("Faulty")}})
		*clock = clock.Add(mpcPrepareWindow)
		described := must(t, c, "DescribeChangeSet", map[string]any{"Catalog": mpcCatalog, "ChangeSetId": created["ChangeSetId"]})
		identifier := str(described["ChangeSet"].([]any)[0].(map[string]any)["Entity"].(map[string]any)["Identifier"])
		product, _, _ = strings.Cut(identifier, "@")
		update := mpcUpdate(product, mpcFullInformation())
		update["EntityTags"] = tag
		opened := must(t, c, "StartChangeSet", map[string]any{"Catalog": mpcCatalog, "ChangeSet": []any{update}, "ChangeSetTags": tag})
		return product, str(opened["ChangeSetId"])
	}
	arn := func(product string) string {
		return "arn:aws:aws-marketplace:us-east-1:000000000000:AWSMarketplace/SaaSProduct/" + product
	}
	cases := []struct {
		name string
		mode faultMode
		due  bool
		op   func(product, open string) (string, map[string]any)
	}{
		{"settle then start", faultAtomic, true, func(product, _ string) (string, map[string]any) {
			return "StartChangeSet", map[string]any{"Catalog": mpcCatalog, "ChangeSet": []any{mpcUpdate(product, map[string]any{"Sku": "x"}), mpcCreate("new")}, "ChangeSetTags": tag, "ClientRequestToken": "t"}
		}},
		{"cancel", faultAtomic, false, func(_, open string) (string, map[string]any) {
			return "CancelChangeSet", map[string]any{"Catalog": mpcCatalog, "ChangeSetId": open}
		}},
		{"tag", faultAtomic, true, func(product, _ string) (string, map[string]any) {
			return "TagResource", map[string]any{"ResourceArn": arn(product), "Tags": tag}
		}},
		{"untag", faultAtomic, true, func(product, _ string) (string, map[string]any) {
			return "UntagResource", map[string]any{"ResourceArn": arn(product), "TagKeys": []any{"k"}}
		}},
		{"describe change set", faultReported, true, func(_, open string) (string, map[string]any) {
			return "DescribeChangeSet", map[string]any{"Catalog": mpcCatalog, "ChangeSetId": open}
		}},
		{"list change sets", faultReported, true, func(string, string) (string, map[string]any) {
			return "ListChangeSets", map[string]any{"Catalog": mpcCatalog, "MaxResults": int64(1)}
		}},
		{"list entities", faultReported, true, func(string, string) (string, map[string]any) {
			return "ListEntities", map[string]any{"Catalog": mpcCatalog, "EntityType": mpcType}
		}},
		{"describe entity", faultReported, true, func(product, _ string) (string, map[string]any) {
			return "DescribeEntity", map[string]any{"Catalog": mpcCatalog, "EntityId": product}
		}},
		{"batch describe", faultReported, true, func(product, _ string) (string, map[string]any) {
			return "BatchDescribeEntities", map[string]any{"EntityRequestList": []any{map[string]any{"Catalog": mpcCatalog, "EntityId": product}}}
		}},
		{"list tags", faultReported, true, func(product, _ string) (string, map[string]any) {
			return "ListTagsForResource", map[string]any{"ResourceArn": arn(product)}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFaultsMode(t, c.mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
				clock := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				call := mpcDirect(t, db, &clock)
				product, open := prepare(t, call, &clock)
				if c.due {
					clock = clock.Add(mpcPrepareWindow)
				}
				op, input := c.op(product, open)
				return func(context.Context) error { _, err := call(op, input); return err }
			})
		})
	}
}
