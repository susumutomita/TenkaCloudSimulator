package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	shieldCF   = "arn:aws:cloudfront::000000000000:distribution/EDFDVBD6EXAMPLE"
	shieldCF2  = "arn:aws:cloudfront::000000000000:distribution/EDFDVBD6OTHER"
	shieldZone = "arn:aws:route53:::hostedzone/Z1ABCDEF"
	shieldALB  = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/web/50dc6c495c0c9188"
)

// shieldHarness binds Shield and Global Accelerator with a native resource
// store that holds exactly the ARNs in known.
func shieldHarness(t *testing.T, known ...string) *harness {
	t.Helper()
	h := newHarness(t, shield, globalAccelerator)
	h.engine.cfg.ShieldResource = func(_ context.Context, _ *sql.Tx, _, arn string) (bool, error) {
		for _, k := range known {
			if k == arn {
				return true, nil
			}
		}
		return false, nil
	}
	return h
}

// shieldVanishing is a harness whose native resource store can lose a
// resource after it was protected.
func shieldVanishing(t *testing.T, known ...string) (*harness, func(arn string)) {
	t.Helper()
	present := map[string]bool{}
	for _, k := range known {
		present[k] = true
	}
	h := newHarness(t, shield, globalAccelerator)
	h.engine.cfg.ShieldResource = func(_ context.Context, _ *sql.Tx, _, arn string) (bool, error) { return present[arn], nil }
	return h, func(arn string) { delete(present, arn) }
}

func (h *harness) shield(op string, input map[string]any) reply {
	h.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	return h.json1("shield", op, input)
}

func (h *harness) subscribe() {
	h.t.Helper()
	expect(h.t, h.shield("CreateSubscription", nil), 200, "")
}

func (h *harness) protect(arn string) string {
	h.t.Helper()
	r := h.shield("CreateProtection", map[string]any{"Name": "p", "ResourceArn": arn})
	expect(h.t, r, 200, "")
	return str(r.body["ProtectionId"])
}

func shieldList(r reply, member string) []any {
	list, _ := r.body[member].([]any)
	return list
}

func TestShieldSubscriptionStateFollowsCreateAndDelete(t *testing.T) {
	h := shieldHarness(t)
	if got := h.shield("GetSubscriptionState", nil); got.body["SubscriptionState"] != "INACTIVE" {
		t.Fatalf("no subscription yet: %v", got.body)
	}
	expect(t, h.shield("DescribeSubscription", nil), 400, "ResourceNotFoundException")
	expect(t, h.shield("CreateProtection", map[string]any{"Name": "p", "ResourceArn": shieldCF}), 400, "ResourceNotFoundException")
	expect(t, h.shield("CreateProtectionGroup", map[string]any{"ProtectionGroupId": "g", "Aggregation": "SUM", "Pattern": "ALL"}), 400, "ResourceNotFoundException")
	for _, op := range []string{"DescribeEmergencyContactSettings", "DescribeDRTAccess", "EnableProactiveEngagement", "DisassociateDRTRole"} {
		expect(t, h.shield(op, nil), 400, "ResourceNotFoundException")
	}
	h.subscribe()
	expect(t, h.shield("CreateSubscription", nil), 400, "ResourceAlreadyExistsException")
	if got := h.shield("GetSubscriptionState", nil); got.body["SubscriptionState"] != "ACTIVE" {
		t.Fatalf("subscribed: %v", got.body)
	}
	sub := h.shield("DescribeSubscription", nil).body["Subscription"].(map[string]any)
	start := h.now.Unix()
	if sub["AutoRenew"] != "ENABLED" || asText(sub["TimeCommitmentInSeconds"]) != "31536000" || asText(sub["StartTime"]) != fmt.Sprint(start) ||
		asText(sub["EndTime"]) != fmt.Sprint(start+31536000) || sub["SubscriptionArn"] == nil || sub["ProactiveEngagementStatus"] != nil {
		t.Fatalf("subscription %v", sub)
	}
	limits := sub["SubscriptionLimits"].(map[string]any)
	types := limits["ProtectionLimits"].(map[string]any)["ProtectedResourceTypeLimits"].([]any)
	if len(types) != 6 || asText(types[0].(map[string]any)["Max"]) != "1000" || len(sub["Limits"].([]any)) != 6 ||
		asText(limits["ProtectionGroupLimits"].(map[string]any)["MaxProtectionGroups"]) != "100" ||
		asText(limits["ProtectionGroupLimits"].(map[string]any)["PatternTypeLimits"].(map[string]any)["ArbitraryPatternLimits"].(map[string]any)["MaxMembers"]) != "1000" {
		t.Fatalf("limits %v", limits)
	}
	expect(t, h.shield("DeleteSubscription", nil), 400, "LockedSubscriptionException")
}

func TestShieldSubscriptionTermControlsAutoRenewAndDeletion(t *testing.T) {
	h := shieldHarness(t, shieldCF)
	h.subscribe()
	h.protect(shieldCF)
	expect(t, h.shield("UpdateSubscription", map[string]any{"AutoRenew": "DISABLED"}), 400, "LockedSubscriptionException")
	expect(t, h.shield("UpdateSubscription", nil), 200, "")
	h.now = h.now.Add(336 * 24 * time.Hour)
	expect(t, h.shield("UpdateSubscription", map[string]any{"AutoRenew": "DISABLED"}), 200, "")
	if got := h.shield("DescribeSubscription", nil).body["Subscription"].(map[string]any); got["AutoRenew"] != "DISABLED" {
		t.Fatalf("auto renew %v", got)
	}
	expect(t, h.shield("DeleteSubscription", nil), 400, "LockedSubscriptionException")
	h.now = h.now.Add(30 * 24 * time.Hour)
	if got := h.shield("GetSubscriptionState", nil); got.body["SubscriptionState"] != "INACTIVE" {
		t.Fatalf("an ended term is inactive: %v", got.body)
	}
	expect(t, h.shield("DescribeSubscription", nil), 400, "ResourceNotFoundException")
	expect(t, h.shield("UpdateSubscription", map[string]any{"AutoRenew": "ENABLED"}), 400, "ResourceNotFoundException")
	expect(t, h.shield("DeleteSubscription", nil), 200, "")
	var rows, subs int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='shield'").Scan(&rows)
	_ = h.db.QueryRow("SELECT count(*) FROM aws_shield_subscription").Scan(&subs)
	if rows != 0 || subs != 0 {
		t.Fatalf("deleting the subscription left %d resources and %d subscription rows", rows, subs)
	}
	expect(t, h.shield("DeleteSubscription", nil), 400, "ResourceNotFoundException")
}

