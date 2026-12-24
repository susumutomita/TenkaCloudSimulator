package catalog

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEKSNodegroupLifecycleOverHTTP(t *testing.T) {
	h := newEKSHarness(t)
	expect(t, h.eks("POST", "/clusters", eksClusterInput("c", nil)), 200, "")
	// The cluster is still CREATING.
	expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("ng", nil)), 400, "InvalidRequestException")
	h.now = h.now.Add(eksSettle)
	created := h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("ng", func(in map[string]any) {
		in["labels"] = map[string]any{"role": "web"}
		in["taints"] = []any{map[string]any{"key": "dedicated", "value": "web", "effect": "NO_SCHEDULE"}}
		in["tags"] = map[string]any{"team": "a"}
		in["amiType"] = "AL2023_x86_64_STANDARD"
		in["capacityType"] = "SPOT"
		in["updateConfig"] = map[string]any{"maxUnavailable": 1}
		in["version"] = "1.36"
	}))
	expect(t, created, 200, "")
	ng := created.body["nodegroup"].(map[string]any)
	arn := str(ng["nodegroupArn"])
	if !strings.HasPrefix(arn, "arn:aws:eks:us-east-1:000000000000:nodegroup/c/ng/") || len(arn) != len("arn:aws:eks:us-east-1:000000000000:nodegroup/c/ng/")+36 {
		t.Fatalf("arn %s", arn)
	}
	if ng["status"] != "CREATING" || ng["version"] != "1.36" || ng["diskSize"] != json.Number("20") || fmt.Sprint(ng["instanceTypes"]) != "[t3.medium]" ||
		ng["clusterName"] != "c" || ng["capacityType"] != "SPOT" || ng["labels"].(map[string]any)["role"] != "web" || ng["tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("created %s", created.raw)
	}
	if _, ok := ng["modifiedAt"].(json.Number); !ok {
		t.Fatalf("modifiedAt wire type %T", ng["modifiedAt"])
	}
	for _, absent := range []string{"releaseVersion", "resources", "launchTemplate", "remoteAccess"} {
		if _, ok := ng[absent]; ok {
			t.Fatalf("%s reported for a node group without EC2 resources", absent)
		}
	}
	expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("ng", nil)), 409, "ResourceInUseException")
	h.now = h.now.Add(eksSettle)
	if eksStatus(t, h.eks("GET", "/clusters/c/node-groups/ng", nil), "nodegroup") != "ACTIVE" {
		t.Fatal("node group did not become ACTIVE")
	}
	if got := h.eks("GET", "/clusters/c/node-groups", nil); fmt.Sprint(got.body["nodegroups"]) != "[ng]" {
		t.Fatal(got.raw)
	}
	expect(t, h.eks("DELETE", "/clusters/c", nil), 409, "ResourceInUseException")
	deleting := h.eks("DELETE", "/clusters/c/node-groups/ng", nil)
	expect(t, deleting, 200, "")
	if eksStatus(t, deleting, "nodegroup") != "DELETING" {
		t.Fatal(deleting.raw)
	}
	expect(t, h.eks("DELETE", "/clusters/c/node-groups/ng", nil), 409, "ResourceInUseException")
	expect(t, h.eks("DELETE", "/clusters/c", nil), 409, "ResourceInUseException")
	h.now = h.now.Add(eksSettle)
	missing := h.eks("GET", "/clusters/c/node-groups/ng", nil)
	expect(t, missing, 404, "ResourceNotFoundException")
	if missing.body["nodegroupName"] != "ng" || missing.body["clusterName"] != "c" {
		t.Fatal(missing.raw)
	}
	expect(t, h.eks("GET", "/clusters/missing/node-groups/ng", nil), 404, "ResourceNotFoundException")
	expect(t, h.eks("GET", "/clusters/missing/node-groups", nil), 404, "ResourceNotFoundException")
	// CreateNodegroup models no ResourceNotFoundException; its validation error answers.
	expect(t, h.eks("POST", "/clusters/missing/node-groups", eksNodegroupInput("ng", nil)), 400, "InvalidParameterException")
	expect(t, h.eks("DELETE", "/clusters/c", nil), 200, "")
	// A deleting cluster takes no node groups.
	expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("late", nil)), 400, "InvalidRequestException")
}

