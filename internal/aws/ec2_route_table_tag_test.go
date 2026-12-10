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

func describeTagFixtureRouteTables(t *testing.T, f ec2VPCFixture) map[string]ec2RouteTableRead {
	t.Helper()
	body := f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {"DescribeRouteTables"}}), 200, "")
	var out ec2DescribeRouteTablesResponse
	if err := xml.Unmarshal([]byte(body), &out); err != nil || out.RequestID == "" {
		t.Fatalf("DescribeRouteTables result: %v / %s", err, body)
	}
	rows := make(map[string]ec2RouteTableRead, len(out.Tables))
	for _, table := range out.Tables {
		rows[table.ID] = table
	}
	return rows
}

func TestEC2NativeRouteTableTagsKeepRoutesAssociationsAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rtb-tags.sqlite")
	f := vpcTagFileFixture(t, path)
	vpc, q := routeAssocFixture(t, f.stacks, vpcTagRegion, "10.87.0.0/16", "10.87.1.0/24")
	table := q.table
	peer, err := f.stacks.createNativeRouteTable(t.Context(), vpcTagRegion, ec2NativeRouteTableQuery{vpc: vpc})
	if err != nil {
		t.Fatal(err)
	}
	f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {"AssociateRouteTable"}, "RouteTableId": {table}, "SubnetId": {q.subnet}}), 200, "")
	main := nativeMainTableID(vpcTagRegion, vpc)
	stack, err := compileStack(vpcTagRegion, "rtb-tag-contract", `{"Resources":{
		"Vpc":{"Type":"AWS::EC2::VPC","Properties":{"CidrBlock":"10.88.0.0/16"}},
		"Table":{"Type":"AWS::EC2::RouteTable","Properties":{"VpcId":{"Ref":"Vpc"}}}
	}}`, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.stacks.Create(stack); err != nil {
		t.Fatal(err)
	}
	var owned string
	for _, record := range stack.Resources {
		if record.LogicalID == "Table" {
			owned = record.PhysicalID
		}
	}

	exact := networkARN(vpcTagRegion, ec2RouteTableTagKind, table)
	for actor, statement := range map[string]string{
		"rtb-tag-writer":   fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:CreateTags","Resource":%q}`, exact),
		"rtb-tag-remover":  fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:DeleteTags","Resource":%q}`, exact),
		"rtb-tag-vpc-only": fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:CreateTags","Resource":%q}`, networkARN(vpcTagRegion, "vpc", vpc)),
		"rtb-tag-deny": fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:CreateTags","Resource":"*"},`+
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
	tables := describeTagFixtureRouteTables(t, f)
	add := vpcTagForm(ec2CreateVPCTag, table, "Name", "研修 & <public>")
	remove := vpcTagForm(ec2DeleteVPCTag, table, "Name")
	for _, actor := range []string{"rtb-tag-vpc-only", "rtb-tag-remover", "rtb-tag-deny"} {
		f.expect(f.call(actor, vpcTagRegion, nil, add), 403, "UnauthorizedOperation")
	}
	f.expect(f.call("rtb-tag-writer", vpcTagRegion, nil, remove), 403, "UnauthorizedOperation")
	f.expect(f.call("rtb-tag-writer", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, peer.ID, "Name", "other")), 403, "UnauthorizedOperation")
	f.expect(f.call("", igwOther, nil, add), 400, "InvalidRouteTableID.NotFound")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, "rtb-0123456789abcdef0", "Name", "x")), 400, "InvalidRouteTableID.NotFound")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, "rtb-invalid", "Name", "x")), 400, "InvalidRouteTableID.Malformed")
	for _, refused := range []string{owned, main} {
		f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, refused, "Name", "x")), 400, "UnsupportedOperation")
		f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2DeleteVPCTag, refused, "Name")), 400, "UnsupportedOperation")
	}
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, table, "aws:reserved", "x")), 400, "InvalidParameterValue")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, table, "Name")), 400, "MissingParameter")
	bound := context.WithValue(t.Context(), consoleInstanceBoundaryKey{}, consoleInstanceBoundary{region: vpcTagRegion, instance: "i-00000000"})
	f.expect(f.call("", vpcTagRegion, bound, add), 403, "UnauthorizedOperation")
	both := vpcTagForm(ec2CreateVPCTag, table, "Name", "other")
	both.Set("ResourceId.2", peer.ID)
	f.expect(f.call("", vpcTagRegion, nil, both), 400, "UnsupportedOperation")
	if !reflect.DeepEqual(before, replaceTestInventory(t, db)) || !reflect.DeepEqual(tables, describeTagFixtureRouteTables(t, f)) {
		t.Fatal("a refused tag request changed the network inventory")
	}

	assertVPCTagACK(t, f, "rtb-tag-writer", add)
	assertVPCTagACK(t, f, "rtb-tag-writer", vpcTagForm(ec2CreateVPCTag, table, "name", ""))
	// A delete naming a different value leaves the saved tag in place.
	assertVPCTagACK(t, f, "rtb-tag-remover", vpcTagForm(ec2DeleteVPCTag, table, "Name", "other"))
	want := []ec2Tag{{"Name", "研修 & <public>"}, {"name", ""}}
	after := describeTagFixtureRouteTables(t, f)
	tagged := tables[table]
	tagged.Tags = want
	if !reflect.DeepEqual(after[table], tagged) || len(after[table].Associations) != 1 || after[table].Associations[0].Subnet != q.subnet {
		t.Fatalf("tag change altered the route table, its routes or its association: %+v", after[table])
	}
	for _, id := range []string{peer.ID, owned, main} {
		if !reflect.DeepEqual(after[id], tables[id]) {
			t.Fatalf("tag change reached another route table: %+v", after[id])
		}
	}
	image := replaceTestInventory(t, db)
	assertVPCTagACK(t, f, "rtb-tag-writer", add)
	if !reflect.DeepEqual(image, replaceTestInventory(t, db)) {
		t.Fatal("identical upsert modified the route table document")
	}
	key := [2]string{vpcTagRegion, table}
	var old, current EC2NetworkResource
	if json.Unmarshal([]byte(before[key][2]), &old) != nil || json.Unmarshal([]byte(image[key][2]), &current) != nil {
		t.Fatal("wrong inventory fixture")
	}
	old.Tags = map[string]string{"Name": "研修 & <public>", "name": ""}
	if !reflect.DeepEqual(old, current) || before[key][3] != image[key][3] {
		t.Fatal("tag write changed the route table's ownership, settings or revision")
	}
	delete(before, key)
	delete(image, key)
	if !reflect.DeepEqual(before, image) {
		t.Fatal("tag write changed another network row, a route or the association")
	}

	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f = vpcTagFileFixture(t, path)
	if got := describeTagFixtureRouteTables(t, f)[table].Tags; !reflect.DeepEqual(got, want) {
		t.Fatalf("tags after restart = %+v", got)
	}
	assertVPCTagACK(t, f, "rtb-tag-remover", remove)
	assertVPCTagACK(t, f, "", vpcTagForm(ec2DeleteVPCTag, table, "name", ""))
	if got := describeTagFixtureRouteTables(t, f)[table].Tags; len(got) != 0 {
		t.Fatalf("tags after removal = %+v", got)
	}
	// Tags never hold a route table: the ordinary association and delete rules still apply.
	assertVPCTagACK(t, f, "", add)
	f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {"DeleteRouteTable"}, "RouteTableId": {table}}), 400, "DependencyViolation")
	association := describeTagFixtureRouteTables(t, f)[table].Associations[0].ID
	f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {"DisassociateRouteTable"}, "AssociationId": {association}}), 200, "")
	f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {"DeleteRouteTable"}, "RouteTableId": {table}}), 200, "")
	f.expect(f.call("", vpcTagRegion, nil, add), 400, "InvalidRouteTableID.NotFound")
}

func TestEC2NativeRouteTableTagRefusesStoredDrift(t *testing.T) {
	f := vpcTagFileFixture(t, filepath.Join(t.TempDir(), "rtb-tag-drift.sqlite"))
	vpc := nativeRouteTableTestVPC(t, f.stacks, vpcTagRegion, "10.89.0.0/16")
	table, err := f.stacks.createNativeRouteTable(t.Context(), vpcTagRegion, ec2NativeRouteTableQuery{vpc: vpc})
	if err != nil {
		t.Fatal(err)
	}
	db := f.store.Database()
	// A saved document carrying a field the decoder would drop is not
	// normalized by a metadata-only rewrite.
	if _, err := db.ExecContext(t.Context(), `UPDATE aws_ec2_network_resources SET document=json_set(document,'$.Unknown',1) WHERE id=?`, table.ID); err != nil {
		t.Fatal(err)
	}
	before := replaceTestInventory(t, db)
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, table.ID, "Name", "x")), 500, "InternalError")
	if !reflect.DeepEqual(before, replaceTestInventory(t, db)) {
		t.Fatal("refused drift changed the stored route table")
	}
}
