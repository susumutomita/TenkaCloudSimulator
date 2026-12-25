package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	eksAdminRole = "arn:aws:iam::000000000000:role/admin"
	eksNodeRole  = "arn:aws:iam::000000000000:role/nodes"
)

func eksEntryPath(cluster, principal string) string {
	return "/clusters/" + cluster + "/access-entries/" + url.PathEscape(principal)
}

func TestEKSAccessEntryLifecycleOverHTTP(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", eksAPICluster)
	created := h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksAdminRole, "kubernetesGroups": []any{"viewers"}, "tags": map[string]any{"t": "1"}})
	expect(t, created, 200, "")
	entry := created.body["accessEntry"].(map[string]any)
	arn := str(entry["accessEntryArn"])
	if !strings.HasPrefix(arn, "arn:aws:eks:us-east-1:000000000000:access-entry/c/role/000000000000/admin/") ||
		entry["username"] != "arn:aws:sts::000000000000:assumed-role/admin/{{SessionName}}" || entry["type"] != "STANDARD" ||
		fmt.Sprint(entry["kubernetesGroups"]) != "[viewers]" || entry["tags"].(map[string]any)["t"] != "1" {
		t.Fatalf("created %s", created.raw)
	}
	if _, ok := entry["createdAt"].(json.Number); !ok {
		t.Fatalf("createdAt wire type %T", entry["createdAt"])
	}
	user := h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": "arn:aws:iam::111122223333:user/dev/alice"})
	expect(t, user, 200, "")
	if user.body["accessEntry"].(map[string]any)["username"] != "arn:aws:iam::111122223333:user/dev/alice" {
		t.Fatal(user.raw)
	}
	node := h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksNodeRole, "type": "EC2_LINUX"})
	expect(t, node, 200, "")
	if node.body["accessEntry"].(map[string]any)["username"] != "system:node:{{EC2PrivateDNSName}}" {
		t.Fatal(node.raw)
	}
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksAdminRole}), 409, "ResourceInUseException")
	described := h.eks("GET", eksEntryPath("c", eksAdminRole), nil)
	expect(t, described, 200, "")
	if described.body["accessEntry"].(map[string]any)["accessEntryArn"] != arn {
		t.Fatal(described.raw)
	}
	h.now = h.now.Add(time.Second)
	updated := h.eks("POST", eksEntryPath("c", eksAdminRole), map[string]any{"username": "admin-user", "kubernetesGroups": []any{"ops", "dev"}})
	expect(t, updated, 200, "")
	u := updated.body["accessEntry"].(map[string]any)
	if u["username"] != "admin-user" || fmt.Sprint(u["kubernetesGroups"]) != "[ops dev]" || u["modifiedAt"] == u["createdAt"] {
		t.Fatalf("updated %s", updated.raw)
	}
	listed := h.eks("GET", "/clusters/c/access-entries", nil)
	if fmt.Sprint(listed.body["accessEntries"]) != fmt.Sprint([]string{eksAdminRole, "arn:aws:iam::111122223333:user/dev/alice", eksNodeRole}) {
		t.Fatal(listed.raw)
	}
	expect(t, h.eks("DELETE", eksEntryPath("c", eksNodeRole), nil), 200, "")
	expect(t, h.eks("GET", eksEntryPath("c", eksNodeRole), nil), 404, "ResourceNotFoundException")
	expect(t, h.eks("DELETE", eksEntryPath("c", eksNodeRole), nil), 404, "ResourceNotFoundException")
	expect(t, h.eks("GET", eksEntryPath("missing", eksNodeRole), nil), 404, "ResourceNotFoundException")
	// Deleting the cluster removes its entries and their associations.
	policies := eksEntryPath("c", eksAdminRole) + "/access-policies"
	expect(t, h.eks("POST", policies, map[string]any{"policyArn": eksPolicyPrefix + "AmazonEKSViewPolicy", "accessScope": map[string]any{"type": "cluster"}}), 200, "")
	expect(t, h.eks("DELETE", "/clusters/c", nil), 200, "")
	var entries, associations int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_catalog_resources WHERE kind='accessEntry'), (SELECT count(*) FROM aws_eks_access_policies)").Scan(&entries, &associations); err != nil || entries+associations != 0 {
		t.Fatalf("left %d entries and %d associations: %v", entries, associations, err)
	}
	expect(t, h.eks("GET", "/clusters/c/access-entries", nil), 400, "InvalidRequestException")
}