func TestShieldAutoRenewKeepsTheSubscriptionActiveAcrossTerms(t *testing.T) {
	h := shieldHarness(t)
	h.subscribe()
	start := h.now.Unix()
	h.now = h.now.Add(400 * 24 * time.Hour)
	sub := h.shield("DescribeSubscription", nil).body["Subscription"].(map[string]any)
	if asText(sub["StartTime"]) != fmt.Sprint(start+31536000) || asText(sub["EndTime"]) != fmt.Sprint(start+2*31536000) {
		t.Fatalf("renewed term %v", sub)
	}
	expect(t, h.shield("DeleteSubscription", nil), 400, "LockedSubscriptionException")
	// A new subscription replaces an ended one and drops its protections.
	h2 := shieldHarness(t, shieldCF)
	h2.subscribe()
	h2.protect(shieldCF)
	expect(t, h2.shield("DescribeSubscription", nil), 200, "")
	h2.now = h2.now.Add(336 * 24 * time.Hour)
	expect(t, h2.shield("UpdateSubscription", map[string]any{"AutoRenew": "DISABLED"}), 200, "")
	h2.now = h2.now.Add(40 * 24 * time.Hour)
	h2.subscribe()
	if got := shieldList(h2.shield("ListProtections", nil), "Protections"); len(got) != 0 {
		t.Fatalf("a new subscription kept %v", got)
	}
}

func TestShieldProtectionChecksTheResourceAgainstNativeStores(t *testing.T) {
	h := shieldHarness(t, shieldCF, shieldZone, shieldALB)
	h.subscribe()
	// Global Accelerator serves its API only in us-west-2.
	h.engine.cfg.Regions = append(h.engine.cfg.Regions, gaRegion)
	acc := gaIn(h, gaRegion, "CreateAccelerator", map[string]any{"Name": "a", "Enabled": false, "IdempotencyToken": "t"})
	expect(t, acc, 200, "")
	accARN := str(acc.body["Accelerator"].(map[string]any)["AcceleratorArn"])
	for _, arn := range []string{shieldCF, shieldZone, shieldALB, accARN} {
		expect(t, h.shield("CreateProtection", map[string]any{"Name": "p", "ResourceArn": arn}), 200, "")
	}
	refused := []string{
		"arn:aws:s3:::bucket",
		"arn:aws:cloudfront::000000000000:distribution/MISSING",
		"arn:aws:route53:::hostedzone/ZNOSUCH",
		"arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/other/50dc6c495c0c9188",
		"arn:aws:globalaccelerator::000000000000:accelerator/00000000-0000-0000-0000-000000000000",
		"arn:aws:cloudfront::111111111111:distribution/EDFDVBD6EXAMPLE",
		"arn:aws:ec2:us-east-1:000000000000:eip-allocation/eipalloc-0123456789abcdef0",
		"arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/classic",
	}
	for _, arn := range refused {
		expect(t, h.shield("CreateProtection", map[string]any{"Name": "p", "ResourceArn": arn}), 400, "InvalidResourceException")
	}
	if got := shieldList(h.shield("ListProtections", nil), "Protections"); len(got) != 4 {
		t.Fatalf("refused calls stored protections: %v", got)
	}
	expect(t, h.shield("CreateProtection", map[string]any{"Name": "again", "ResourceArn": shieldCF}), 400, "ResourceAlreadyExistsException")
	expect(t, h.shield("CreateProtection", map[string]any{"Name": "bad name!", "ResourceArn": shieldCF2}), 400, "")
}

func TestShieldGlobalAcceleratorMustBeStandard(t *testing.T) {
	h := shieldHarness(t)
	h.subscribe()
	h.engine.cfg.Regions = append(h.engine.cfg.Regions, gaRegion)
	custom := gaIn(h, gaRegion, "CreateCustomRoutingAccelerator", map[string]any{"Name": "c", "Enabled": false, "IdempotencyToken": "t"})
	expect(t, custom, 200, "")
	arn := str(custom.body["Accelerator"].(map[string]any)["AcceleratorArn"])
	expect(t, h.shield("CreateProtection", map[string]any{"Name": "c", "ResourceArn": arn}), 400, "InvalidResourceException")
}

func TestShieldProtectionNeedsTheNativeResourceHook(t *testing.T) {
	h := newHarness(t, shield)
	h.subscribe()
	expect(t, h.shield("CreateProtection", map[string]any{"Name": "p", "ResourceArn": shieldCF}), 400, "InvalidResourceException")
}

