package aws

import (
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A flow log is only a setting: it claims no delivery, a resource that cannot have
// it does not stop the others, and it goes with its resource.
func TestEC2FlowLogs(t *testing.T) {
	_, call := ec2CatalogGateway(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:CreateFlowLogs","Resource":"*"}]}`)
	ok := func(action string, pairs ...string) string {
		t.Helper()
		return call(core.Administrator, 200, action, pairs...)
	}
	vpc := ec2Element(t, ok("CreateVpc", "CidrBlock", "10.0.0.0/16"), "vpcId")
	subnet := ec2Element(t, ok("CreateSubnet", "VpcId", vpc, "CidrBlock", "10.0.0.0/24"), "subnetId")
	eni := ec2Element(t, ok("CreateNetworkInterface", "SubnetId", subnet), "networkInterfaceId")
	log := func(kind, id string, more ...string) []string {
		return append([]string{"ResourceType", kind, "ResourceId.1", id, "TrafficType", "ALL"}, more...)
	}
	group := []string{"LogGroupName", "flows", "DeliverLogsPermissionArn", "arn:aws:iam::000000000000:role/flows"}
	bucket := []string{"LogDestinationType", "s3", "LogDestination", "arn:aws:s3:::flows/team-a/"}

	for _, bad := range [][]string{
		log("VPC", vpc), log("VPC", vpc, "LogGroupName", "flows"), log("VPC", vpc, "LogDestinationType", "s3", "LogDestination", "flows"),
		log("VPC", vpc, append(bucket, "LogFormat", "${srcaddr} ${password}")...), log("VPC", vpc, append(bucket, "MaxAggregationInterval", "61")...),
		log("VPC", vpc, append(group, "DestinationOptions.FileFormat", "parquet")...),
	} {
		call(core.Administrator, 400, "CreateFlowLogs", bad...)
	}
	call("builder", 403, "CreateFlowLogs", log("VPC", vpc, group...)...) // iam:PassRole is missing
	call("builder", 200, "CreateFlowLogs", log("VPC", vpc, append(bucket, "DestinationOptions.FileFormat", "parquet")...)...)
	made := ok("CreateFlowLogs", append(log("VPC", vpc, append(group, "ClientToken", "once")...), "ResourceId.2", "vpc-0123456789abcdef0")...)
	ec2Has(t, made, "<item>fl-", "<code>InvalidVpcID.NotFound</code>")
	if again := ok("CreateFlowLogs", append(log("VPC", vpc, append(group, "ClientToken", "once")...), "ResourceId.2", "vpc-0123456789abcdef0")...); strings.Contains(again, "AlreadyExists") {
		t.Fatal("a repeated request made another flow log", again)
	}
	ec2Has(t, ok("CreateFlowLogs", log("VPC", vpc, group...)...), "<code>FlowLogAlreadyExists</code>")
	ok("CreateFlowLogs", log("NetworkInterface", eni, bucket...)...)
	list := ok("DescribeFlowLogs", "Filter.1.Name", "resource-id", "Filter.1.Value.1", vpc)
	if ec2Has(t, list, "<flowLogStatus>ACTIVE</flowLogStatus>", "<fileFormat>parquet</fileFormat>", "<logGroupName>flows</logGroupName>", "${srcaddr} ${dstaddr}"); strings.Contains(list, "deliverLogsStatus") || strings.Contains(list, eni) {
		t.Fatal(list)
	}
	id := func(out string) string { return ec2Element(t, out, "flowLogId") }
	ec2Has(t, ok("DeleteFlowLogs", "FlowLogId.1", id(list), "FlowLogId.2", "fl-0123456789abcdef0"), "<code>InvalidFlowLogId.NotFound</code>")
	ok("DeleteNetworkInterface", "NetworkInterfaceId", eni)
	ok("DeleteSubnet", "SubnetId", subnet)
	ok("DeleteVpc", "VpcId", vpc)
	if left := ok("DescribeFlowLogs"); strings.Contains(left, "<flowLogId>") {
		t.Fatal("a flow log outlived its resource", left)
	}
}
