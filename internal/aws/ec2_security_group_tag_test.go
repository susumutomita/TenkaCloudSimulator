package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/url"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func describeTagFixtureSecurityGroups(t *testing.T, f ec2VPCFixture, vpc string) map[string]ec2SecurityGroupRead {
	t.Helper()
	body := f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {"DescribeSecurityGroups"},
		"Filter.1.Name": {"vpc-id"}, "Filter.1.Value.1": {vpc}}), 200, "")
	var out ec2DescribeSecurityGroupsResponse
	if err := xml.Unmarshal([]byte(body), &out); err != nil || out.RequestID == "" {
		t.Fatalf("DescribeSecurityGroups result: %v / %s", err, body)
	}
	rows := make(map[string]ec2SecurityGroupRead, len(out.Groups.Items))
	for _, group := range out.Groups.Items {
		rows[group.ID] = group
	}
	return rows
}

func nativeSGNameRows(t *testing.T, f ec2VPCFixture) [][3]string {
	t.Helper()
	rows, err := f.store.Database().QueryContext(t.Context(), `SELECT id,name,vpc_id FROM aws_ec2_native_security_groups ORDER BY region,id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out [][3]string
	for rows.Next() {
		var row [3]string
		if err := rows.Scan(&row[0], &row[1], &row[2]); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEC2NativeSecurityGroupTagsKeepRulesNameAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sg-tags.sqlite")
	f := vpcTagFileFixture(t, path)
	f.withRules()
	vpc := nativeRouteTableTestVPC(t, f.stacks, vpcTagRegion, "10.91.0.0/16")
	group := createSGForRuleTest(t, f, vpc, "web")
	peer := createSGForRuleTest(t, f, vpc, "peer")
	f.expect(f.call("", vpcTagRegion, nil, sgRuleRequest("AuthorizeSecurityGroupIngress", group, "10.91.1.0/24", 443)), 200, "")
	stack, err := compileStack(vpcTagRegion, "sg-tag-contract", `{"Resources":{
		"Vpc":{"Type":"AWS::EC2::VPC","Properties":{"CidrBlock":"10.92.0.0/16"}},
		"Group":{"Type":"AWS::EC2::SecurityGroup","Properties":{"VpcId":{"Ref":"Vpc"},"GroupDescription":"stack group"}}
	}}`, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.stacks.Create(stack); err != nil {
		t.Fatal(err)
	}
	var owned string
	for _, record := range stack.Resources {
		if record.LogicalID == "Group" {
			owned = record.PhysicalID
		}
	}

	exact := networkARN(vpcTagRegion, ec2SecurityGroupTagKind, group)
	for actor, statement := range map[string]string{
		"sg-tag-writer":   fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:CreateTags","Resource":%q}`, exact),
		"sg-tag-remover":  fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:DeleteTags","Resource":%q}`, exact),
		"sg-tag-vpc-only": fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:CreateTags","Resource":%q}`, networkARN(vpcTagRegion, "vpc", vpc)),
		"sg-tag-deny": fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:CreateTags","Resource":"*"},`+
			`{"Effect":"Deny","Action":"ec2:CreateTags","Resource":%q}`, exact),
	} {
		policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[` + statement + `]}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.g.Identities.Set(actor, policy); err != nil {
			t.Fatal(err)
		}
	}
	db := f.store.Database()
	before := replaceTestInventory(t, db)
	names := nativeSGNameRows(t, f)
	groups := describeTagFixtureSecurityGroups(t, f, vpc)
	add := vpcTagForm(ec2CreateVPCTag, group, "Name", "研修 & <public>")
	remove := vpcTagForm(ec2DeleteVPCTag, group, "Name")
	for _, actor := range []string{"sg-tag-vpc-only", "sg-tag-remover", "sg-tag-deny"} {
		f.expect(f.call(actor, vpcTagRegion, nil, add), 403, "UnauthorizedOperation")
	}
	f.expect(f.call("sg-tag-writer", vpcTagRegion, nil, remove), 403, "UnauthorizedOperation")
	f.expect(f.call("sg-tag-writer", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, peer, "Name", "other")), 403, "UnauthorizedOperation")
	// Authorization is decided on the requested ARN before the lookup, so a
	// caller without that permission cannot tell a missing group from a
	// stack-owned one.
	for _, id := range []string{"sg-0123456789abcdef0", owned} {
		f.expect(f.call("sg-tag-writer", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, id, "Name", "x")), 403, "UnauthorizedOperation")
		f.expect(f.call("sg-tag-remover", vpcTagRegion, nil, vpcTagForm(ec2DeleteVPCTag, id, "Name")), 403, "UnauthorizedOperation")
	}
	f.expect(f.call("", igwOther, nil, add), 400, "InvalidGroup.NotFound")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, "sg-0123456789abcdef0", "Name", "x")), 400, "InvalidGroup.NotFound")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, "sg-invalid", "Name", "x")), 400, "InvalidGroupId.Malformed")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, owned, "Name", "x")), 400, "UnsupportedOperation")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2DeleteVPCTag, owned, "Name")), 400, "UnsupportedOperation")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, group, "aws:reserved", "x")), 400, "InvalidParameterValue")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, group, "Name")), 400, "MissingParameter")
	bound := context.WithValue(t.Context(), consoleInstanceBoundaryKey{}, consoleInstanceBoundary{region: vpcTagRegion, instance: "i-00000000"})
	f.expect(f.call("", vpcTagRegion, bound, add), 403, "UnauthorizedOperation")
	both := vpcTagForm(ec2CreateVPCTag, group, "Name", "other")
	both.Set("ResourceId.2", "sg-0123456789abcdef0")
	f.expect(f.call("", vpcTagRegion, nil, both), 400, "InvalidGroup.NotFound")
	if !reflect.DeepEqual(before, replaceTestInventory(t, db)) || !reflect.DeepEqual(groups, describeTagFixtureSecurityGroups(t, f, vpc)) {
		t.Fatal("a refused tag request changed the network inventory")
	}

	assertVPCTagACK(t, f, "sg-tag-writer", add)
	assertVPCTagACK(t, f, "sg-tag-writer", vpcTagForm(ec2CreateVPCTag, group, "name", ""))
	// A delete naming a different value leaves the saved tag in place.
	assertVPCTagACK(t, f, "sg-tag-remover", vpcTagForm(ec2DeleteVPCTag, group, "Name", "other"))
	want := []ec2Tag{{"Name", "研修 & <public>"}, {"name", ""}}
	after := describeTagFixtureSecurityGroups(t, f, vpc)
	tagged := groups[group]
	tagged.Tags = want
	if !reflect.DeepEqual(after[group], tagged) || len(after[group].Ingress) != 1 {
		t.Fatalf("tag change altered the security group, its name or its rules: %+v", after[group])
	}
	if !reflect.DeepEqual(after[peer], groups[peer]) {
		t.Fatalf("tag change reached another security group: %+v", after[peer])
	}
	image := replaceTestInventory(t, db)
	assertVPCTagACK(t, f, "sg-tag-writer", add)
	if !reflect.DeepEqual(image, replaceTestInventory(t, db)) {
		t.Fatal("identical upsert modified the security group document")
	}
	key := [2]string{vpcTagRegion, group}
	var old, current EC2NetworkResource
	if json.Unmarshal([]byte(before[key][2]), &old) != nil || json.Unmarshal([]byte(image[key][2]), &current) != nil {
		t.Fatal("wrong inventory fixture")
	}
	old.Tags = map[string]string{"Name": "研修 & <public>", "name": ""}
	if !reflect.DeepEqual(old, current) || before[key][3] != image[key][3] {
		t.Fatal("tag write changed the security group's ownership, settings or revision")
	}
	delete(before, key)
	delete(image, key)
	if !reflect.DeepEqual(before, image) || !reflect.DeepEqual(names, nativeSGNameRows(t, f)) {
		t.Fatal("tag write changed another network row or a group name")
	}

	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f = vpcTagFileFixture(t, path)
	f.withRules()
	restarted := describeTagFixtureSecurityGroups(t, f, vpc)[group]
	if !reflect.DeepEqual(restarted.Tags, want) || len(restarted.Ingress) != 1 {
		t.Fatalf("group after restart = %+v", restarted)
	}
	assertVPCTagACK(t, f, "sg-tag-remover", remove)
	assertVPCTagACK(t, f, "", vpcTagForm(ec2DeleteVPCTag, group, "name", ""))
	if got := describeTagFixtureSecurityGroups(t, f, vpc)[group].Tags; len(got) != 0 {
		t.Fatalf("tags after removal = %+v", got)
	}
	// Tags never hold a group: rules and deletion keep their own checks.
	assertVPCTagACK(t, f, "", add)
	f.expect(f.call("", vpcTagRegion, nil, sgRuleRequest("RevokeSecurityGroupIngress", group, "10.91.1.0/24", 443)), 200, "")
	f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {"DeleteSecurityGroup"}, "GroupId": {group}}), 200, "")
	f.expect(f.call("", vpcTagRegion, nil, add), 400, "InvalidGroup.NotFound")
}