func TestShieldDescribeAndDeleteProtection(t *testing.T) {
	h := shieldHarness(t, shieldCF, shieldZone)
	h.subscribe()
	r := h.shield("CreateProtection", map[string]any{"Name": "edge", "ResourceArn": shieldCF, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}})
	expect(t, r, 200, "")
	id := str(r.body["ProtectionId"])
	if len(id) != 36 {
		t.Fatalf("protection id %q", id)
	}
	byID := h.shield("DescribeProtection", map[string]any{"ProtectionId": id}).body["Protection"].(map[string]any)
	byARN := h.shield("DescribeProtection", map[string]any{"ResourceArn": shieldCF}).body["Protection"].(map[string]any)
	want := "arn:aws:shield::000000000000:protection/" + id
	if byID["Id"] != id || byID["Name"] != "edge" || byID["ResourceArn"] != shieldCF || byID["ProtectionArn"] != want || fmt.Sprint(byID) != fmt.Sprint(byARN) {
		t.Fatalf("protection %v / %v", byID, byARN)
	}
	if _, leaked := byID["ProtectionId"]; leaked {
		t.Fatal("ProtectionId is not a Protection member")
	}
	expect(t, h.shield("DescribeProtection", nil), 400, "InvalidParameterException")
	expect(t, h.shield("DescribeProtection", map[string]any{"ProtectionId": id, "ResourceArn": shieldCF}), 400, "InvalidParameterException")
	expect(t, h.shield("DescribeProtection", map[string]any{"ResourceArn": shieldZone}), 400, "ResourceNotFoundException")
	missing := strings.Repeat("a", 36)
	expect(t, h.shield("DescribeProtection", map[string]any{"ProtectionId": missing}), 400, "ResourceNotFoundException")
	expect(t, h.shield("DeleteProtection", map[string]any{"ProtectionId": missing}), 400, "ResourceNotFoundException")
	tags := h.shield("ListTagsForResource", map[string]any{"ResourceARN": want})
	if got := shieldList(tags, "Tags"); len(got) != 1 {
		t.Fatalf("tags %v", tags.body)
	}
	expect(t, h.shield("TagResource", map[string]any{"ResourceARN": want, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 200, "")
	expect(t, h.shield("UntagResource", map[string]any{"ResourceARN": want, "TagKeys": []any{"team"}}), 200, "")
	if got := shieldList(h.shield("ListTagsForResource", map[string]any{"ResourceARN": want}), "Tags"); len(got) != 1 {
		t.Fatalf("tags after change %v", got)
	}
	expect(t, h.shield("DeleteProtection", map[string]any{"ProtectionId": id}), 200, "")
	expect(t, h.shield("DescribeProtection", map[string]any{"ProtectionId": id}), 400, "ResourceNotFoundException")
	h.protect(shieldCF)
}

func TestShieldListProtectionsFiltersAndPages(t *testing.T) {
	h := shieldHarness(t, shieldCF, shieldCF2, shieldZone)
	h.subscribe()
	for i, arn := range []string{shieldCF, shieldCF2, shieldZone} {
		expect(t, h.shield("CreateProtection", map[string]any{"Name": fmt.Sprintf("n%d", i), "ResourceArn": arn}), 200, "")
	}
	if got := shieldList(h.shield("ListProtections", nil), "Protections"); len(got) != 3 {
		t.Fatalf("all protections %v", got)
	}
	var names []string
	token := ""
	for pages := 0; pages < 5; pages++ {
		input := map[string]any{"MaxResults": 2}
		if token != "" {
			input["NextToken"] = token
		}
		page := h.shield("ListProtections", input)
		expect(t, page, 200, "")
		for _, p := range shieldList(page, "Protections") {
			names = append(names, str(p.(map[string]any)["Name"]))
		}
		if token = str(page.body["NextToken"]); token == "" {
			break
		}
	}
	if strings.Join(names, ",") != "n0,n1,n2" {
		t.Fatalf("paged names %v", names)
	}
	filtered := func(filters map[string]any) int {
		return len(shieldList(h.shield("ListProtections", map[string]any{"InclusionFilters": filters}), "Protections"))
	}
	if filtered(map[string]any{"ResourceTypes": []any{"CLOUDFRONT_DISTRIBUTION"}}) != 2 || filtered(map[string]any{"ResourceTypes": []any{"ROUTE_53_HOSTED_ZONE"}}) != 1 ||
		filtered(map[string]any{"ProtectionNames": []any{"n1"}}) != 1 || filtered(map[string]any{"ResourceArns": []any{shieldZone}}) != 1 ||
		filtered(map[string]any{"ResourceTypes": []any{"CLOUDFRONT_DISTRIBUTION"}, "ProtectionNames": []any{"n2"}}) != 0 {
		t.Fatal("inclusion filters")
	}
	first := h.shield("ListProtections", map[string]any{"MaxResults": 1})
	token = str(first.body["NextToken"])
	other := h.shield("ListProtections", map[string]any{"NextToken": token, "InclusionFilters": map[string]any{"ResourceTypes": []any{"ROUTE_53_HOSTED_ZONE"}}})
	expect(t, other, 400, "InvalidPaginationTokenException")
	expect(t, h.shield("ListProtections", map[string]any{"NextToken": "garbage"}), 400, "InvalidPaginationTokenException")
	// The model allows MaxResults 0 and documents no meaning for it: it is read as not sent.
	if got := shieldList(h.shield("ListProtections", map[string]any{"MaxResults": 0}), "Protections"); len(got) != 3 {
		t.Fatalf("MaxResults 0 must give the default page: %v", got)
	}
}

func TestShieldProtectionQuotaIsPerResourceType(t *testing.T) {
	h := shieldHarness(t, shieldCF, shieldALB)
	h.subscribe()
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < shieldResourceQuota; i++ {
		arn := fmt.Sprintf("arn:aws:cloudfront::000000000000:distribution/FILL%04d", i)
		seq, err := nextSeq(tx)
		if err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		err = insertRow(tx, row{Service: "shield", Region: "aws-global", Kind: "protection", ID: id, Name: arn, ARN: "arn:aws:shield::000000000000:protection/" + id, Seq: seq,
			Document: map[string]any{"Id": id, "Name": "f", "ResourceArn": arn}, Tags: map[string]string{}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect(t, h.shield("CreateProtection", map[string]any{"Name": "p", "ResourceArn": shieldCF}), 400, "LimitsExceededException")
	expect(t, h.shield("CreateProtection", map[string]any{"Name": "p", "ResourceArn": shieldALB}), 200, "")
}

func TestShieldProtectionGroupMembersAreComputedFromExistingProtections(t *testing.T) {
	h := shieldHarness(t, shieldCF, shieldCF2, shieldZone)
	h.subscribe()
	group := func(id, pattern string, extra map[string]any) {
		in := map[string]any{"ProtectionGroupId": id, "Aggregation": "SUM", "Pattern": pattern}
		for k, v := range extra {
			in[k] = v
		}
		expect(t, h.shield("CreateProtectionGroup", in), 200, "")
	}
	group("all", "ALL", nil)
	group("cf", "BY_RESOURCE_TYPE", map[string]any{"ResourceType": "CLOUDFRONT_DISTRIBUTION"})
	group("pick", "ARBITRARY", map[string]any{"Members": []any{shieldCF2, shieldZone}})
	members := func(id string) string {
		r := h.shield("ListResourcesInProtectionGroup", map[string]any{"ProtectionGroupId": id})
		expect(t, r, 200, "")
		var out []string
		for _, m := range shieldList(r, "ResourceArns") {
			out = append(out, str(m))
		}
		return strings.Join(out, ",")
	}
	if members("all") != "" || members("cf") != "" || members("pick") != "" {
		t.Fatal("a group has no members before any protection exists")
	}
	h.protect(shieldCF)
	zone := h.protect(shieldZone)
	if members("all") != shieldCF+","+shieldZone || members("cf") != shieldCF || members("pick") != shieldZone {
		t.Fatalf("members all=%s cf=%s pick=%s", members("all"), members("cf"), members("pick"))
	}
	h.protect(shieldCF2)
	if members("pick") != shieldCF2+","+shieldZone || members("cf") != shieldCF+","+shieldCF2 {
		t.Fatalf("after protecting a member: cf=%s pick=%s", members("cf"), members("pick"))
	}
	expect(t, h.shield("DeleteProtection", map[string]any{"ProtectionId": zone}), 200, "")
	if members("pick") != shieldCF2 || members("all") != shieldCF+","+shieldCF2 {
		t.Fatalf("after deleting a protection: pick=%s all=%s", members("pick"), members("all"))
	}
	// The stored description keeps the configured members, not the computed ones.
	described := h.shield("DescribeProtectionGroup", map[string]any{"ProtectionGroupId": "pick"}).body["ProtectionGroup"].(map[string]any)
	if len(described["Members"].([]any)) != 2 || described["ProtectionGroupArn"] != "arn:aws:shield::000000000000:protection-group/pick" {
		t.Fatalf("description %v", described)
	}
	page := h.shield("ListResourcesInProtectionGroup", map[string]any{"ProtectionGroupId": "all", "MaxResults": 1})
	if len(shieldList(page, "ResourceArns")) != 1 || str(page.body["NextToken"]) == "" {
		t.Fatalf("members page %v", page.body)
	}
	next := h.shield("ListResourcesInProtectionGroup", map[string]any{"ProtectionGroupId": "all", "MaxResults": 1, "NextToken": page.body["NextToken"]})
	if got := shieldList(next, "ResourceArns"); len(got) != 1 || got[0] == shieldList(page, "ResourceArns")[0] || str(next.body["NextToken"]) != "" {
		t.Fatalf("second members page %v", next.body)
	}
	expect(t, h.shield("ListResourcesInProtectionGroup", map[string]any{"ProtectionGroupId": "cf", "NextToken": page.body["NextToken"]}), 400, "InvalidPaginationTokenException")
	expect(t, h.shield("ListResourcesInProtectionGroup", map[string]any{"ProtectionGroupId": "none"}), 400, "ResourceNotFoundException")
}

func TestShieldProtectionGroupsValidateUpdateListAndDelete(t *testing.T) {
	h := shieldHarness(t, shieldCF)
	h.subscribe()
	h.protect(shieldCF)
	create := func(in map[string]any) reply {
		in["ProtectionGroupId"] = "g"
		in["Aggregation"] = "MAX"
		return h.shield("CreateProtectionGroup", in)
	}
	expect(t, create(map[string]any{"Pattern": "ARBITRARY"}), 400, "InvalidParameterException")
	expect(t, create(map[string]any{"Pattern": "ALL", "Members": []any{shieldCF}}), 400, "InvalidParameterException")
	expect(t, create(map[string]any{"Pattern": "ARBITRARY", "Members": []any{"arn:aws:s3:::bucket"}}), 400, "InvalidParameterException")
	expect(t, create(map[string]any{"Pattern": "ARBITRARY", "Members": []any{shieldCF, shieldCF}}), 400, "InvalidParameterException")
	expect(t, create(map[string]any{"Pattern": "ARBITRARY", "Members": []any{"arn:aws:cloudfront::111111111111:distribution/X"}}), 400, "InvalidParameterException")
	var rows int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='protectionGroup'").Scan(&rows)
	if rows != 0 {
		t.Fatalf("refused groups stored %d rows", rows)
	}
	expect(t, create(map[string]any{"Pattern": "ARBITRARY", "Members": []any{shieldCF}, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 200, "")
	expect(t, create(map[string]any{"Pattern": "ALL"}), 400, "ResourceAlreadyExistsException")
	expect(t, h.shield("CreateProtectionGroup", map[string]any{"ProtectionGroupId": "other", "Aggregation": "SUM", "Pattern": "BY_RESOURCE_TYPE", "ResourceType": "GLOBAL_ACCELERATOR"}), 200, "")

	update := func(in map[string]any) reply {
		in["ProtectionGroupId"] = "g"
		return h.shield("UpdateProtectionGroup", in)
	}
	expect(t, update(map[string]any{"Aggregation": "SUM", "Pattern": "ALL", "Members": []any{shieldCF}}), 400, "InvalidParameterException")
	expect(t, update(map[string]any{"Aggregation": "SUM", "Pattern": "ARBITRARY", "Members": []any{"junk"}}), 400, "InvalidParameterException")
	expect(t, update(map[string]any{"Aggregation": "SUM", "Pattern": "BY_RESOURCE_TYPE", "ResourceType": "CLOUDFRONT_DISTRIBUTION"}), 200, "")
	got := h.shield("DescribeProtectionGroup", map[string]any{"ProtectionGroupId": "g"}).body["ProtectionGroup"].(map[string]any)
	if got["Aggregation"] != "SUM" || got["Pattern"] != "BY_RESOURCE_TYPE" || got["ResourceType"] != "CLOUDFRONT_DISTRIBUTION" || len(got["Members"].([]any)) != 0 {
		t.Fatalf("updated group %v", got)
	}
	expect(t, update(map[string]any{"Aggregation": "SUM", "Pattern": "ALL"}), 200, "")
	got = h.shield("DescribeProtectionGroup", map[string]any{"ProtectionGroupId": "g"}).body["ProtectionGroup"].(map[string]any)
	if _, stale := got["ResourceType"]; stale {
		t.Fatalf("an update must drop the member that the new pattern forbids: %v", got)
	}
	if tags := shieldList(h.shield("ListTagsForResource", map[string]any{"ResourceARN": got["ProtectionGroupArn"]}), "Tags"); len(tags) != 1 {
		t.Fatalf("an update must keep tags: %v", tags)
	}
	expect(t, h.shield("UpdateProtectionGroup", map[string]any{"ProtectionGroupId": "none", "Aggregation": "SUM", "Pattern": "ALL"}), 400, "ResourceNotFoundException")

	filtered := func(filters map[string]any) int {
		return len(shieldList(h.shield("ListProtectionGroups", map[string]any{"InclusionFilters": filters}), "ProtectionGroups"))
	}
	if len(shieldList(h.shield("ListProtectionGroups", nil), "ProtectionGroups")) != 2 || filtered(map[string]any{"ProtectionGroupIds": []any{"g"}}) != 1 ||
		filtered(map[string]any{"Patterns": []any{"BY_RESOURCE_TYPE"}}) != 1 || filtered(map[string]any{"Aggregations": []any{"SUM"}}) != 2 ||
		filtered(map[string]any{"ResourceTypes": []any{"GLOBAL_ACCELERATOR"}}) != 1 || filtered(map[string]any{"Patterns": []any{"ARBITRARY"}}) != 0 {
		t.Fatal("protection group filters")
	}
	page := h.shield("ListProtectionGroups", map[string]any{"MaxResults": 1})
	if len(shieldList(page, "ProtectionGroups")) != 1 || str(page.body["NextToken"]) == "" {
		t.Fatalf("groups page %v", page.body)
	}
	expect(t, h.shield("DeleteProtectionGroup", map[string]any{"ProtectionGroupId": "g"}), 200, "")
	expect(t, h.shield("DeleteProtectionGroup", map[string]any{"ProtectionGroupId": "g"}), 400, "ResourceNotFoundException")
	expect(t, h.shield("DescribeProtectionGroup", map[string]any{"ProtectionGroupId": "g"}), 400, "ResourceNotFoundException")
}

func TestShieldProtectionGroupLimits(t *testing.T) {
	h := shieldHarness(t)
	h.subscribe()
	members := make([]any, shieldMemberLimit+1)
	for i := range members {
		members[i] = fmt.Sprintf("arn:aws:cloudfront::000000000000:distribution/M%d", i)
	}
	expect(t, h.shield("CreateProtectionGroup", map[string]any{"ProtectionGroupId": "big", "Aggregation": "SUM", "Pattern": "ARBITRARY", "Members": members}), 400, "")
	for i := 0; i < shieldGroupQuota; i++ {
		expect(t, h.shield("CreateProtectionGroup", map[string]any{"ProtectionGroupId": fmt.Sprintf("g%d", i), "Aggregation": "SUM", "Pattern": "ALL"}), 200, "")
	}
	expect(t, h.shield("CreateProtectionGroup", map[string]any{"ProtectionGroupId": "extra", "Aggregation": "SUM", "Pattern": "ALL"}), 400, "LimitsExceededException")
}

func TestShieldGroupMemberCountIsBounded(t *testing.T) {
	h := shieldHarness(t)
	h.subscribe()
	var members []any
	for i := 0; i <= shieldMemberLimit; i++ {
		members = append(members, fmt.Sprintf("arn:aws:cloudfront::000000000000:distribution/M%d", i))
	}
	r := h.shield("UpdateProtectionGroup", map[string]any{"ProtectionGroupId": "g", "Aggregation": "SUM", "Pattern": "ARBITRARY", "Members": members})
	if r.status != 400 {
		t.Fatalf("more than 10000 members: %d %s", r.status, r.raw)
	}
}

// An ARBITRARY group may list exactly the documented number of Members, and
// one more is refused, on create and on update. UpdateProtectionGroup does
// not model LimitsExceededException, so it answers InvalidParameterException.
func TestShieldProtectionGroupMemberLimitIsInclusive(t *testing.T) {
	h := shieldHarness(t)
	h.subscribe()
	members := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = fmt.Sprintf("arn:aws:cloudfront::000000000000:distribution/M%d", i)
		}
		return out
	}
	group := func(op, id string, n int) reply {
		return h.shield(op, map[string]any{"ProtectionGroupId": id, "Aggregation": "SUM", "Pattern": "ARBITRARY", "Members": members(n)})
	}
	over := group("CreateProtectionGroup", "over", shieldMemberLimit+1)
	expect(t, over, 400, "LimitsExceededException")
	if !strings.Contains(over.raw, "at most 1000 members") {
		t.Fatalf("over the limit: %s", over.raw)
	}
	expect(t, group("CreateProtectionGroup", "full", shieldMemberLimit), 200, "")
	expect(t, group("UpdateProtectionGroup", "full", shieldMemberLimit+1), 400, "InvalidParameterException")
	expect(t, group("UpdateProtectionGroup", "full", shieldMemberLimit), 200, "")
	expect(t, h.shield("DescribeProtectionGroup", map[string]any{"ProtectionGroupId": "over"}), 400, "ResourceNotFoundException")
}

// CreateProtection, CreateProtectionGroup, ListProtections and
// ListProtectionGroups name no resource type in the service authorization
// reference, so each is authorized once on "*" and never on a protection or
// protection group ARN.
func TestShieldCreateAndListAreAuthorizedOnEveryResource(t *testing.T) {
	h := shieldHarness(t, shieldCF)
	h.subscribe()
	for _, c := range []struct {
		op string
		in map[string]any
	}{
		{"CreateProtection", map[string]any{"Name": "edge", "ResourceArn": shieldCF}},
		{"ListProtections", nil},
		{"CreateProtectionGroup", map[string]any{"ProtectionGroupId": "g", "Aggregation": "SUM", "Pattern": "ALL"}},
		{"ListProtectionGroups", nil},
	} {
		h.policy.calls = nil
		expect(t, h.shield(c.op, c.in), 200, "")
		if want := "simulator-admin shield:" + c.op + " *"; len(h.policy.calls) != 1 || h.policy.calls[0] != want {
			t.Fatalf("%s must be authorized once on *, got %v", c.op, h.policy.calls)
		}
	}
}

func TestShieldNoAttackEverHappens(t *testing.T) {
	h := shieldHarness(t)
	list := h.shield("ListAttacks", nil)
	expect(t, list, 200, "")
	if got := shieldList(list, "AttackSummaries"); got == nil || len(got) != 0 || list.body["NextToken"] != nil {
		t.Fatalf("attacks %v", list.body)
	}
	window := map[string]any{"FromInclusive": 1000, "ToExclusive": 2000}
	expect(t, h.shield("ListAttacks", map[string]any{"StartTime": window, "EndTime": window, "ResourceArns": []any{shieldCF}, "MaxResults": 5}), 200, "")
	expect(t, h.shield("ListAttacks", map[string]any{"StartTime": map[string]any{"FromInclusive": 2000, "ToExclusive": 1000}}), 400, "InvalidParameterException")
	expect(t, h.shield("ListAttacks", map[string]any{"NextToken": "x"}), 400, "InvalidParameterException")
	expect(t, h.shield("DescribeAttack", map[string]any{"AttackId": "a1b2"}), 400, "AccessDeniedException")
	stats := h.shield("DescribeAttackStatistics", nil)
	expect(t, stats, 200, "")
	rng := stats.body["TimeRange"].(map[string]any)
	if asText(rng["FromInclusive"]) != fmt.Sprint(time.Date(2025, 11, 6, 0, 0, 0, 0, time.UTC).Unix()) || asText(rng["ToExclusive"]) != fmt.Sprint(time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC).Unix()) {
		t.Fatalf("time range %v", rng)
	}
	items := stats.body["DataItems"].([]any)
	if len(items) != 1 || asText(items[0].(map[string]any)["AttackCount"]) != "0" || items[0].(map[string]any)["AttackVolume"] != nil {
		t.Fatalf("data items %v", items)
	}
}

func TestShieldResponseTeamAccessIsStoredNotUsed(t *testing.T) {
	h := shieldHarness(t)
	h.subscribe()
	role := "arn:aws:iam::000000000000:role/drt"
	access := func() map[string]any {
		r := h.shield("DescribeDRTAccess", nil)
		expect(t, r, 200, "")
		return r.body
	}
	if got := access(); got["RoleArn"] != nil || len(got["LogBucketList"].([]any)) != 0 {
		t.Fatalf("empty access %v", got)
	}
	expect(t, h.shield("AssociateDRTLogBucket", map[string]any{"LogBucket": "logs-1"}), 400, "NoAssociatedRoleException")
	expect(t, h.shield("DisassociateDRTRole", nil), 400, "InvalidOperationException")
	expect(t, h.shield("AssociateDRTRole", map[string]any{"RoleArn": role}), 200, "")
	expect(t, h.shield("AssociateDRTRole", map[string]any{"RoleArn": role + "2"}), 200, "")
	expect(t, h.shield("AssociateDRTLogBucket", map[string]any{"LogBucket": "logs-1"}), 200, "")
	expect(t, h.shield("AssociateDRTLogBucket", map[string]any{"LogBucket": "logs-1"}), 400, "InvalidOperationException")
	if got := access(); got["RoleArn"] != role+"2" || fmt.Sprint(got["LogBucketList"]) != "[logs-1]" {
		t.Fatalf("access %v", got)
	}
	for i := 2; i <= shieldBucketLimit; i++ {
		expect(t, h.shield("AssociateDRTLogBucket", map[string]any{"LogBucket": fmt.Sprintf("logs-%d", i)}), 200, "")
	}
	expect(t, h.shield("AssociateDRTLogBucket", map[string]any{"LogBucket": "logs-11"}), 400, "LimitsExceededException")
	expect(t, h.shield("DisassociateDRTLogBucket", map[string]any{"LogBucket": "logs-3"}), 200, "")
	expect(t, h.shield("DisassociateDRTLogBucket", map[string]any{"LogBucket": "logs-3"}), 400, "ResourceNotFoundException")
	if got := access()["LogBucketList"].([]any); len(got) != 9 {
		t.Fatalf("buckets %v", got)
	}
	expect(t, h.shield("DisassociateDRTRole", nil), 200, "")
	if got := access(); got["RoleArn"] != nil {
		t.Fatalf("role after disassociation %v", got)
	}
	expect(t, h.shield("AssociateDRTRole", map[string]any{"RoleArn": "not-an-arn"}), 400, "")
}

func TestShieldProactiveEngagementKeepsContactsAndStatus(t *testing.T) {
	h := shieldHarness(t)
	h.subscribe()
	phone := map[string]any{"EmailAddress": "ops@example.com", "PhoneNumber": "+15550100", "ContactNotes": "night shift"}
	mail := map[string]any{"EmailAddress": "mail@example.com"}
	status := func() any {
		return h.shield("DescribeSubscription", nil).body["Subscription"].(map[string]any)["ProactiveEngagementStatus"]
	}
	if got := h.shield("DescribeEmergencyContactSettings", nil); len(shieldList(got, "EmergencyContactList")) != 0 || got.body["EmergencyContactList"] == nil {
		t.Fatalf("no contacts yet: %v", got.body)
	}
	expect(t, h.shield("EnableProactiveEngagement", nil), 400, "InvalidOperationException")
	expect(t, h.shield("DisableProactiveEngagement", nil), 400, "InvalidOperationException")
	expect(t, h.shield("AssociateProactiveEngagementDetails", map[string]any{"EmergencyContactList": []any{mail}}), 400, "InvalidParameterException")
	expect(t, h.shield("AssociateProactiveEngagementDetails", map[string]any{"EmergencyContactList": []any{}}), 400, "InvalidParameterException")
	if status() != nil {
		t.Fatal("refused calls must not set a status")
	}
	expect(t, h.shield("UpdateEmergencyContactSettings", map[string]any{"EmergencyContactList": []any{mail}}), 200, "")
	expect(t, h.shield("AssociateProactiveEngagementDetails", map[string]any{"EmergencyContactList": []any{phone, mail}}), 200, "")
	if status() != "ENABLED" {
		t.Fatalf("status %v", status())
	}
	got := shieldList(h.shield("DescribeEmergencyContactSettings", nil), "EmergencyContactList")
	if len(got) != 2 || got[0].(map[string]any)["PhoneNumber"] != "+15550100" || got[0].(map[string]any)["ContactNotes"] != "night shift" {
		t.Fatalf("contacts %v", got)
	}
	expect(t, h.shield("EnableProactiveEngagement", nil), 400, "InvalidOperationException")
	expect(t, h.shield("UpdateEmergencyContactSettings", map[string]any{"EmergencyContactList": []any{mail}}), 400, "InvalidParameterException")
	expect(t, h.shield("DisableProactiveEngagement", nil), 200, "")
	if status() != "DISABLED" {
		t.Fatalf("status %v", status())
	}
	expect(t, h.shield("DisableProactiveEngagement", nil), 400, "InvalidOperationException")
	expect(t, h.shield("UpdateEmergencyContactSettings", map[string]any{"EmergencyContactList": []any{mail}}), 200, "")
	expect(t, h.shield("EnableProactiveEngagement", nil), 400, "InvalidOperationException")
	expect(t, h.shield("UpdateEmergencyContactSettings", map[string]any{"EmergencyContactList": []any{}}), 200, "")
	if got := h.shield("DescribeEmergencyContactSettings", nil); got.body["EmergencyContactList"] == nil || len(shieldList(got, "EmergencyContactList")) != 0 {
		t.Fatalf("emptied contacts %v", got.body)
	}
	expect(t, h.shield("UpdateEmergencyContactSettings", map[string]any{"EmergencyContactList": []any{phone}}), 200, "")
	expect(t, h.shield("EnableProactiveEngagement", nil), 200, "")
	expect(t, h.shield("UpdateEmergencyContactSettings", map[string]any{"EmergencyContactList": make([]any, 11)}), 400, "")
}

func TestShieldRefusesWhatNeedsHealthChecksOrWebACLs(t *testing.T) {
	h := shieldHarness(t, shieldCF)
	h.subscribe()
	id := h.protect(shieldCF)
	hc := "arn:aws:route53:::healthcheck/" + strings.Repeat("a", 36)
	for op, in := range map[string]map[string]any{
		"AssociateHealthCheck":                     {"ProtectionId": id, "HealthCheckArn": hc},
		"DisassociateHealthCheck":                  {"ProtectionId": id, "HealthCheckArn": hc},
		"EnableApplicationLayerAutomaticResponse":  {"ResourceArn": shieldCF, "Action": map[string]any{"Block": map[string]any{}}},
		"UpdateApplicationLayerAutomaticResponse":  {"ResourceArn": shieldCF, "Action": map[string]any{"Block": map[string]any{}}},
		"DisableApplicationLayerAutomaticResponse": {"ResourceArn": shieldCF},
	} {
		expect(t, h.shield(op, in), 501, "UnknownOperationException")
	}
	if got := h.shield("DescribeProtection", map[string]any{"ProtectionId": id}).body["Protection"].(map[string]any); len(got["HealthCheckIds"].([]any)) != 0 {
		t.Fatalf("health checks %v", got)
	}
}

func TestShieldAuthorizationPrecedesLookupAndMutation(t *testing.T) {
	h := shieldHarness(t, shieldCF)
	h.policy.deny["shield:CreateSubscription"] = true
	expect(t, h.shield("CreateSubscription", nil), 403, "AccessDeniedException")
	delete(h.policy.deny, "shield:CreateSubscription")
	h.subscribe()
	id := h.protect(shieldCF)
	h.shield("CreateProtectionGroup", map[string]any{"ProtectionGroupId": "g", "Aggregation": "SUM", "Pattern": "ALL"})
	count := func() int {
		var n int
		_ = h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&n)
		return n
	}
	before := count()
	missing := strings.Repeat("b", 36)
	for _, c := range []struct {
		op string
		in map[string]any
	}{
		{"CreateProtection", map[string]any{"Name": "x", "ResourceArn": shieldCF2}},
		{"DescribeProtection", map[string]any{"ProtectionId": missing}},
		{"DescribeProtection", map[string]any{"ResourceArn": shieldCF}},
		{"DeleteProtection", map[string]any{"ProtectionId": id}},
		{"ListProtections", nil},
		{"CreateProtectionGroup", map[string]any{"ProtectionGroupId": "h", "Aggregation": "SUM", "Pattern": "ALL"}},
		{"UpdateProtectionGroup", map[string]any{"ProtectionGroupId": "nope", "Aggregation": "SUM", "Pattern": "ALL"}},
		{"DescribeProtectionGroup", map[string]any{"ProtectionGroupId": "nope"}},
		{"DeleteProtectionGroup", map[string]any{"ProtectionGroupId": "g"}},
		{"ListProtectionGroups", nil},
		{"ListResourcesInProtectionGroup", map[string]any{"ProtectionGroupId": "nope"}},
		{"DescribeSubscription", nil}, {"GetSubscriptionState", nil}, {"UpdateSubscription", map[string]any{"AutoRenew": "DISABLED"}},
		{"DeleteSubscription", nil}, {"ListAttacks", nil}, {"DescribeAttack", map[string]any{"AttackId": "x"}}, {"DescribeAttackStatistics", nil},
		{"AssociateDRTRole", map[string]any{"RoleArn": "arn:aws:iam::000000000000:role/r"}}, {"DisassociateDRTRole", nil},
		{"AssociateDRTLogBucket", map[string]any{"LogBucket": "logs"}}, {"DisassociateDRTLogBucket", map[string]any{"LogBucket": "logs"}}, {"DescribeDRTAccess", nil},
		{"AssociateProactiveEngagementDetails", map[string]any{"EmergencyContactList": []any{map[string]any{"EmailAddress": "a@b.c", "PhoneNumber": "+15550100"}}}},
		{"EnableProactiveEngagement", nil}, {"DisableProactiveEngagement", nil}, {"DescribeEmergencyContactSettings", nil},
		{"UpdateEmergencyContactSettings", map[string]any{"EmergencyContactList": []any{}}},
	} {
		h.policy.deny["shield:"+c.op] = true
		expect(t, h.shield(c.op, c.in), 403, "AccessDeniedException")
		delete(h.policy.deny, "shield:"+c.op)
	}
	if count() != before {
		t.Fatalf("denied calls changed state: %d rows, was %d", count(), before)
	}
	var contacts, role string
	_ = h.db.QueryRow("SELECT contacts, drt_role FROM aws_shield_subscription").Scan(&contacts, &role)
	if contacts != "[]" || role != "" {
		t.Fatalf("denied calls changed settings: %s %s", contacts, role)
	}
	if got := h.shield("DescribeSubscription", nil).body["Subscription"].(map[string]any); got["ProactiveEngagementStatus"] != nil || got["AutoRenew"] != "ENABLED" {
		t.Fatalf("denied calls changed the subscription: %v", got)
	}
}

func TestShieldStartUpStoresNoRow(t *testing.T) {
	h := shieldHarness(t)
	var rows int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows)
	var subs int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_shield_subscription").Scan(&subs)
	if rows != 0 || subs != 0 {
		t.Fatalf("start-up stored %d resources and %d subscriptions", rows, subs)
	}
}

func TestShieldDamagedStateIsReportedWithoutChange(t *testing.T) {
	h := shieldHarness(t, shieldCF)
	h.subscribe()
	for _, column := range []string{"contacts", "drt_buckets"} {
		inject(t, h.db, "UPDATE aws_shield_subscription SET "+column+"='not json'")
		r := h.shield("DescribeSubscription", nil)
		if r.status != 500 {
			t.Fatalf("damaged %s: %d %s", column, r.status, r.raw)
		}
		inject(t, h.db, "UPDATE aws_shield_subscription SET "+column+"='[]'")
	}
	expect(t, h.shield("DescribeSubscription", nil), 200, "")
}

// shieldFaultCase is one operation run on a fresh database whose driver fails
// a different storage call each time.
type shieldFaultCase struct {
	name    string
	mode    faultMode
	prepare func(h *harness)
	op      string
	input   map[string]any
}

func TestShieldOperationsReportStorageFaultsWithoutPartialWrites(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	mail := map[string]any{"PhoneNumber": "+15550100", "EmailAddress": "a@b.c"}
	subscribed := func(h *harness) { h.subscribe() }
	protected := func(h *harness) {
		h.subscribe()
		h.protect(shieldCF)
		expect(h.t, h.shield("CreateProtectionGroup", map[string]any{"ProtectionGroupId": "g", "Aggregation": "SUM", "Pattern": "ALL"}), 200, "")
	}
	protectedID := func(h *harness) string {
		return str(h.shield("ListProtections", nil).body["Protections"].([]any)[0].(map[string]any)["Id"])
	}
	ended := func(h *harness) {
		protected(h)
		h.now = now.Add(2 * shieldTerm * time.Second)
		inject(h.t, h.db, "UPDATE aws_shield_subscription SET auto_renew='DISABLED'")
	}
	lastMonth := func(h *harness) {
		h.subscribe()
		h.now = now.Add(340 * 24 * time.Hour)
	}
	withRole := func(h *harness) {
		h.subscribe()
		expect(h.t, h.shield("AssociateDRTRole", map[string]any{"RoleArn": "arn:aws:iam::000000000000:role/r"}), 200, "")
		expect(h.t, h.shield("AssociateDRTLogBucket", map[string]any{"LogBucket": "logs"}), 200, "")
	}
	cases := []shieldFaultCase{
		{"CreateSubscription", faultAtomic, nil, "CreateSubscription", nil},
		{"CreateProtection", faultAtomic, subscribed, "CreateProtection", map[string]any{"Name": "p", "ResourceArn": shieldCF}},
		{"CreateProtectionGroup", faultAtomic, subscribed, "CreateProtectionGroup", map[string]any{"ProtectionGroupId": "g", "Aggregation": "SUM", "Pattern": "ALL"}},
		{"UpdateProtectionGroup", faultAtomic, protected, "UpdateProtectionGroup", map[string]any{"ProtectionGroupId": "g", "Aggregation": "MAX", "Pattern": "ALL"}},
		{"DeleteProtection", faultAtomic, protected, "DeleteProtection", nil},
		{"DeleteProtectionGroup", faultAtomic, protected, "DeleteProtectionGroup", map[string]any{"ProtectionGroupId": "g"}},
		{"UpdateSubscription", faultAtomic, lastMonth, "UpdateSubscription", map[string]any{"AutoRenew": "DISABLED"}},
		{"DeleteSubscription", faultAtomic, ended, "DeleteSubscription", nil},
		{"AssociateProactiveEngagementDetails", faultAtomic, subscribed, "AssociateProactiveEngagementDetails", map[string]any{"EmergencyContactList": []any{mail}}},
		{"DisassociateDRTLogBucket", faultAtomic, withRole, "DisassociateDRTLogBucket", map[string]any{"LogBucket": "logs"}},
		{"DescribeSubscription", faultReported, subscribed, "DescribeSubscription", nil},
		{"GetSubscriptionState", faultReported, subscribed, "GetSubscriptionState", nil},
		{"DescribeProtection", faultReported, protected, "DescribeProtection", map[string]any{"ResourceArn": shieldCF}},
		{"ListProtections", faultReported, protected, "ListProtections", nil},
		{"ListProtectionGroups", faultReported, protected, "ListProtectionGroups", nil},
		{"DescribeProtectionGroup", faultReported, protected, "DescribeProtectionGroup", map[string]any{"ProtectionGroupId": "g"}},
		{"ListResourcesInProtectionGroup", faultReported, protected, "ListResourcesInProtectionGroup", map[string]any{"ProtectionGroupId": "g"}},
		{"DescribeDRTAccess", faultReported, withRole, "DescribeDRTAccess", nil},
		{"DescribeEmergencyContactSettings", faultReported, subscribed, "DescribeEmergencyContactSettings", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFaultsMode(t, c.mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: now}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now },
					ShieldResource: func(context.Context, *sql.Tx, string, string) (bool, error) { return true, nil }}, []*Service{shield})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				if c.prepare != nil {
					c.prepare(h)
				}
				input := c.input
				if c.name == "DeleteProtection" {
					input = map[string]any{"ProtectionId": protectedID(h)}
				}
				return func(context.Context) error {
					r := h.shield(c.op, input)
					switch {
					case r.status == 200:
						return nil
					case r.status == 500 && !strings.Contains(r.raw, errInjectedStorage.Error()):
						return fmt.Errorf("%s: %d %s", c.op, r.status, r.raw)
					}
					t.Fatalf("storage fault misreported by %s: %d %s", c.op, r.status, r.raw)
					return nil
				}
			})
		})
	}
}