func TestEKSAccessEntryRefusalsChangeNothing(t *testing.T) {
	cases := []struct {
		name  string
		input map[string]any
		code  string
	}{
		{"sts principal", map[string]any{"principalArn": "arn:aws:sts::000000000000:assumed-role/admin/s"}, "InvalidParameterException"},
		{"group principal", map[string]any{"principalArn": "arn:aws:iam::000000000000:group/g"}, "InvalidParameterException"},
		{"service-linked role", map[string]any{"principalArn": "arn:aws:iam::000000000000:role/aws-service-role/eks.amazonaws.com/AWSServiceRoleForAmazonEKS"}, "InvalidParameterException"},
		{"fargate type", map[string]any{"principalArn": eksNodeRole, "type": "FARGATE_LINUX"}, "InvalidParameterException"},
		{"unknown type", map[string]any{"principalArn": eksNodeRole, "type": "OTHER"}, "InvalidParameterException"},
		{"node user", map[string]any{"principalArn": "arn:aws:iam::000000000000:user/u", "type": "EC2_LINUX"}, "InvalidParameterException"},
		{"node other account", map[string]any{"principalArn": "arn:aws:iam::111122223333:role/n", "type": "EC2_WINDOWS"}, "InvalidParameterException"},
		{"node groups", map[string]any{"principalArn": eksNodeRole, "type": "EC2_LINUX", "kubernetesGroups": []any{"g"}}, "InvalidParameterException"},
		{"node username", map[string]any{"principalArn": eksNodeRole, "type": "EC2_LINUX", "username": "n"}, "InvalidParameterException"},
		{"system group", map[string]any{"principalArn": eksAdminRole, "kubernetesGroups": []any{"system:masters"}}, "InvalidParameterException"},
		{"eks username", map[string]any{"principalArn": eksAdminRole, "username": "eks:admin"}, "InvalidParameterException"},
		{"iam username", map[string]any{"principalArn": eksAdminRole, "username": "iam:x"}, "InvalidParameterException"},
		{"amazon group", map[string]any{"principalArn": eksAdminRole, "kubernetesGroups": []any{"amazon:x"}}, "InvalidParameterException"},
		{"aws group", map[string]any{"principalArn": eksAdminRole, "kubernetesGroups": []any{"aws:x"}}, "InvalidParameterException"},
		{"empty group", map[string]any{"principalArn": eksAdminRole, "kubernetesGroups": []any{""}}, "InvalidParameterException"},
		{"nul username", map[string]any{"principalArn": eksAdminRole, "username": "a\x00b"}, "InvalidParameterException"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newEKSHarness(t)
			h.activeCluster("c", eksAPICluster)
			expect(t, h.eks("POST", "/clusters/c/access-entries", c.input), 400, c.code)
			if eksRows(t, h) != 1 {
				t.Fatal("a refused CreateAccessEntry stored a row")
			}
		})
	}
}

