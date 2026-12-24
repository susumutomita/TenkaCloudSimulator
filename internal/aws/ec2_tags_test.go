package aws

import (
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// One request changes several tags of several resources, whichever store keeps
// them, and DescribeTags lists them all; a resource that cannot be changed
// leaves every other resource as it was.
func TestEC2TagsChangeResourcesOfEveryStoreTogether(t *testing.T) {
	gateway, call := ec2CatalogGateway(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:CreateTags","Resource":"arn:aws:ec2:us-east-1:000000000000:vpc/*"}]}`)
	const admin = core.Administrator
	vpc := ec2Element(t, call(admin, 200, "CreateVpc", "CidrBlock", "10.60.0.0/16"), "vpcId")
	acl := ec2Element(t, call(admin, 200, "CreateNetworkAcl", "VpcId", vpc), "networkAclId")
	volume := ec2Element(t, call(admin, 200, "CreateVolume", "AvailabilityZone", "us-east-1a", "Size", "1", "VolumeType", "gp3"), "volumeId")
	instance := ec2Element(t, call(admin, 200, "CreateVerifiedAccessInstance"), "verifiedAccessInstanceId")
	all := []string{"ResourceId.1", vpc, "ResourceId.2", acl, "ResourceId.3", volume, "ResourceId.4", instance}
	listed := func(pairs ...string) (rows []string) {
		t.Helper()
		answer := call(admin, 200, "DescribeTags", pairs...)
		for _, item := range strings.Split(answer, "<item>")[1:] {
			rows = append(rows, ec2Element(t, item, "resourceType")+" "+ec2Element(t, item, "key"))
		}
		return rows
	}
	change := func(principal string, status int, action string, ids []string, tags ...string) string {
		t.Helper()
		return call(principal, status, action, append(append([]string{}, ids...), tags...)...)
	}
	team := []string{"Tag.1.Key", "team", "Tag.1.Value", "blue", "Tag.2.Key", "stage", "Tag.2.Value", ""}

	change("builder", 403, "CreateTags", all, team...)
	change(admin, 412, "CreateTags", all, append([]string{"DryRun", "true"}, team...)...)
	change(admin, 400, "CreateTags", append([]string{"ResourceId.5", "acl-0123456789abcdef0"}, all...), team...)
	if rows := listed(); rows != nil {
		t.Fatal("a refused request left tags", rows)
	}
	change(admin, 200, "CreateTags", all, team...)
	if rows := listed("Filter.1.Name", "tag:team", "Filter.1.Value.1", "bl*"); len(rows) != 4 {
		t.Fatal(rows)
	}
	if rows := listed("Filter.1.Name", "resource-type", "Filter.1.Value.1", "network-acl"); !reflect.DeepEqual(rows, []string{"network-acl stage", "network-acl team"}) {
		t.Fatal(rows)
	}
	first := call(admin, 200, "DescribeTags", "MaxResults", "5")
	second := call(admin, 200, "DescribeTags", "MaxResults", "5", "NextToken", ec2Element(t, first, "nextToken"))
	if strings.Count(first, "<item>") != 5 || strings.Count(second, "<item>") != 3 || strings.Contains(second, "nextToken") {
		t.Fatal(first, second)
	}
	call(admin, 400, "DescribeTags", "MaxResults", "6", "NextToken", "not-a-token")

	change(admin, 200, "DeleteTags", all, "Tag.1.Key", "team", "Tag.1.Value", "red", "Tag.2.Key", "stage")
	if rows := listed(); len(rows) != 4 {
		t.Fatal(rows)
	}
	change(admin, 200, "DeleteTags", all)
	if rows := listed(); rows != nil {
		t.Fatal("DeleteTags without a tag deletes every tag", rows)
	}
	form := url.Values{}
	if _, failure := parseEC2NativeTag(ec2DeleteVPCTag, form); failure == nil {
		t.Fatal("a tag request without a resource was accepted")
	}
	_ = gateway
}