func TestShieldRenewedSubscriptionEndsAtTheEndOfItsCurrentTermWhenAutoRenewIsDisabled(t *testing.T) {
	h := shieldHarness(t)
	h.subscribe()
	start := h.now.Unix()
	day := 24 * time.Hour
	h.now = h.now.Add(705 * day) // 25 days before the end of the second term
	expect(t, h.shield("UpdateSubscription", map[string]any{"AutoRenew": "DISABLED"}), 200, "")
	if got := h.shield("GetSubscriptionState", nil); got.body["SubscriptionState"] != "ACTIVE" {
		t.Fatalf("a renewed subscription lapsed at once: %v", got.body)
	}
	sub := h.shield("DescribeSubscription", nil).body["Subscription"].(map[string]any)
	if asText(sub["StartTime"]) != fmt.Sprint(start+31536000) || asText(sub["EndTime"]) != fmt.Sprint(start+2*31536000) || sub["AutoRenew"] != "DISABLED" {
		t.Fatalf("term after disabling %v", sub)
	}
	expect(t, h.shield("DeleteSubscription", nil), 400, "LockedSubscriptionException")
	// Enabling again keeps the same term and renews from its end.
	expect(t, h.shield("UpdateSubscription", map[string]any{"AutoRenew": "ENABLED"}), 200, "")
	h.now = h.now.Add(30 * day)
	if got := h.shield("DescribeSubscription", nil).body["Subscription"].(map[string]any); asText(got["StartTime"]) != fmt.Sprint(start+2*31536000) {
		t.Fatalf("third term %v", got)
	}
	expect(t, h.shield("UpdateSubscription", map[string]any{"AutoRenew": "DISABLED"}), 400, "LockedSubscriptionException")
}