func TestEKSAccessEntriesNeedAnAPIModeActiveCluster(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("cm", nil)
	refused := h.eks("POST", "/clusters/cm/access-entries", map[string]any{"principalArn": eksAdminRole})
	expect(t, refused, 400, "InvalidRequestException")
	if refused.body["clusterName"] != "cm" {
		t.Fatal(refused.raw)
	}
	expect(t, h.eks("GET", "/clusters/cm/access-entries", nil), 400, "InvalidRequestException")
	expect(t, h.eks("POST", "/clusters", eksClusterInput("young", func(in map[string]any) {
		in["accessConfig"] = map[string]any{"authenticationMode": "API_AND_CONFIG_MAP", "bootstrapClusterCreatorAdminPermissions": false}
	})), 200, "")
	expect(t, h.eks("POST", "/clusters/young/access-entries", map[string]any{"principalArn": eksAdminRole}), 400, "InvalidRequestException")
	h.now = h.now.Add(eksSettle)
	expect(t, h.eks("POST", "/clusters/young/access-entries", map[string]any{"principalArn": eksAdminRole}), 200, "")
	expect(t, h.eks("POST", "/clusters/missing/access-entries", map[string]any{"principalArn": eksAdminRole}), 404, "ResourceNotFoundException")
}

func TestEKSAccessPolicyAssociations(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", eksAPICluster)
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksAdminRole}), 200, "")
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksNodeRole, "type": "EC2_LINUX"}), 200, "")
	path := eksEntryPath("c", eksAdminRole) + "/access-policies"
	view := eksPolicyPrefix + "AmazonEKSViewPolicy"
	refusals := []map[string]any{
		{"policyArn": eksPolicyPrefix + "AmazonEKSMadeUpPolicy", "accessScope": map[string]any{"type": "cluster"}},
		{"policyArn": "arn:aws:iam::aws:policy/ReadOnlyAccess", "accessScope": map[string]any{"type": "cluster"}},
		{"policyArn": eksPolicyPrefix + "AmazonEKSComputePolicy", "accessScope": map[string]any{"type": "cluster"}},
		{"policyArn": view, "accessScope": map[string]any{}},
		{"policyArn": view, "accessScope": map[string]any{"type": "cluster", "namespaces": []any{"dev"}}},
		{"policyArn": view, "accessScope": map[string]any{"type": "namespace"}},
		{"policyArn": view, "accessScope": map[string]any{"type": "namespace", "namespaces": []any{"Dev"}}},
		{"policyArn": view, "accessScope": map[string]any{"type": "namespace", "namespaces": []any{"dev_ns"}}},
		{"policyArn": view, "accessScope": map[string]any{"type": "namespace", "namespaces": []any{"-dev"}}},
		{"policyArn": view, "accessScope": map[string]any{"type": "namespace", "namespaces": []any{strings.Repeat("n", 64)}}},
	}
	for _, in := range refusals {
		expect(t, h.eks("POST", path, in), 400, "InvalidParameterException")
	}
	expect(t, h.eks("POST", eksEntryPath("c", eksNodeRole)+"/access-policies", map[string]any{"policyArn": view, "accessScope": map[string]any{"type": "cluster"}}), 400, "InvalidParameterException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_eks_access_policies").Scan(&n); err != nil || n != 0 {
		t.Fatalf("refused associations stored %d", n)
	}
	first := h.eks("POST", path, map[string]any{"policyArn": view, "accessScope": map[string]any{"type": "namespace", "namespaces": []any{"dev-*", "prod", strings.Repeat("n", 63)}}})
	expect(t, first, 200, "")
	association := first.body["associatedAccessPolicy"].(map[string]any)
	if first.body["principalArn"] != eksAdminRole || first.body["clusterName"] != "c" || association["accessScope"].(map[string]any)["type"] != "namespace" {
		t.Fatal(first.raw)
	}
	h.now = h.now.Add(time.Second)
	again := h.eks("POST", path, map[string]any{"policyArn": view, "accessScope": map[string]any{"type": "cluster"}})
	expect(t, again, 200, "")
	changed := again.body["associatedAccessPolicy"].(map[string]any)
	if changed["associatedAt"] != association["associatedAt"] || changed["modifiedAt"] == association["modifiedAt"] || changed["accessScope"].(map[string]any)["type"] != "cluster" {
		t.Fatalf("re-association %s", again.raw)
	}
	expect(t, h.eks("POST", path, map[string]any{"policyArn": eksPolicyPrefix + "AmazonEKSEditPolicy", "accessScope": map[string]any{"type": "cluster"}}), 200, "")
	listed := h.eks("GET", path+"?maxResults=1", nil)
	expect(t, listed, 200, "")
	items := listed.body["associatedAccessPolicies"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["policyArn"] != view || listed.body["nextToken"] == nil {
		t.Fatal(listed.raw)
	}
	if _, ok := items[0].(map[string]any)["associatedAt"].(json.Number); !ok {
		t.Fatalf("associatedAt wire type %T", items[0].(map[string]any)["associatedAt"])
	}
	rest := h.eks("GET", path+"?nextToken="+str(listed.body["nextToken"]), nil)
	if len(rest.body["associatedAccessPolicies"].([]any)) != 1 || rest.body["nextToken"] != nil {
		t.Fatal(rest.raw)
	}
	filtered := h.eks("GET", "/clusters/c/access-entries?associatedPolicyArn="+url.QueryEscape(view), nil)
	if fmt.Sprint(filtered.body["accessEntries"]) != "["+eksAdminRole+"]" {
		t.Fatal(filtered.raw)
	}
	none := h.eks("GET", "/clusters/c/access-entries?associatedPolicyArn="+url.QueryEscape(eksPolicyPrefix+"AmazonEKSAdminPolicy"), nil)
	if fmt.Sprint(none.body["accessEntries"]) != "[]" {
		t.Fatal(none.raw)
	}
	expect(t, h.eks("GET", "/clusters/c/access-entries?associatedPolicyArn=x", nil), 400, "InvalidParameterException")
	expect(t, h.eks("DELETE", path+"/"+url.PathEscape(view), nil), 200, "")
	expect(t, h.eks("DELETE", path+"/"+url.PathEscape(view), nil), 404, "ResourceNotFoundException")
	// Deleting the entry removes its associations.
	expect(t, h.eks("DELETE", eksEntryPath("c", eksAdminRole), nil), 200, "")
	if err := h.db.QueryRow("SELECT count(*) FROM aws_eks_access_policies").Scan(&n); err != nil || n != 0 {
		t.Fatalf("associations left %d", n)
	}
	expect(t, h.eks("GET", path, nil), 404, "ResourceNotFoundException")
}