func TestEKSCreateNodegroupRefusalsChangeNothing(t *testing.T) {
	cases := []struct {
		name   string
		change func(map[string]any)
		code   string
	}{
		{"long name", func(in map[string]any) { in["nodegroupName"] = strings.Repeat("n", 64) }, "InvalidParameterException"},
		{"hyphen first", func(in map[string]any) { in["nodegroupName"] = "-ng" }, "InvalidParameterException"},
		{"dot in name", func(in map[string]any) { in["nodegroupName"] = "n.g" }, "InvalidParameterException"},
		{"other version", func(in map[string]any) { in["version"] = "1.35" }, "InvalidParameterException"},
		{"no scaling", func(in map[string]any) { delete(in, "scalingConfig") }, "InvalidParameterException"},
		{"partial scaling", func(in map[string]any) { in["scalingConfig"] = map[string]any{"minSize": 1, "maxSize": 2} }, "InvalidParameterException"},
		{"desired below min", func(in map[string]any) {
			in["scalingConfig"] = map[string]any{"minSize": 2, "maxSize": 3, "desiredSize": 1}
		}, "InvalidParameterException"},
		{"desired above max", func(in map[string]any) {
			in["scalingConfig"] = map[string]any{"minSize": 1, "maxSize": 3, "desiredSize": 4}
		}, "InvalidParameterException"},
		{"nodes quota", func(in map[string]any) {
			in["scalingConfig"] = map[string]any{"minSize": 1, "maxSize": 451, "desiredSize": 1}
		}, "ResourceLimitExceededException"},
		{"no subnets", func(in map[string]any) { in["subnets"] = []any{} }, "InvalidParameterException"},
		{"empty instance type", func(in map[string]any) { in["instanceTypes"] = []any{""} }, "InvalidParameterException"},
		{"user node role", func(in map[string]any) { in["nodeRole"] = "arn:aws:iam::000000000000:user/u" }, "InvalidParameterException"},
		{"launch template", func(in map[string]any) { in["launchTemplate"] = map[string]any{"name": "lt"} }, "InvalidParameterException"},
		{"remote access", func(in map[string]any) { in["remoteAccess"] = map[string]any{"ec2SshKey": "k"} }, "InvalidParameterException"},
		{"release version", func(in map[string]any) { in["releaseVersion"] = "1.36.0-20261201" }, "InvalidParameterException"},
		{"node repair", func(in map[string]any) { in["nodeRepairConfig"] = map[string]any{"enabled": true} }, "InvalidParameterException"},
		{"custom ami", func(in map[string]any) { in["amiType"] = "CUSTOM" }, "InvalidParameterException"},
		{"capacity block", func(in map[string]any) { in["capacityType"] = "CAPACITY_BLOCK" }, "InvalidParameterException"},
		{"zero disk", func(in map[string]any) { in["diskSize"] = 0 }, "InvalidParameterException"},
		{"both unavailable limits", func(in map[string]any) {
			in["updateConfig"] = map[string]any{"maxUnavailable": 1, "maxUnavailablePercentage": 10}
		}, "InvalidParameterException"},
		{"no unavailable limit", func(in map[string]any) { in["updateConfig"] = map[string]any{"updateStrategy": "DEFAULT"} }, "InvalidParameterException"},
		{"unavailable above 100", func(in map[string]any) { in["updateConfig"] = map[string]any{"maxUnavailable": 101} }, "InvalidParameterException"},
		{"taint without effect", func(in map[string]any) { in["taints"] = []any{map[string]any{"key": "k"}} }, "InvalidParameterException"},
		{"subnet with nul", func(in map[string]any) { in["subnets"] = []any{"subnet-\x01"} }, "InvalidParameterException"},
		{"taint with nul", func(in map[string]any) { in["taints"] = []any{map[string]any{"key": "k\x00", "effect": "NO_SCHEDULE"}} }, "InvalidParameterException"},
		{"label with nul", func(in map[string]any) { in["labels"] = map[string]any{"k": "v\x00"} }, "InvalidParameterException"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newEKSHarness(t)
			h.activeCluster("c", nil)
			expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("ng", c.change)), 400, c.code)
			if eksRows(t, h) != 1 {
				t.Fatal("a refused CreateNodegroup stored a row")
			}
		})
	}
}

func TestEKSNodegroupDefaultsAndBoundaries(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", nil)
	windows := h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("win", func(in map[string]any) {
		in["amiType"] = "WINDOWS_CORE_2022_x86_64"
		in["scalingConfig"] = map[string]any{"minSize": 0, "maxSize": 450, "desiredSize": 0}
	}))
	expect(t, windows, 200, "")
	if windows.body["nodegroup"].(map[string]any)["diskSize"] != json.Number("50") {
		t.Fatal(windows.raw)
	}
	expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput(strings.Repeat("n", 63), nil)), 200, "")
	expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("n_1-a", func(in map[string]any) {
		in["updateConfig"] = map[string]any{"maxUnavailablePercentage": 100}
	})), 200, "")
}

func TestEKSNodegroupQuotaAndConcurrentCreates(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", nil)
	var wg sync.WaitGroup
	statuses := make([]int, 40)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i] = h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput(fmt.Sprintf("ng%d", i), nil)).status
		}(i)
	}
	wg.Wait()
	created := 0
	for _, s := range statuses {
		if s == 200 {
			created++
		} else if s != 400 {
			t.Fatalf("concurrent create answered %d", s)
		}
	}
	if created != eksNodegroupQuota {
		t.Fatalf("created %d", created)
	}
	expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("over", nil)), 400, "ResourceLimitExceededException")
	// Node group quotas are per cluster.
	h.activeCluster("d", nil)
	expect(t, h.eks("POST", "/clusters/d/node-groups", eksNodegroupInput("ng0", nil)), 200, "")
}