func TestShieldAfterTheSubscriptionLapsesGroupsCannotChangeButProtectionsCanBeRemoved(t *testing.T) {
	h := shieldHarness(t, shieldCF)
	h.subscribe()
	id := h.protect(shieldCF)
	expect(t, h.shield("CreateProtectionGroup", map[string]any{"ProtectionGroupId": "g", "Aggregation": "SUM", "Pattern": "ALL"}), 200, "")
	h.now = h.now.Add(336 * 24 * time.Hour)
	expect(t, h.shield("UpdateSubscription", map[string]any{"AutoRenew": "DISABLED"}), 200, "")
	h.now = h.now.Add(40 * 24 * time.Hour)
	expect(t, h.shield("UpdateProtectionGroup", map[string]any{"ProtectionGroupId": "g", "Aggregation": "MAX", "Pattern": "ALL"}), 400, "ResourceNotFoundException")
	if got := h.shield("DescribeProtectionGroup", map[string]any{"ProtectionGroupId": "g"}).body["ProtectionGroup"].(map[string]any); got["Aggregation"] != "SUM" {
		t.Fatalf("a refused update changed the group: %v", got)
	}
	expect(t, h.shield("DeleteProtection", map[string]any{"ProtectionId": id}), 200, "")
	expect(t, h.shield("DeleteProtectionGroup", map[string]any{"ProtectionGroupId": "g"}), 200, "")
}