func TestEKSListAccessPoliciesPages(t *testing.T) {
	h := newEKSHarness(t)
	var names []string
	token := ""
	for range 3 {
		r := h.eks("GET", "/access-policies?maxResults=10"+token, nil)
		expect(t, r, 200, "")
		for _, item := range r.body["accessPolicies"].([]any) {
			p := item.(map[string]any)
			if p["arn"] != eksPolicyPrefix+str(p["name"]) {
				t.Fatal(r.raw)
			}
			names = append(names, str(p["name"]))
		}
		token = "&nextToken=" + str(r.body["nextToken"])
	}
	if len(names) != len(eksAccessPolicies) || names[1] != "AmazonEKSClusterAdminPolicy" || strings.HasSuffix(token, "=x") {
		t.Fatal(names)
	}
	expect(t, h.eks("GET", "/access-policies?nextToken=bogus", nil), 400, "ValidationError")
}

func TestEKSAccessEntryAuthorization(t *testing.T) {
	cluster := "arn:aws:eks:us-east-1:000000000000:cluster/c"
	for _, decision := range []string{"implicit-deny", "explicit-deny"} {
		for _, c := range []struct {
			key   string
			input map[string]any
		}{
			{"eks:CreateAccessEntry " + cluster, map[string]any{"principalArn": eksAdminRole}},
			{"eks:TagResource", map[string]any{"principalArn": eksAdminRole, "tags": map[string]any{"k": "v"}}},
			{"iam:PassRole " + eksNodeRole, map[string]any{"principalArn": eksNodeRole, "type": "EC2_LINUX"}},
		} {
			t.Run(decision+" "+c.key, func(t *testing.T) {
				h, p := newEKSPolicyHarness(t)
				h.activeCluster("c", eksAPICluster)
				p.set(c.key, decision)
				expect(t, h.eks("POST", "/clusters/c/access-entries", c.input), 403, "AccessDeniedException")
				if eksRows(t, h) != 1 {
					t.Fatal("a denied create stored an entry")
				}
			})
		}
	}
	h, p := newEKSPolicyHarness(t)
	h.activeCluster("c", eksAPICluster)
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksAdminRole}), 200, "")
	if p.called("iam:PassRole " + eksAdminRole) {
		t.Fatal("iam:PassRole checked for a STANDARD entry")
	}
	arn := str(h.eks("GET", eksEntryPath("c", eksAdminRole), nil).body["accessEntry"].(map[string]any)["accessEntryArn"])
	path := eksEntryPath("c", eksAdminRole) + "/access-policies"
	for _, c := range []struct{ action, method, path string }{
		{"eks:DescribeAccessEntry", "GET", eksEntryPath("c", eksAdminRole)},
		{"eks:UpdateAccessEntry", "POST", eksEntryPath("c", eksAdminRole)},
		{"eks:AssociateAccessPolicy", "POST", path},
		{"eks:ListAssociatedAccessPolicies", "GET", path},
		{"eks:DisassociateAccessPolicy", "DELETE", path + "/" + url.PathEscape(eksPolicyPrefix+"AmazonEKSViewPolicy")},
		{"eks:DeleteAccessEntry", "DELETE", eksEntryPath("c", eksAdminRole)},
	} {
		p.set(c.action+" "+arn, "explicit-deny")
		var body any
		if c.method == "POST" {
			body = map[string]any{"policyArn": eksPolicyPrefix + "AmazonEKSViewPolicy", "accessScope": map[string]any{"type": "cluster"}}
			if c.action == "eks:UpdateAccessEntry" {
				body = map[string]any{"username": "x"}
			}
		}
		expect(t, h.eks(c.method, c.path, body), 403, "AccessDeniedException")
	}
	p.set("eks:ListAccessEntries "+cluster, "implicit-deny")
	expect(t, h.eks("GET", "/clusters/c/access-entries", nil), 403, "AccessDeniedException")
	p.set("eks:ListAccessPolicies *", "explicit-deny")
	expect(t, h.eks("GET", "/access-policies", nil), 403, "AccessDeniedException")
	// A missing entry is authorized on the ARN pattern of its principal first.
	p.set("eks:DescribeAccessEntry arn:aws:eks:us-east-1:000000000000:access-entry/c/role/000000000000/other/*", "explicit-deny")
	expect(t, h.eks("GET", eksEntryPath("c", "arn:aws:iam::000000000000:role/other"), nil), 403, "AccessDeniedException")
	p.set("", "")
	got := h.eks("GET", eksEntryPath("c", eksAdminRole), nil)
	if got.body["accessEntry"].(map[string]any)["username"] == "x" {
		t.Fatal("a denied update changed the entry")
	}
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_eks_access_policies").Scan(&n); err != nil || n != 0 {
		t.Fatal("a denied association was stored")
	}
}