func TestEC2NativeSecurityGroupTagRefusesStoredDrift(t *testing.T) {
	claim := `INSERT INTO aws_cfn_ownership SELECT '` + stackResourceNamespace(vpcTagRegion, ec2SecurityGroupKind) + `','` +
		ec2SecurityGroupKind + `',?,id FROM aws_cfn_stacks LIMIT 1`
	for _, test := range []struct{ name, drift string }{
		// A field the decoder would drop is not normalized by a metadata-only rewrite.
		{"unknown document field", `UPDATE aws_ec2_network_resources SET document=json_set(document,'$.Unknown',1) WHERE id=?`},
		{"document disagrees with its row", `UPDATE aws_ec2_network_resources SET document=json_set(document,'$.Revision',7) WHERE id=?`},
		{"group carries a CIDR", `UPDATE aws_ec2_network_resources SET document=json_set(document,'$.CIDR','10.0.0.0/16') WHERE id=?`},
		{"group carries a reserved tag", `UPDATE aws_ec2_network_resources SET document=json_set(document,'$.Tags',json('{"aws:reserved":"x"}')) WHERE id=?`},
		{"group has no name row", `DELETE FROM aws_ec2_native_security_groups WHERE id=?`},
		{"group claimed by a stack", claim},
		{"parent VPC CIDR is outside the supported range", `UPDATE aws_ec2_network_resources SET document=json_set(document,'$.CIDR','10.0.0.0/8')
			WHERE id=(SELECT vpc_id FROM aws_ec2_native_security_groups WHERE id=?)`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := vpcTagFileFixture(t, filepath.Join(t.TempDir(), "sg-tag-drift.sqlite"))
			internetGatewayTestStack(t, f) // A saved stack that a stray claim can name.
			vpc := nativeRouteTableTestVPC(t, f.stacks, vpcTagRegion, "10.93.0.0/16")
			group := createSGForRuleTest(t, f, vpc, "drift")
			db := f.store.Database()
			if _, err := db.ExecContext(t.Context(), test.drift, group); err != nil {
				t.Fatal(err)
			}
			before := replaceTestInventory(t, db)
			names := nativeSGNameRows(t, f)
			f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, group, "Name", "x")), 500, "InternalError")
			f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2DeleteVPCTag, group, "Name")), 500, "InternalError")
			if !reflect.DeepEqual(before, replaceTestInventory(t, db)) || !reflect.DeepEqual(names, nativeSGNameRows(t, f)) {
				t.Fatal("refused drift changed the stored security group")
			}
		})
	}
}