func TestEKSNodegroupPagesWithTokens(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", nil)
	h.activeCluster("d", nil)
	for _, name := range []string{"a", "b", "c"} {
		expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput(name, nil)), 200, "")
	}
	first := h.eks("GET", "/clusters/c/node-groups?maxResults=1", nil)
	second := h.eks("GET", "/clusters/c/node-groups?maxResults=1&nextToken="+str(first.body["nextToken"]), nil)
	third := h.eks("GET", "/clusters/c/node-groups?maxResults=1&nextToken="+str(second.body["nextToken"]), nil)
	if fmt.Sprint(first.body["nodegroups"], second.body["nodegroups"], third.body["nodegroups"]) != "[a] [b] [c]" || third.body["nextToken"] != nil {
		t.Fatal(first.raw, second.raw, third.raw)
	}
	// A token of one cluster does not continue another.
	expect(t, h.eks("GET", "/clusters/d/node-groups?nextToken="+str(first.body["nextToken"]), nil), 400, "InvalidParameterException")
}

func TestEKSNodegroupAuthorization(t *testing.T) {
	cluster := "arn:aws:eks:us-east-1:000000000000:cluster/c"
	for _, decision := range []string{"implicit-deny", "explicit-deny"} {
		for _, key := range []string{"eks:CreateNodegroup " + cluster, "iam:PassRole arn:aws:iam::000000000000:role/eks-node", "eks:TagResource"} {
			t.Run(decision+" "+key, func(t *testing.T) {
				h, p := newEKSPolicyHarness(t)
				h.activeCluster("c", nil)
				p.set(key, decision)
				expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("ng", func(in map[string]any) { in["tags"] = map[string]any{"k": "v"} })), 403, "AccessDeniedException")
				if eksRows(t, h) != 1 {
					t.Fatal("a denied create stored a node group")
				}
			})
		}
	}
	h, p := newEKSPolicyHarness(t)
	h.activeCluster("c", nil)
	created := h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("ng", nil))
	expect(t, created, 200, "")
	arn := str(created.body["nodegroup"].(map[string]any)["nodegroupArn"])
	if p.called("eks:TagResource " + arn) {
		t.Fatal("TagResource checked for a create without tags")
	}
	p.set("eks:DescribeNodegroup "+arn, "explicit-deny")
	expect(t, h.eks("GET", "/clusters/c/node-groups/ng", nil), 403, "AccessDeniedException")
	p.set("eks:DeleteNodegroup "+arn, "implicit-deny")
	expect(t, h.eks("DELETE", "/clusters/c/node-groups/ng", nil), 403, "AccessDeniedException")
	// A missing node group is authorized on its ARN pattern first.
	p.set("eks:DescribeNodegroup arn:aws:eks:us-east-1:000000000000:nodegroup/c/none/*", "explicit-deny")
	expect(t, h.eks("GET", "/clusters/c/node-groups/none", nil), 403, "AccessDeniedException")
	p.set("", "")
	if eksStatus(t, h.eks("GET", "/clusters/c/node-groups/ng", nil), "nodegroup") != "CREATING" {
		t.Fatal("denied delete changed the node group")
	}
}

// TestEKSDeleteNodegroupRefusesAReplacedNodegroup swaps the node group from
// the authorizer, after it was read and before the write transaction.
func TestEKSDeleteNodegroupRefusesAReplacedNodegroup(t *testing.T) {
	h, p := newEKSPolicyHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	h.activeCluster("c", nil)
	expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("ng", nil)), 200, "")
	p.hook = func(action, _ string) {
		if action == "eks:DeleteNodegroup" {
			inject(t, h.db, "UPDATE aws_catalog_resources SET id='replaced' WHERE kind='nodegroup'")
		}
	}
	expect(t, h.eks("DELETE", "/clusters/c/node-groups/ng", nil), 404, "ResourceNotFoundException")
	p.hook = nil
	var doc string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE kind='nodegroup'").Scan(&doc); err != nil || strings.Contains(doc, eksDeleteAt) {
		t.Fatalf("replaced node group was changed: %v", err)
	}
}

func TestEKSNodegroupClientToken(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("c", nil)
	in := eksNodegroupInput("ng", func(in map[string]any) { in["clientRequestToken"] = "t" })
	first := h.eks("POST", "/clusters/c/node-groups", in)
	again := h.eks("POST", "/clusters/c/node-groups", in)
	expect(t, again, 200, "")
	if first.body["nodegroup"].(map[string]any)["nodegroupArn"] != again.body["nodegroup"].(map[string]any)["nodegroupArn"] {
		t.Fatal("replay created another node group")
	}
	expect(t, h.eks("POST", "/clusters/c/node-groups", eksNodegroupInput("other", func(in map[string]any) { in["clientRequestToken"] = "t" })), 400, "InvalidParameterException")
	h.now = h.now.Add(time.Second)
	if eksRows(t, h) != 2 {
		t.Fatalf("rows %d", eksRows(t, h))
	}
}
