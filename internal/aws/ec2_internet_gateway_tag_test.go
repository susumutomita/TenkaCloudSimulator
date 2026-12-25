package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func createTagFixtureGateway(t *testing.T, f ec2VPCFixture) string {
	t.Helper()
	body := f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {ec2CreateInternetGateway}}), 200, "")
	created := internetGatewayTestXML(t, body, ec2CreateInternetGateway).Gateway
	if created == nil || !ec2InternetGatewayID.MatchString(created.ID) {
		t.Fatal(body)
	}
	return created.ID
}

func describeTagFixtureGateways(t *testing.T, f ec2VPCFixture) map[string]ec2InternetGateway {
	t.Helper()
	body := f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {ec2DescribeInternetGateway}}), 200, "")
	out := map[string]ec2InternetGateway{}
	for _, gw := range internetGatewayTestXML(t, body, ec2DescribeInternetGateway).Gateways.Items {
		out[gw.ID] = gw
	}
	return out
}

func TestEC2NativeInternetGatewayTagsKeepAttachmentOwnershipAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "igw-tags.sqlite")
	f := vpcTagFileFixture(t, path)
	_, stackAttached, stackDetached, _ := internetGatewayTestStack(t, f)
	vpc := f.create("", url.Values{"CidrBlock": {"10.86.0.0/16"}}).ID
	gw := createTagFixtureGateway(t, f)
	peer := createTagFixtureGateway(t, f)
	f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {"AttachInternetGateway"}, "InternetGatewayId": {gw}, "VpcId": {vpc}}), 200, "")
	// A default route points at the gateway for the whole test.
	table := nativeDefaultRouteTestTable(t, f, vpc)
	expectNativeDefaultRoute(t, f, "", vpcTagRegion, "CreateRoute", table, ec2NativeDefaultCIDR, gw)

	exact := networkARN(vpcTagRegion, ec2InternetGatewayARNKind, gw)
	for actor, statement := range map[string]string{
		"igw-tag-writer":   fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:CreateTags","Resource":%q}`, exact),
		"igw-tag-remover":  fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:DeleteTags","Resource":%q}`, exact),
		"igw-tag-vpc-only": fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:CreateTags","Resource":%q}`, networkARN(vpcTagRegion, "vpc", vpc)),
		"igw-tag-deny": fmt.Sprintf(`{"Effect":"Allow","Action":"ec2:CreateTags","Resource":"*"},`+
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
	gateways := describeTagFixtureGateways(t, f)
	add := vpcTagForm(ec2CreateVPCTag, gw, "Name", "研修 & <gateway>")
	remove := vpcTagForm(ec2DeleteVPCTag, gw, "Name")
	for _, actor := range []string{"igw-tag-vpc-only", "igw-tag-remover", "igw-tag-deny"} {
		f.expect(f.call(actor, vpcTagRegion, nil, add), 403, "UnauthorizedOperation")
	}
	f.expect(f.call("igw-tag-writer", vpcTagRegion, nil, remove), 403, "UnauthorizedOperation")
	f.expect(f.call("igw-tag-writer", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, peer, "Name", "other")), 403, "UnauthorizedOperation")
	f.expect(f.call("igw-tag-writer", igwOther, nil, add), 403, "UnauthorizedOperation")
	f.expect(f.call("", igwOther, nil, add), 400, "InvalidInternetGatewayID.NotFound")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, "igw-0123456789abcdef0", "Name", "x")), 400, "InvalidInternetGatewayID.NotFound")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, "igw-invalid", "Name", "x")), 400, "InvalidInternetGatewayID.Malformed")
	for _, owned := range []string{stackAttached, stackDetached} {
		f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, owned, "Name", "x")), 400, "UnsupportedOperation")
		f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2DeleteVPCTag, owned, "Name")), 400, "UnsupportedOperation")
	}
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, gw, "aws:reserved", "x")), 400, "InvalidParameterValue")
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, gw, "Name")), 400, "MissingParameter")
	bound := context.WithValue(t.Context(), consoleInstanceBoundaryKey{}, consoleInstanceBoundary{region: vpcTagRegion, instance: "i-00000000"})
	f.expect(f.call("", vpcTagRegion, bound, add), 403, "UnauthorizedOperation")
	both := vpcTagForm(ec2CreateVPCTag, gw, "Name", "other")
	both.Set("ResourceId.2", "igw-0123456789abcdef0")
	f.expect(f.call("", vpcTagRegion, nil, both), 400, "InvalidInternetGatewayID.NotFound")
	if !reflect.DeepEqual(before, replaceTestInventory(t, db)) || !reflect.DeepEqual(gateways, describeTagFixtureGateways(t, f)) {
		t.Fatal("a refused tag request changed the network inventory")
	}

	assertVPCTagACK(t, f, "igw-tag-writer", add)
	assertVPCTagACK(t, f, "igw-tag-writer", vpcTagForm(ec2CreateVPCTag, gw, "name", ""))
	// A delete naming a different value leaves the saved tag in place.
	assertVPCTagACK(t, f, "igw-tag-remover", vpcTagForm(ec2DeleteVPCTag, gw, "Name", "other"))
	want := []ec2Tag{{"Name", "研修 & <gateway>"}, {"name", ""}}
	after := describeTagFixtureGateways(t, f)
	tagged := gateways[gw]
	tagged.Tags = want
	if !reflect.DeepEqual(after[gw], tagged) || !reflect.DeepEqual(after[gw].Attachments, []ec2GatewayAttachment{{vpc, "available"}}) {
		t.Fatalf("tag change altered the gateway or its attachment: %+v", after[gw])
	}
	for _, id := range []string{peer, stackAttached, stackDetached} {
		if !reflect.DeepEqual(after[id], gateways[id]) {
			t.Fatalf("tag change reached another gateway: %+v", after[id])
		}
	}
	image := replaceTestInventory(t, db)
	assertVPCTagACK(t, f, "igw-tag-writer", add)
	if !reflect.DeepEqual(image, replaceTestInventory(t, db)) {
		t.Fatal("identical upsert modified the gateway document")
	}
	key := [2]string{vpcTagRegion, gw}
	var old, current EC2NetworkResource
	if json.Unmarshal([]byte(before[key][2]), &old) != nil || json.Unmarshal([]byte(image[key][2]), &current) != nil {
		t.Fatal("wrong inventory fixture")
	}
	old.Tags = map[string]string{"Name": "研修 & <gateway>", "name": ""}
	if !reflect.DeepEqual(old, current) || before[key][3] != image[key][3] {
		t.Fatal("tag write changed the gateway's ownership, settings or revision")
	}
	delete(before, key)
	delete(image, key)
	if !reflect.DeepEqual(before, image) {
		t.Fatal("tag write changed another network row or the attachment")
	}

	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f = vpcTagFileFixture(t, path)
	if got := describeTagFixtureGateways(t, f)[gw].Tags; !reflect.DeepEqual(got, want) {
		t.Fatalf("tags after restart = %+v", got)
	}
	assertVPCTagACK(t, f, "igw-tag-remover", remove)
	assertVPCTagACK(t, f, "", vpcTagForm(ec2DeleteVPCTag, gw, "name", ""))
	if got := describeTagFixtureGateways(t, f)[gw].Tags; len(got) != 0 {
		t.Fatalf("tags after removal = %+v", got)
	}
	// The route still names the gateway after the tag writes and the restart,
	// and it holds the gateway as before.
	expectExactNativeDefaultRoute(t, f, url.Values{"RouteTableId.1": {table}}, table, vpc, gw)
	f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {"DetachInternetGateway"}, "InternetGatewayId": {gw}, "VpcId": {vpc}}), 400, "DependencyViolation")
	expectNativeDefaultRoute(t, f, "", vpcTagRegion, "DeleteRoute", table, ec2NativeDefaultCIDR, "")
	// Tags never hold a gateway: the ordinary detach and delete still apply.
	f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {ec2DeleteInternetGateway}, "InternetGatewayId": {gw}}), 400, "DependencyViolation")
	f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {"DetachInternetGateway"}, "InternetGatewayId": {gw}, "VpcId": {vpc}}), 200, "")
	f.expect(f.call("", vpcTagRegion, nil, url.Values{"Action": {ec2DeleteInternetGateway}, "InternetGatewayId": {gw}}), 200, "")
	f.expect(f.call("", vpcTagRegion, nil, add), 400, "InvalidInternetGatewayID.NotFound")
}

func TestEC2NativeInternetGatewayTagRefusesStoredDrift(t *testing.T) {
	f := vpcTagFileFixture(t, filepath.Join(t.TempDir(), "igw-tag-drift.sqlite"))
	gw := createTagFixtureGateway(t, f)
	db := f.store.Database()
	// A saved document carrying a field the gateway decoder would drop is not
	// normalized by a metadata-only rewrite.
	if _, err := db.ExecContext(t.Context(), `UPDATE aws_ec2_network_resources SET document=json_set(document,'$.Unknown',1) WHERE id=?`, gw); err != nil {
		t.Fatal(err)
	}
	before := replaceTestInventory(t, db)
	f.expect(f.call("", vpcTagRegion, nil, vpcTagForm(ec2CreateVPCTag, gw, "Name", "x")), 500, "InternalError")
	if !reflect.DeepEqual(before, replaceTestInventory(t, db)) {
		t.Fatal("refused drift changed the stored gateway")
	}
}
