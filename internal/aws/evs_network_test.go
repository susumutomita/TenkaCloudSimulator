package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// The VLAN subnets of an environment are real subnets: they take part in the
// rules of the VPC, nobody deletes them under the environment, and they go away
// with it.
func TestEVSVlansAreSubnetsOfTheVPC(t *testing.T) {
	const region = "us-east-1"
	db, stacks := nativeRouteTableTestStore(t, filepath.Join(t.TempDir(), "evs.db"))
	engine, err := catalog.New(db.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: "admin", EVSNetwork: EVSNetwork{},
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }},
		slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "evs" }))
	if err != nil {
		t.Fatal(err)
	}
	type object = map[string]any
	call := func(operation string, input object, refusal string) object {
		t.Helper()
		data, _ := json.Marshal(input)
		r := httptest.NewRequest("POST", "/", bytes.NewReader(data))
		r.Header.Set("X-Amz-Target", "AmazonElasticVMwareService."+operation)
		r.Header.Set("Content-Type", "application/x-amz-json-1.0")
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261225/"+region+"/evs/aws4_request, SignedHeaders=host, Signature=0")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if refusal == "" && w.Code != 200 || refusal != "" && (w.Code != 400 || !strings.Contains(w.Body.String(), refusal)) {
			t.Fatalf("%s: %d %s, want %q", operation, w.Code, w.Body, refusal)
		}
		out := object{}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	subnets := func() int {
		t.Helper()
		tx, err := db.Database().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		rows, err := nativeSubnetRows(t.Context(), tx, region)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}

	vpc := nativeRouteTableTestVPC(t, stacks, region, "10.60.0.0/16")
	service, err := stacks.createNativeSubnet(t.Context(), region, ec2SubnetMutation{vpc: vpc, cidr: "10.60.100.0/24", az: region + "b"})
	if err != nil {
		t.Fatal(err)
	}
	request := func(cidr string) object {
		vlans := object{}
		for i, name := range []string{"vmkManagement", "vmManagement", "vMotion", "vSan", "vTep", "edgeVTep", "nsxUplink", "hcx", "expansionVlan1", "expansionVlan2"} {
			vlans[name] = object{"cidr": fmt.Sprintf("10.60.%d.0/24", i)}
		}
		vlans["expansionVlan2"] = object{"cidr": cidr}
		return object{"vpcId": vpc, "serviceAccessSubnetId": service.ID, "vcfVersion": "SELF_DEPLOYED", "termsAccepted": true, "initialVlans": vlans}
	}
	call("CreateEnvironment", request("10.61.9.0/24"), "outside its VPC")
	call("CreateEnvironment", request("10.60.100.128/25"), "overlaps an existing subnet")
	stranger := request("10.60.9.0/24")
	stranger["serviceAccessSecurityGroups"] = object{"securityGroups": []string{"sg-0123456789abcdef0"}}
	call("CreateEnvironment", stranger, "ValidationException")
	if n := subnets(); n != 1 {
		t.Fatalf("a refused create left %d subnets", n-1)
	}

	id := object{"environmentId": call("CreateEnvironment", request("10.60.9.0/24"), "")["environment"].(object)["environmentId"]}
	vlan := call("ListEnvironmentVlans", id, "")["environmentVlans"].([]any)[0].(object)
	if n := subnets(); n != 11 || vlan["availabilityZone"] != region+"b" {
		t.Fatalf("%d subnets, VLAN %v", n, vlan)
	}
	table, err := stacks.createNativeRouteTable(t.Context(), region, ec2NativeRouteTableQuery{vpc: vpc})
	if err != nil {
		t.Fatal(err)
	}
	for _, used := range []string{vlan["subnetId"].(string), service.ID} {
		wantNativeRouteTableError(t, stacks.deleteNativeSubnet(t.Context(), region, used), "DependencyViolation")
	}
	association, err := stacks.associateNativeRouteTable(t.Context(), region, ec2NativeRouteAssociationQuery{table: table.ID, subnet: vlan["subnetId"].(string)}, routeAssocAdminFixture)
	if err != nil {
		t.Fatal(err)
	}
	call("DeleteEnvironment", id, "network dependency")
	if n := subnets(); n != 11 {
		t.Fatalf("a refused delete left %d subnets", n)
	}
	if err := stacks.disassociateNativeRouteTable(t.Context(), region, association.ID, routeAssocAdminFixture); err != nil {
		t.Fatal(err)
	}
	call("DeleteEnvironment", id, "")
	if err := stacks.deleteNativeSubnet(t.Context(), region, service.ID); err != nil || subnets() != 0 {
		t.Fatalf("after the delete the VPC keeps %d subnets: %v", subnets(), err)
	}
}