func TestShieldProtectionOfADeletedResourceStaysListedAndInItsGroups(t *testing.T) {
	h, vanish := shieldVanishing(t, shieldCF)
	h.subscribe()
	id := h.protect(shieldCF)
	expect(t, h.shield("CreateProtectionGroup", map[string]any{"ProtectionGroupId": "all", "Aggregation": "SUM", "Pattern": "ALL"}), 200, "")
	vanish(shieldCF)
	expect(t, h.shield("DescribeProtection", map[string]any{"ProtectionId": id}), 200, "")
	if got := shieldList(h.shield("ListResourcesInProtectionGroup", map[string]any{"ProtectionGroupId": "all"}), "ResourceArns"); len(got) != 1 {
		t.Fatalf("members after the resource was deleted: %v", got)
	}
	expect(t, h.shield("CreateProtection", map[string]any{"Name": "again", "ResourceArn": shieldCF}), 400, "ResourceAlreadyExistsException")
	expect(t, h.shield("DeleteProtection", map[string]any{"ProtectionId": id}), 200, "")
	expect(t, h.shield("CreateProtection", map[string]any{"Name": "again", "ResourceArn": shieldCF}), 400, "InvalidResourceException")
}

func TestShieldRowsStoredWithoutASubscriptionStayReadableAndAreKeptByCreateSubscription(t *testing.T) {
	h := shieldHarness(t, shieldCF)
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	seq, err := nextSeq(tx)
	if err != nil {
		t.Fatal(err)
	}
	const id = "00000000-0000-0000-0000-000000000001"
	arn := "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/net/old/50dc6c495c0c9188"
	if err := insertRow(tx, row{Service: "shield", Region: "aws-global", Kind: "protection", ID: id, Name: arn, ARN: "arn:aws:shield::000000000000:protection/" + id, Seq: seq,
		Document: map[string]any{"Id": id, "Name": "old", "ResourceArn": arn, "ProtectionArn": "arn:aws:shield::000000000000:protection/" + id}, Tags: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect(t, h.shield("DescribeProtection", map[string]any{"ProtectionId": id}), 200, "")
	expect(t, h.shield("DescribeSubscription", nil), 400, "ResourceNotFoundException")
	h.subscribe()
	if got := shieldList(h.shield("ListProtections", nil), "Protections"); len(got) != 1 {
		t.Fatalf("CreateSubscription must keep rows stored before it: %v", got)
	}
}