func TestEKSUpdateAccessEntryRulesTokensAndConcurrency(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", eksAPICluster)
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksAdminRole}), 200, "")
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksNodeRole, "type": "EC2_WINDOWS"}), 200, "")
	expect(t, h.eks("POST", eksEntryPath("c", eksNodeRole), map[string]any{"username": "n"}), 400, "InvalidParameterException")
	expect(t, h.eks("POST", eksEntryPath("c", eksAdminRole), map[string]any{"kubernetesGroups": []any{"system:masters"}}), 400, "InvalidParameterException")
	expect(t, h.eks("POST", eksEntryPath("c", "arn:aws:iam::000000000000:role/none"), map[string]any{"username": "n"}), 404, "ResourceNotFoundException")
	first := h.eks("POST", eksEntryPath("c", eksAdminRole), map[string]any{"username": "u1", "clientRequestToken": "tok"})
	expect(t, first, 200, "")
	h.now = h.now.Add(time.Second)
	replay := h.eks("POST", eksEntryPath("c", eksAdminRole), map[string]any{"username": "u1", "clientRequestToken": "tok"})
	if replay.body["accessEntry"].(map[string]any)["modifiedAt"] != first.body["accessEntry"].(map[string]any)["modifiedAt"] {
		t.Fatal("a replayed update was applied again")
	}
	expect(t, h.eks("POST", eksEntryPath("c", eksAdminRole), map[string]any{"username": "u2", "clientRequestToken": "tok"}), 400, "InvalidParameterException")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := h.eks("POST", eksEntryPath("c", eksAdminRole), map[string]any{"username": fmt.Sprintf("user%d", i)})
			if r.status != 200 && r.status != 409 {
				t.Errorf("concurrent update answered %d %s", r.status, r.raw)
			}
		}(i)
	}
	wg.Wait()
}

