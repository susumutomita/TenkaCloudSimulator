package aws

import (
	"path/filepath"
	"reflect"
	"testing"
)

// A tag write rewrites one saved document, so it first proves that document
// still describes an unclaimed native gateway or custom route table. Saved
// state that fails that proof is refused as an internal error and kept as is.
func TestEC2NativeGatewayAndRouteTableTagsRefuseSavedStateDrift(t *testing.T) {
	gateway := func(t *testing.T, f ec2VPCFixture) string { return createTagFixtureGateway(t, f) }
	table := func(t *testing.T, f ec2VPCFixture) string {
		t.Helper()
		vpc := nativeRouteTableTestVPC(t, f.stacks, vpcTagRegion, "10.90.0.0/16")
		created, err := f.stacks.createNativeRouteTable(t.Context(), vpcTagRegion, ec2NativeRouteTableQuery{vpc: vpc})
		if err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	const (
		revision = `UPDATE aws_ec2_network_resources SET document=json_set(document,'$.Revision',7) WHERE id=?`
		cidr     = `UPDATE aws_ec2_network_resources SET document=json_set(document,'$.CIDR','10.0.0.0/16') WHERE id=?`
		reserved = `UPDATE aws_ec2_network_resources SET document=json_set(document,'$.Tags',json('{"aws:reserved":"x"}')) WHERE id=?`
	)
	claim := `INSERT INTO aws_cfn_ownership SELECT '` + stackResourceNamespace(vpcTagRegion, ec2RTGateway) + `','` + ec2RTGateway + `',?,id FROM aws_cfn_stacks LIMIT 1`
	for _, test := range []struct {
		name   string
		target func(*testing.T, ec2VPCFixture) string
		drift  string
	}{
		{"gateway document disagrees with its row", gateway, revision},
		{"gateway carries a CIDR", gateway, cidr},
		{"gateway carries a reserved tag", gateway, reserved},
		{"gateway claimed by a stack", gateway, claim},
		{"route table document disagrees with its row", table, revision},
		{"route table CIDR is not its VPC's", table, cidr},
		{"route table carries a reserved tag", table, reserved},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := vpcTagFileFixture(t, filepath.Join(t.TempDir(), "network-tag-drift.sqlite"))
			internetGatewayTestStack(t, f) // A saved stack that a stray claim can name.
			id := test.target(t, f)
			db := f.store.Database()
			if _, err := db.ExecContext(t.Context(), test.drift, id); err != nil {
				t.Fatal(err)
			}
			before := replaceTestInventory(t, db)
			f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, id, "Name", "x")), 500, "InternalError")
			f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2DeleteVPCTag, id, "Name")), 500, "InternalError")
			if !reflect.DeepEqual(before, replaceTestInventory(t, db)) {
				t.Fatal("a refused tag request changed the saved network state")
			}
		})
	}
}