func TestEKSAccessEntryTokensQuotaAndUnknownPrincipals(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", eksAPICluster)
	in := map[string]any{"principalArn": eksAdminRole, "clientRequestToken": "e1"}
	first := h.eks("POST", "/clusters/c/access-entries", in)
	again := h.eks("POST", "/clusters/c/access-entries", in)
	expect(t, again, 200, "")
	if first.body["accessEntry"].(map[string]any)["accessEntryArn"] != again.body["accessEntry"].(map[string]any)["accessEntryArn"] {
		t.Fatal("replay created another entry")
	}
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksNodeRole, "type": "EC2_LINUX", "clientRequestToken": "e1"}), 400, "InvalidParameterException")
	// An update token used for one entry is refused for another.
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": "arn:aws:iam::000000000000:role/b"}), 200, "")
	expect(t, h.eks("POST", eksEntryPath("c", eksAdminRole), map[string]any{"username": "same", "clientRequestToken": "u1"}), 200, "")
	expect(t, h.eks("POST", eksEntryPath("c", "arn:aws:iam::000000000000:role/b"), map[string]any{"username": "same", "clientRequestToken": "u1"}), 400, "InvalidParameterException")
	// A principal that is not an IAM ARN is authorized on the cluster's entry pattern, then not found.
	h2, p := newEKSPolicyHarness(t)
	h2.activeCluster("c", eksAPICluster)
	p.set("eks:DescribeAccessEntry arn:aws:eks:us-east-1:000000000000:access-entry/c/*", "explicit-deny")
	expect(t, h2.eks("GET", eksEntryPath("c", "not-an-arn"), nil), 403, "AccessDeniedException")
	p.set("", "")
	expect(t, h2.eks("GET", eksEntryPath("c", "not-an-arn"), nil), 404, "ResourceNotFoundException")
	// The 3000-entry quota counts the cluster's stored entries.
	inject(t, h.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<2998)
		INSERT INTO aws_catalog_resources SELECT 'eks','us-east-1','accessEntry','c','q'||i,'arn:aws:iam::000000000000:role/q'||i,
		'arn:aws:eks:us-east-1:000000000000:access-entry/c/role/000000000000/q'||i||'/x','{"type":"STANDARD"}','{}',100000+i,1 FROM n`)
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": "arn:aws:iam::000000000000:role/over"}), 400, "ResourceLimitExceededException")
}

// TestEKSUpdateAccessEntryRefusesAReplacedEntry swaps the entry from the
// authorizer, after it was read and before the write transaction.
func TestEKSUpdateAccessEntryRefusesAReplacedEntry(t *testing.T) {
	h, p := newEKSPolicyHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	h.activeCluster("c", eksAPICluster)
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksAdminRole}), 200, "")
	p.hook = func(action, _ string) {
		if action == "eks:UpdateAccessEntry" {
			inject(t, h.db, "UPDATE aws_catalog_resources SET id='replaced' WHERE kind='accessEntry'")
		}
	}
	expect(t, h.eks("POST", eksEntryPath("c", eksAdminRole), map[string]any{"username": "changed"}), 404, "ResourceNotFoundException")
	p.hook = nil
	var doc string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE kind='accessEntry'").Scan(&doc); err != nil || strings.Contains(doc, "changed") {
		t.Fatalf("replaced entry was changed: %v", err)
	}
}

func TestEKSListAccessEntriesPagesWithTokens(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", eksAPICluster)
	h.activeCluster("d", eksAPICluster)
	var principals []string
	for i := range 4 {
		principal := fmt.Sprintf("arn:aws:iam::000000000000:role/r%d", i)
		principals = append(principals, principal)
		expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": principal}), 200, "")
	}
	var seen []string
	token := ""
	for page := 0; ; page++ {
		r := h.eks("GET", "/clusters/c/access-entries?maxResults=2"+token, nil)
		expect(t, r, 200, "")
		for _, item := range r.body["accessEntries"].([]any) {
			seen = append(seen, item.(string))
		}
		next := str(r.body["nextToken"])
		if next == "" {
			if page != 1 {
				t.Fatalf("pages %d", page+1)
			}
			break
		}
		token = "&nextToken=" + url.QueryEscape(next)
	}
	if fmt.Sprint(seen) != fmt.Sprint(principals) {
		t.Fatalf("entries %v", seen)
	}
	expect(t, h.eks("GET", "/clusters/c/access-entries?nextToken=bogus", nil), 400, "InvalidParameterException")
	// A token of one cluster does not continue another.
	first := h.eks("GET", "/clusters/c/access-entries?maxResults=1", nil)
	expect(t, h.eks("GET", "/clusters/d/access-entries?nextToken="+url.QueryEscape(str(first.body["nextToken"])), nil), 400, "InvalidParameterException")
}

func TestEKSReservedTagPrefixIsRefusedEverywhere(t *testing.T) {
	h := newEKSHarness(t)
	arn := h.activeCluster("c", eksAPICluster)["arn"].(string)
	for _, tags := range []map[string]any{{"aws:x": "v"}, {"AWS:x": "v"}, {"Aws:x": "v"}, {"k": "aws:v"}, {"k": "aWs:v"}} {
		expect(t, h.eks("POST", "/clusters", eksClusterInput("t", func(in map[string]any) { in["tags"] = tags })), 400, "InvalidParameterException")
		expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("ng", func(in map[string]any) { in["tags"] = tags })), 400, "InvalidParameterException")
		expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksAdminRole, "tags": tags}), 400, "InvalidParameterException")
		expect(t, h.eks("POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": tags}), 400, "BadRequestException")
	}
	if eksRows(t, h) != 1 {
		t.Fatalf("refused requests stored rows: %d", eksRows(t, h))
	}
	if got := h.eks("GET", "/tags/"+url.PathEscape(arn), nil); len(got.body["tags"].(map[string]any)) != 0 {
		t.Fatal(got.raw)
	}
	// A reserved key stored before this check existed can still be removed.
	inject(t, h.db, `UPDATE aws_catalog_resources SET tags='{"aws:old":"v"}' WHERE kind='cluster'`)
	expect(t, h.eks("DELETE", "/tags/"+url.PathEscape(arn)+"?tagKeys=aws%3Aold", nil), 200, "")
	if got := h.eks("GET", "/tags/"+url.PathEscape(arn), nil); len(got.body["tags"].(map[string]any)) != 0 {
		t.Fatal(got.raw)
	}
	// Keys that merely contain aws: elsewhere, or are shorter than the prefix, are accepted.
	expect(t, h.eks("POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"team:aws:x": "v", "aws": "aws"}}), 200, "")
}

func TestEKSUpdateAccessEntryTokenForAnotherEntryIsADifferentRequest(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", eksAPICluster)
	other := "arn:aws:iam::000000000000:role/other"
	for _, p := range []string{eksAdminRole, other} {
		expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": p}), 200, "")
	}
	expect(t, h.eks("POST", eksEntryPath("c", eksAdminRole), map[string]any{"username": "same", "clientRequestToken": "u"}), 200, "")
	expect(t, h.eks("POST", eksEntryPath("c", other), map[string]any{"username": "same", "clientRequestToken": "u"}), 400, "InvalidParameterException")
	if got := h.eks("GET", eksEntryPath("c", other), nil); got.body["accessEntry"].(map[string]any)["username"] == "same" {
		t.Fatal("a refused token changed the other entry")
	}
}

func TestEKSAssociatedPoliciesTokensAndDamagedScopes(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", eksAPICluster)
	expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksAdminRole}), 200, "")
	path := eksEntryPath("c", eksAdminRole) + "/access-policies"
	expect(t, h.eks("POST", path, map[string]any{"policyArn": eksPolicyPrefix + "AmazonEKSViewPolicy", "accessScope": map[string]any{"type": "cluster"}}), 200, "")
	// ListAssociatedAccessPolicies models InvalidRequestException as its client error.
	expect(t, h.eks("GET", path+"?nextToken=bogus", nil), 400, "InvalidRequestException")
	inject(t, h.db, `UPDATE aws_eks_access_policies SET scope='{'`)
	expect(t, h.eks("GET", path, nil), 500, "")
	var scope string
	if err := h.db.QueryRow("SELECT scope FROM aws_eks_access_policies").Scan(&scope); err != nil || scope != "{" {
		t.Fatalf("damaged scope changed: %q %v", scope, err)
	}
}

// newEKSFaultEngine serves EKS from a fault-injecting database with an
// ACTIVE API-mode cluster, and returns a caller that turns any non-200
// answer into an error.
func newEKSFaultEngine(t *testing.T, db *sql.DB) func(method, path string, input any) error {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: eksNow}
	engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{eks})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	h.activeCluster("c", eksAPICluster)
	return func(method, path string, input any) error {
		if r := h.eks(method, path, input); r.status != 200 {
			return fmt.Errorf("%d %s", r.status, r.raw)
		}
		return nil
	}
}

func TestEKSAccessEntryStorageFaults(t *testing.T) {
	create := func(t *testing.T, db *sql.DB) func(context.Context) error {
		call := newEKSFaultEngine(t, db)
		return func(context.Context) error {
			return call("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksAdminRole, "clientRequestToken": "t", "tags": map[string]any{"k": "v"}})
		}
	}
	t.Run("create leaves nothing behind", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, create) })
	t.Run("create retries", func(t *testing.T) { sweepFaultsMode(t, faultRecover, create) })
	sequence := func(t *testing.T, db *sql.DB) func(context.Context) error {
		call := newEKSFaultEngine(t, db)
		if err := call("POST", "/clusters/c/access-entries", map[string]any{"principalArn": eksAdminRole}); err != nil {
			t.Fatal(err)
		}
		entry := eksEntryPath("c", eksAdminRole)
		view := eksPolicyPrefix + "AmazonEKSViewPolicy"
		return func(context.Context) error {
			for _, step := range []struct {
				method, path string
				input        any
			}{
				{"POST", entry, map[string]any{"username": "u", "clientRequestToken": "u"}},
				{"POST", entry + "/access-policies", map[string]any{"policyArn": view, "accessScope": map[string]any{"type": "cluster"}}},
				{"GET", entry + "/access-policies", nil},
				{"DELETE", entry + "/access-policies/" + url.PathEscape(view), nil},
				{"GET", entry, nil},
				{"DELETE", entry, nil},
				// Last: on the fault-injecting driver of these tests, a write
				// after a read-only transaction answers SQLITE_READONLY. The
				// store's own driver does not: TestEKSAccessPolicyAssociations
				// writes after the same list.
				{"GET", "/clusters/c/access-entries?associatedPolicyArn=" + url.QueryEscape(view), nil},
			} {
				if err := call(step.method, step.path, step.input); err != nil {
					return fmt.Errorf("%s %s: %w", step.method, step.path, err)
				}
			}
			return nil
		}
	}
	t.Run("every step reports a storage fault", func(t *testing.T) { sweepFaultsMode(t, faultReported, sequence) })
}
