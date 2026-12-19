package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const efsAccount = "000000000000"

// efsNet is an in-memory stand-in for the native EC2 bridge: subnets with
// their VPC, zone and CIDR, and security groups with their VPC.
type efsNet struct {
	subnets map[string]EFSSubnet
	groups  map[string]string
	calls   int
}

func (n *efsNet) resolve(_ context.Context, tx *sql.Tx, req EFSNetworkRequest) (EFSSubnet, error) {
	n.calls++
	if tx == nil {
		return EFSSubnet{}, fmt.Errorf("EFS network resolved outside a transaction")
	}
	vpc := req.VPCID
	var out EFSSubnet
	if req.SubnetID != "" {
		s, ok := n.subnets[req.Region+"/"+req.SubnetID]
		if !ok {
			return out, &EFSNetworkProblem{Code: "SubnetNotFound", Message: "no subnet " + req.SubnetID}
		}
		out, vpc = s, s.VPCID
	}
	for _, g := range req.SecurityGroupIDs {
		if n.groups[req.Region+"/"+g] != vpc {
			return out, &EFSNetworkProblem{Code: "SecurityGroupNotFound", Message: "no group " + g}
		}
	}
	return out, nil
}

const (
	subnetA  = "subnet-0000000a"
	subnetB  = "subnet-0000000b"
	subnetC  = "subnet-0000000c"
	subnetV2 = "subnet-000000d2"
	subnetV6 = "subnet-000000e6"
)

func efsManyTags(n int) []any {
	tags := make([]any, 0, n)
	for i := range n {
		tags = append(tags, map[string]any{"Key": fmt.Sprint("t", i), "Value": "v"})
	}
	return tags
}

func efsHarness(t *testing.T) (*harness, *efsNet) {
	t.Helper()
	h := newHarness(t, efs)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	n := &efsNet{
		subnets: map[string]EFSSubnet{
			"us-east-1/" + subnetA:  {VPCID: "vpc-1", AvailabilityZone: "us-east-1a", CIDR: "10.0.1.0/24"},
			"us-east-1/" + subnetB:  {VPCID: "vpc-1", AvailabilityZone: "us-east-1b", CIDR: "10.0.2.0/24"},
			"us-east-1/" + subnetC:  {VPCID: "vpc-1", AvailabilityZone: "us-east-1c", CIDR: "10.0.3.0/28"},
			"us-east-1/" + subnetV2: {VPCID: "vpc-2", AvailabilityZone: "us-east-1b", CIDR: "10.9.0.0/24"},
			"us-east-1/" + subnetV6: {VPCID: "vpc-1", AvailabilityZone: "us-east-1c", CIDR: "fd00::/64"},
		},
		groups: map[string]string{"us-east-1/sg-00000001": "vpc-1", "us-east-1/sg-00000002": "vpc-1", "us-east-1/sg-00000003": "vpc-1", "us-east-1/sg-00000004": "vpc-1",
			"us-east-1/sg-00000005": "vpc-1", "us-east-1/sg-00000006": "vpc-1", "us-east-1/sg-00000009": "vpc-2"},
	}
	h.engine.cfg.EFSNetwork = n.resolve
	return h, n
}

func efsCall(h *harness, region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "elasticfilesystem", region)
	return h.do(req)
}

func efsDo(h *harness, method, path string, input any) reply {
	h.t.Helper()
	return efsCall(h, "us-east-1", method, path, input)
}

func efsCreateFS(t *testing.T, h *harness, token string, extra map[string]any) map[string]any {
	t.Helper()
	input := map[string]any{"CreationToken": token}
	for k, v := range extra {
		input[k] = v
	}
	r := efsDo(h, "POST", "/2015-02-01/file-systems", input)
	expect(t, r, 201, "")
	return r.body
}

func efsCreateMT(h *harness, fs, subnet string, extra map[string]any) reply {
	h.t.Helper()
	input := map[string]any{"FileSystemId": fs, "SubnetId": subnet, "SecurityGroups": []any{"sg-00000001"}}
	for k, v := range extra {
		input[k] = v
	}
	return efsDo(h, "POST", "/2015-02-01/mount-targets", input)
}

func efsRows(t *testing.T, h *harness) string {
	t.Helper()
	var out strings.Builder
	for _, q := range []string{
		"SELECT kind||'|'||id||'|'||document||'|'||tags||'|'||generation FROM aws_catalog_resources WHERE service='efs' ORDER BY seq",
		"SELECT id||'|'||file_system||'|'||ip||'|'||groups FROM aws_efs_mount_targets ORDER BY seq",
	} {
		rows, err := h.db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out.WriteString(s + "\n")
		}
		rows.Close()
	}
	return out.String()
}

func efsErrorBody(t *testing.T, r reply, code string) {
	t.Helper()
	if r.body["ErrorCode"] != code || r.code() != code {
		t.Fatalf("error body for %s: %s", code, r.raw)
	}
}

func TestEFSFileSystemAccessPointAndMountTargetWorkflowOverHTTP(t *testing.T) {
	h, _ := efsHarness(t)
	fs := efsCreateFS(t, h, "tok-1", map[string]any{"Encrypted": true, "Tags": []any{map[string]any{"Key": "Name", "Value": "shared"}, map[string]any{"Key": "team", "Value": "a"}}})
	id := str(fs["FileSystemId"])
	arn := "arn:aws:elasticfilesystem:us-east-1:" + efsAccount + ":file-system/" + id
	if !efsFileSystemID.MatchString(id) || len(id) != 20 || fs["FileSystemArn"] != arn || fs["LifeCycleState"] != "available" || fs["CreationToken"] != "tok-1" ||
		fs["Name"] != "shared" || fs["OwnerId"] != efsAccount || fs["PerformanceMode"] != "generalPurpose" || fs["ThroughputMode"] != "bursting" ||
		fs["NumberOfMountTargets"] != json.Number("0") || fs["Encrypted"] != true {
		t.Fatalf("created %v", fs)
	}
	if ts, ok := fs["CreationTime"].(json.Number); !ok || ts.String() != "1793966400.123" {
		t.Fatalf("CreationTime wire value %#v", fs["CreationTime"])
	}
	if tags := fs["Tags"].([]any); len(tags) != 2 || tags[0].(map[string]any)["Key"] != "Name" {
		t.Fatalf("tags %v", fs["Tags"])
	}

	ap := efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "ap-1", "FileSystemId": arn,
		"PosixUser":     map[string]any{"Uid": 1000, "Gid": 1000, "SecondaryGids": []any{2000}},
		"RootDirectory": map[string]any{"Path": "/data/app", "CreationInfo": map[string]any{"OwnerUid": 1000, "OwnerGid": 1000, "Permissions": "0755"}},
		"Tags":          []any{map[string]any{"Key": "Name", "Value": "app"}}})
	expect(t, ap, 200, "")
	apID := str(ap.body["AccessPointId"])
	if !efsAccessPointID.MatchString(apID) || ap.body["FileSystemId"] != id || ap.body["Name"] != "app" || ap.body["LifeCycleState"] != "available" ||
		ap.body["AccessPointArn"] != "arn:aws:elasticfilesystem:us-east-1:"+efsAccount+":access-point/"+apID ||
		ap.body["PosixUser"].(map[string]any)["Uid"] != json.Number("1000") || ap.body["RootDirectory"].(map[string]any)["Path"] != "/data/app" {
		t.Fatalf("access point %v", ap.body)
	}

	mt := efsCreateMT(h, id, subnetA, map[string]any{"SecurityGroups": []any{"sg-00000001", "sg-00000002"}})
	expect(t, mt, 200, "")
	mtID := str(mt.body["MountTargetId"])
	if !strings.HasPrefix(mtID, "fsmt-") || len(mtID) != 22 || mt.body["IpAddress"] != "10.0.1.4" || mt.body["VpcId"] != "vpc-1" ||
		mt.body["AvailabilityZoneName"] != "us-east-1a" || mt.body["LifeCycleState"] != "available" || mt.body["FileSystemId"] != id || mt.body["OwnerId"] != efsAccount {
		t.Fatalf("mount target %v", mt.body)
	}
	if _, ok := mt.body["NetworkInterfaceId"]; ok {
		t.Fatalf("no network interface exists: %v", mt.body)
	}
	described := efsDo(h, "GET", "/2015-02-01/file-systems?FileSystemId="+id, nil)
	expect(t, described, 200, "")
	if got := described.body["FileSystems"].([]any)[0].(map[string]any); got["NumberOfMountTargets"] != json.Number("1") {
		t.Fatalf("mount target count %v", got)
	}
	groups := efsDo(h, "GET", "/2015-02-01/mount-targets/"+mtID+"/security-groups", nil)
	if g := groups.body["SecurityGroups"].([]any); len(g) != 2 || g[1] != "sg-00000002" {
		t.Fatalf("groups %v", groups.body)
	}
	expect(t, efsDo(h, "PUT", "/2015-02-01/mount-targets/"+mtID+"/security-groups", map[string]any{"SecurityGroups": []any{"sg-00000003"}}), 204, "")
	if g := efsDo(h, "GET", "/2015-02-01/mount-targets/"+mtID+"/security-groups", nil).body["SecurityGroups"].([]any); len(g) != 1 || g[0] != "sg-00000003" {
		t.Fatalf("modified groups %v", g)
	}
	byAP := efsDo(h, "GET", "/2015-02-01/mount-targets?AccessPointId="+apID, nil)
	if list := byAP.body["MountTargets"].([]any); len(list) != 1 || list[0].(map[string]any)["MountTargetId"] != mtID {
		t.Fatalf("by access point %v", byAP.body)
	}
	byID := efsDo(h, "GET", "/2015-02-01/mount-targets?MountTargetId="+mtID, nil)
	if list := byID.body["MountTargets"].([]any); len(list) != 1 {
		t.Fatalf("by mount target %v", byID.body)
	}

	updated := efsDo(h, "PUT", "/2015-02-01/file-systems/"+id, map[string]any{"ThroughputMode": "provisioned", "ProvisionedThroughputInMibps": 128.5})
	expect(t, updated, 202, "")
	if updated.body["ThroughputMode"] != "provisioned" || updated.body["ProvisionedThroughputInMibps"] != json.Number("128.5") || updated.body["NumberOfMountTargets"] != json.Number("1") {
		t.Fatalf("updated %v", updated.body)
	}
	protection := efsDo(h, "PUT", "/2015-02-01/file-systems/"+id+"/protection", map[string]any{"ReplicationOverwriteProtection": "DISABLED"})
	if protection.status != 200 || protection.body["ReplicationOverwriteProtection"] != "DISABLED" {
		t.Fatalf("protection %v", protection.raw)
	}
	if got := efsDo(h, "GET", "/2015-02-01/file-systems?FileSystemId="+id, nil).body["FileSystems"].([]any)[0].(map[string]any); got["FileSystemProtection"].(map[string]any)["ReplicationOverwriteProtection"] != "DISABLED" {
		t.Fatalf("protection not stored %v", got)
	}

	expect(t, efsDo(h, "POST", "/2015-02-01/resource-tags/"+apID, map[string]any{"Tags": []any{map[string]any{"Key": "stage", "Value": "dev"}}}), 200, "")
	expect(t, efsDo(h, "DELETE", "/2015-02-01/resource-tags/"+url.PathEscape(arn)+"?tagKeys=team", nil), 200, "")
	tags := efsDo(h, "GET", "/2015-02-01/resource-tags/"+id, nil)
	if list := tags.body["Tags"].([]any); len(list) != 1 || list[0].(map[string]any)["Key"] != "Name" {
		t.Fatalf("file system tags %v", tags.body)
	}
	if list := efsDo(h, "GET", "/2015-02-01/resource-tags/"+apID, nil).body["Tags"].([]any); len(list) != 2 {
		t.Fatalf("access point tags %v", list)
	}

	inUse := efsDo(h, "DELETE", "/2015-02-01/file-systems/"+id, nil)
	expect(t, inUse, 409, "FileSystemInUse")
	efsErrorBody(t, inUse, "FileSystemInUse")
	expect(t, efsDo(h, "DELETE", "/2015-02-01/mount-targets/"+mtID, nil), 204, "")
	expect(t, efsDo(h, "DELETE", "/2015-02-01/file-systems/"+id, nil), 409, "FileSystemInUse")
	expect(t, efsDo(h, "DELETE", "/2015-02-01/access-points/"+apID, nil), 204, "")
	expect(t, efsDo(h, "DELETE", "/2015-02-01/access-points/"+apID, nil), 404, "AccessPointNotFound")
	expect(t, efsDo(h, "DELETE", "/2015-02-01/file-systems/"+url.PathEscape(arn), nil), 204, "")
	missing := efsDo(h, "GET", "/2015-02-01/file-systems?FileSystemId="+id, nil)
	expect(t, missing, 404, "FileSystemNotFound")
	efsErrorBody(t, missing, "FileSystemNotFound")
	if rows := efsRows(t, h); rows != "" {
		t.Fatalf("rows left after cleanup:\n%s", rows)
	}
}

func TestEFSCreationTokensAndClientTokensAreUniquePerRegion(t *testing.T) {
	h, _ := efsHarness(t)
	fs := efsCreateFS(t, h, "same", nil)
	again := efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "same", "Encrypted": true})
	expect(t, again, 409, "FileSystemAlreadyExists")
	if again.body["FileSystemId"] != fs["FileSystemId"] || again.body["ErrorCode"] != "FileSystemAlreadyExists" {
		t.Fatalf("already exists body %s", again.raw)
	}
	expect(t, efsCall(h, "ap-northeast-1", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "same"}), 201, "")
	byToken := efsDo(h, "GET", "/2015-02-01/file-systems?CreationToken=same", nil)
	if list := byToken.body["FileSystems"].([]any); len(list) != 1 || list[0].(map[string]any)["FileSystemId"] != fs["FileSystemId"] {
		t.Fatalf("by token %v", byToken.body)
	}
	if list := efsDo(h, "GET", "/2015-02-01/file-systems?CreationToken=other", nil).body["FileSystems"].([]any); len(list) != 0 {
		t.Fatalf("unknown token %v", list)
	}
	if list := efsDo(h, "GET", "/2015-02-01/file-systems?CreationToken=other&FileSystemId="+str(fs["FileSystemId"]), nil).body["FileSystems"].([]any); len(list) != 0 {
		t.Fatalf("token and ID that disagree %v", list)
	}
	ap := efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "c", "FileSystemId": fs["FileSystemId"]})
	expect(t, ap, 200, "")
	dup := efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "c", "FileSystemId": fs["FileSystemId"]})
	expect(t, dup, 409, "AccessPointAlreadyExists")
	if dup.body["AccessPointId"] != ap.body["AccessPointId"] || dup.body["ErrorCode"] != "AccessPointAlreadyExists" {
		t.Fatalf("access point exists body %s", dup.raw)
	}
}

func TestEFSRefusalsLeaveStateUnchanged(t *testing.T) {
	h, _ := efsHarness(t)
	fs := efsCreateFS(t, h, "base", map[string]any{"Tags": []any{map[string]any{"Key": "own", "Value": "1"}}})
	id := str(fs["FileSystemId"])
	before := efsRows(t, h)
	long := strings.Repeat("d", 20)
	for _, c := range []struct {
		name, method, path string
		input              any
		status             int
		code               string
	}{
		{"backup true", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "Backup": true}, 400, "BadRequest"},
		{"one zone without backup", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "AvailabilityZoneName": "us-east-1a"}, 400, "BadRequest"},
		{"unknown zone", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "AvailabilityZoneName": "us-east-1d", "Backup": false}, 400, "UnsupportedAvailabilityZone"},
		{"zone of another region", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "AvailabilityZoneName": "us-west-2a", "Backup": false}, 400, "UnsupportedAvailabilityZone"},
		{"maxIO with elastic", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "PerformanceMode": "maxIO", "ThroughputMode": "elastic"}, 400, "BadRequest"},
		{"maxIO one zone", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "PerformanceMode": "maxIO", "AvailabilityZoneName": "us-east-1a", "Backup": false}, 400, "BadRequest"},
		{"key without encryption", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "KmsKeyId": "alias/k"}, 400, "BadRequest"},
		{"provisioned without value", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "ThroughputMode": "provisioned"}, 400, "BadRequest"},
		{"value without provisioned", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "ProvisionedThroughputInMibps": 10.0}, 400, "BadRequest"},
		{"throughput above us-east-1 limit", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "ThroughputMode": "provisioned", "ProvisionedThroughputInMibps": 3414.5}, 400, "ThroughputLimitExceeded"},
		{"control character token", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "a\x00b"}, 400, "BadRequest"},
		{"tag key with #", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "Tags": []any{map[string]any{"Key": "k#x", "Value": "v"}}}, 400, "BadRequest"},
		{"tag key with newline", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "Tags": []any{map[string]any{"Key": "k\nx", "Value": "v"}}}, 400, "BadRequest"},
		{"aws: tag key", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "Tags": []any{map[string]any{"Key": "AwS:x", "Value": "v"}}}, 400, "BadRequest"},
		{"duplicate tag key", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "Tags": []any{map[string]any{"Key": "k", "Value": "1"}, map[string]any{"Key": "k", "Value": "2"}}}, 400, "BadRequest"},
		{"update to provisioned without value", "PUT", "/2015-02-01/file-systems/" + id, map[string]any{"ThroughputMode": "provisioned"}, 400, "BadRequest"},
		{"value for bursting", "PUT", "/2015-02-01/file-systems/" + id, map[string]any{"ProvisionedThroughputInMibps": 10.0}, 400, "BadRequest"},
		{"replicating", "PUT", "/2015-02-01/file-systems/" + id + "/protection", map[string]any{"ReplicationOverwriteProtection": "REPLICATING"}, 400, "BadRequest"},
		{"path with dot segment", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "a", "FileSystemId": id, "RootDirectory": map[string]any{"Path": "/.hidden"}}, 400, "BadRequest"},
		{"path with excluded character", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "a", "FileSystemId": id, "RootDirectory": map[string]any{"Path": "/a;b"}}, 400, "BadRequest"},
		{"path with five directories", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "a", "FileSystemId": id, "RootDirectory": map[string]any{"Path": "/a/b/c/d/e"}}, 400, "BadRequest"},
		{"relative path", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "a", "FileSystemId": id, "RootDirectory": map[string]any{"Path": "a/b"}}, 400, "BadRequest"},
		{"empty segment", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "a", "FileSystemId": id, "RootDirectory": map[string]any{"Path": "/a//b"}}, 400, "BadRequest"},
		{"control character path", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "a", "FileSystemId": id, "RootDirectory": map[string]any{"Path": "/a\x00"}}, 400, "BadRequest"},
		{"access point of unknown file system", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "a", "FileSystemId": "fs-0123456789abcdef0"}, 404, "FileSystemNotFound"},
		{"both access point selectors", "GET", "/2015-02-01/access-points?AccessPointId=fsap-0123456789abcdef0&FileSystemId=" + id, nil, 400, "BadRequest"},
		{"no mount target selector", "GET", "/2015-02-01/mount-targets", nil, 400, "BadRequest"},
		{"two mount target selectors", "GET", "/2015-02-01/mount-targets?FileSystemId=" + id + "&MountTargetId=fsmt-0123456789abcdef0", nil, 400, "BadRequest"},
		{"unknown subnet", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": "subnet-0000ffff", "SecurityGroups": []any{"sg-00000001"}}, 400, "SubnetNotFound"},
		{"group of another VPC", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{"sg-00000009"}}, 400, "SecurityGroupNotFound"},
		{"no security groups", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA}, 400, "BadRequest"},
		{"empty security groups", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{}}, 400, "BadRequest"},
		{"six security groups", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{"sg-00000001", "sg-00000002", "sg-00000003", "sg-00000004", "sg-00000005", "sg-00000006"}}, 400, "SecurityGroupLimitExceeded"},
		{"repeated security group", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{"sg-00000001", "sg-00000001"}}, 400, "BadRequest"},
		{"not a security group ID", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{"default-group"}}, 400, "BadRequest"},
		{"ipv6", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{"sg-00000001"}, "IpAddressType": "DUAL_STACK"}, 400, "BadRequest"},
		{"ipv6 address", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{"sg-00000001"}, "Ipv6Address": "fd00::1"}, 400, "BadRequest"},
		{"address outside CIDR", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{"sg-00000001"}, "IpAddress": "10.0.2.9"}, 400, "BadRequest"},
		{"reserved first address", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{"sg-00000001"}, "IpAddress": "10.0.1.3"}, 400, "BadRequest"},
		{"reserved last address", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{"sg-00000001"}, "IpAddress": "10.0.1.255"}, 400, "BadRequest"},
		{"malformed address", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetA, "SecurityGroups": []any{"sg-00000001"}, "IpAddress": "10.0.1.999"}, 400, "BadRequest"},
		{"bad marker", "GET", "/2015-02-01/file-systems?Marker=" + long, nil, 400, "BadRequest"},
		{"bad access point token", "GET", "/2015-02-01/access-points?NextToken=" + long, nil, 400, "BadRequest"},
		{"short IDs", "PUT", "/2015-02-01/account-preferences", map[string]any{"ResourceIdType": "SHORT_ID"}, 400, "BadRequest"},
		{"51 tags", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "x", "Tags": efsManyTags(51)}, 400, "BadRequest"},
		{"update above throughput limit", "PUT", "/2015-02-01/file-systems/" + id, map[string]any{"ThroughputMode": "provisioned", "ProvisionedThroughputInMibps": 3500.0}, 400, "ThroughputLimitExceeded"},
		{"control character client token", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "a\x01", "FileSystemId": id}, 400, "BadRequest"},
		{"access point tag key", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "a", "FileSystemId": id, "Tags": []any{map[string]any{"Key": "aws:x", "Value": "v"}}}, 400, "BadRequest"},
		{"tag resource key", "POST", "/2015-02-01/resource-tags/" + id, map[string]any{"Tags": []any{map[string]any{"Key": "k*", "Value": "v"}}}, 400, "BadRequest"},
		{"too many tags after merge", "POST", "/2015-02-01/resource-tags/" + id, map[string]any{"Tags": efsManyTags(50)}, 400, "BadRequest"},
		{"bad tag token", "GET", "/2015-02-01/resource-tags/" + id + "?NextToken=" + long, nil, 400, "BadRequest"},
		{"bad mount target marker", "GET", "/2015-02-01/mount-targets?FileSystemId=" + id + "&Marker=" + long, nil, 400, "BadRequest"},
		{"subnet without IPv4 block", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetV6, "SecurityGroups": []any{"sg-00000001"}}, 500, ""},
	} {
		r := efsDo(h, c.method, c.path, c.input)
		if r.status != c.status || c.code != "" && r.code() != c.code {
			t.Errorf("%s: want %d %s, got %d %s", c.name, c.status, c.code, r.status, r.raw)
			continue
		}
		if _, modeled := h.engine.bindings[0].model.Shapes[c.code]; modeled && r.body["ErrorCode"] != c.code {
			t.Errorf("%s: ErrorCode missing in %s", c.name, r.raw)
		}
		if after := efsRows(t, h); after != before {
			t.Fatalf("%s changed state:\n%s\nwas\n%s", c.name, after, before)
		}
	}
	// Valid edges of the same rules are accepted.
	expect(t, efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "edge", "ThroughputMode": "provisioned", "ProvisionedThroughputInMibps": 3414.0,
		"Tags": []any{map[string]any{"Key": "has space+@=.:/_-", "Value": "v"}, map[string]any{"Key": "awsx", "Value": ""}}}), 201, "")
	expect(t, efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "zone", "AvailabilityZoneName": "us-east-1c", "Backup": false, "Encrypted": true, "KmsKeyId": "alias/k"}), 201, "")
	expect(t, efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "p1", "FileSystemId": id, "RootDirectory": map[string]any{"Path": "/a/b.c/d-e/f"}}), 200, "")
	expect(t, efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "p2", "FileSystemId": id, "RootDirectory": map[string]any{"Path": "/"}}), 200, "")
	expect(t, efsCall(h, "ap-northeast-1", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "low", "ThroughputMode": "provisioned", "ProvisionedThroughputInMibps": 1024.5}), 400, "ThroughputLimitExceeded")
	expect(t, efsCall(h, "ap-northeast-1", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "low", "ThroughputMode": "provisioned", "ProvisionedThroughputInMibps": 1024.0}), 201, "")
}

func TestEFSThroughputChangesWaitTwentyFourHoursOnTheEngineClock(t *testing.T) {
	h, _ := efsHarness(t)
	id := str(efsCreateFS(t, h, "tp", nil)["FileSystemId"])
	path := "/2015-02-01/file-systems/" + id
	// Creation does not start the wait.
	expect(t, efsDo(h, "PUT", path, map[string]any{"ThroughputMode": "provisioned", "ProvisionedThroughputInMibps": 100.0}), 202, "")
	// An increase is not limited; a decrease or a mode change is.
	expect(t, efsDo(h, "PUT", path, map[string]any{"ProvisionedThroughputInMibps": 200.0}), 202, "")
	tooSoon := efsDo(h, "PUT", path, map[string]any{"ProvisionedThroughputInMibps": 150.0})
	expect(t, tooSoon, 429, "TooManyRequests")
	efsErrorBody(t, tooSoon, "TooManyRequests")
	expect(t, efsDo(h, "PUT", path, map[string]any{"ThroughputMode": "elastic"}), 429, "TooManyRequests")
	expect(t, efsDo(h, "PUT", path, map[string]any{"ThroughputMode": "provisioned"}), 202, "")
	h.now = h.now.Add(24*time.Hour - time.Millisecond)
	expect(t, efsDo(h, "PUT", path, map[string]any{"ProvisionedThroughputInMibps": 150.0}), 429, "TooManyRequests")
	h.now = h.now.Add(time.Millisecond)
	expect(t, efsDo(h, "PUT", path, map[string]any{"ProvisionedThroughputInMibps": 150.0}), 202, "")
	// The decrease starts a second period, which a mode change also waits
	// for: the simulator keeps one clock for both kinds of change.
	h.now = h.now.Add(23 * time.Hour)
	expect(t, efsDo(h, "PUT", path, map[string]any{"ThroughputMode": "bursting"}), 429, "TooManyRequests")
	h.now = h.now.Add(time.Hour)
	moved := efsDo(h, "PUT", path, map[string]any{"ThroughputMode": "bursting"})
	expect(t, moved, 202, "")
	if _, ok := moved.body["ProvisionedThroughputInMibps"]; ok {
		t.Fatalf("bursting keeps provisioned throughput %v", moved.body)
	}
	// A third period, well past the first two.
	h.now = h.now.Add(72 * time.Hour)
	expect(t, efsDo(h, "PUT", path, map[string]any{"ThroughputMode": "elastic"}), 202, "")
	expect(t, efsDo(h, "PUT", path, map[string]any{"ThroughputMode": "bursting"}), 429, "TooManyRequests")
	maxIO := str(efsCreateFS(t, h, "maxio", map[string]any{"PerformanceMode": "maxIO"})["FileSystemId"])
	expect(t, efsDo(h, "PUT", "/2015-02-01/file-systems/"+maxIO, map[string]any{"ThroughputMode": "elastic"}), 400, "BadRequest")
	expect(t, efsDo(h, "PUT", "/2015-02-01/file-systems/fs-0123456789abcdef0", map[string]any{}), 404, "FileSystemNotFound")
}

func TestEFSMountTargetPlacementRules(t *testing.T) {
	h, _ := efsHarness(t)
	id := str(efsCreateFS(t, h, "mt", nil)["FileSystemId"])
	expect(t, efsCreateMT(h, id, subnetA, nil), 200, "")
	conflict := efsCreateMT(h, id, subnetA, nil)
	expect(t, conflict, 409, "MountTargetConflict")
	efsErrorBody(t, conflict, "MountTargetConflict")
	if !strings.Contains(str(conflict.body["Message"]), "already has mount target") {
		t.Fatalf("same-zone refusal is not the placement rule: %s", conflict.raw)
	}
	expect(t, efsCreateMT(h, id, subnetV2, map[string]any{"SecurityGroups": []any{"sg-00000009"}}), 409, "MountTargetConflict")
	b := efsCreateMT(h, id, subnetB, map[string]any{"IpAddress": "10.0.2.200"})
	expect(t, b, 200, "")
	if b.body["IpAddress"] != "10.0.2.200" {
		t.Fatalf("requested address %v", b.body)
	}
	other := str(efsCreateFS(t, h, "other", nil)["FileSystemId"])
	expect(t, efsCreateMT(h, other, subnetB, map[string]any{"IpAddress": "10.0.2.200"}), 409, "IpAddressInUse")
	if r := efsCreateMT(h, other, subnetA, nil); r.status != 200 || r.body["IpAddress"] != "10.0.1.5" {
		t.Fatalf("second address of subnet A %v", r.raw)
	}
	// A /28 has 16 addresses, 5 reserved: 11 mount targets fit.
	for i := range 12 {
		fs := str(efsCreateFS(t, h, fmt.Sprintf("small-%d", i), nil)["FileSystemId"])
		r := efsCreateMT(h, fs, subnetC, nil)
		if i < 11 {
			if want := fmt.Sprintf("10.0.3.%d", 4+i); r.status != 200 || r.body["IpAddress"] != want {
				t.Fatalf("address %d: want %s, got %s", i, want, r.raw)
			}
			continue
		}
		expect(t, r, 409, "NoFreeAddressesInSubnet")
	}
	zone := str(efsCreateFS(t, h, "onezone", map[string]any{"AvailabilityZoneName": "us-east-1a", "Backup": false})["FileSystemId"])
	expect(t, efsCreateMT(h, zone, subnetB, nil), 400, "AvailabilityZonesMismatch")
	expect(t, efsCreateMT(h, zone, subnetA, nil), 200, "")
	expect(t, efsCreateMT(h, "fs-0123456789abcdef0", subnetA, nil), 404, "FileSystemNotFound")
	expect(t, efsDo(h, "PUT", "/2015-02-01/mount-targets/fsmt-0123456789abcdef0/security-groups", map[string]any{"SecurityGroups": []any{"sg-00000001"}}), 404, "MountTargetNotFound")
	expect(t, efsDo(h, "GET", "/2015-02-01/mount-targets/fsmt-0123456789abcdef0/security-groups", nil), 404, "MountTargetNotFound")
	expect(t, efsDo(h, "DELETE", "/2015-02-01/mount-targets/fsmt-0123456789abcdef0", nil), 404, "MountTargetNotFound")
	mt := str(efsDo(h, "GET", "/2015-02-01/mount-targets?FileSystemId="+id, nil).body["MountTargets"].([]any)[0].(map[string]any)["MountTargetId"])
	before := efsRows(t, h)
	expect(t, efsDo(h, "PUT", "/2015-02-01/mount-targets/"+mt+"/security-groups", map[string]any{"SecurityGroups": []any{"sg-00000009"}}), 400, "SecurityGroupNotFound")
	expect(t, efsDo(h, "PUT", "/2015-02-01/mount-targets/"+mt+"/security-groups", map[string]any{}), 400, "BadRequest")
	if efsRows(t, h) != before {
		t.Fatal("refused security group change was stored")
	}
	h.engine.cfg.EFSNetwork = nil
	expect(t, efsCreateMT(h, other, subnetC, nil), 400, "BadRequest")
}

func TestEFSPaginationTokensFollowEveryList(t *testing.T) {
	h, _ := efsHarness(t)
	var ids []string
	for i := range 3 {
		ids = append(ids, str(efsCreateFS(t, h, fmt.Sprintf("p%d", i), map[string]any{"Tags": []any{map[string]any{"Key": "a", "Value": "1"}, map[string]any{"Key": "b", "Value": "2"}, map[string]any{"Key": "c", "Value": "3"}}})["FileSystemId"]))
	}
	walk := func(path, sizeQuery, tokenIn, tokenOut, listMember, idMember string) []string {
		var seen []string
		token := ""
		for range 10 {
			p := path + sizeQuery
			if token != "" {
				p += "&" + tokenIn + "=" + url.QueryEscape(token)
			}
			r := efsDo(h, "GET", p, nil)
			expect(t, r, 200, "")
			for _, item := range r.body[listMember].([]any) {
				seen = append(seen, str(item.(map[string]any)[idMember]))
			}
			if token != "" && tokenIn == "Marker" && r.body["Marker"] != token {
				t.Fatalf("Marker not echoed: %v", r.body)
			}
			token = str(r.body[tokenOut])
			if token == "" {
				return seen
			}
		}
		t.Fatal("pagination did not end")
		return nil
	}
	if got := walk("/2015-02-01/file-systems", "?MaxItems=1", "Marker", "NextMarker", "FileSystems", "FileSystemId"); strings.Join(got, ",") != strings.Join(ids, ",") {
		t.Fatalf("file systems %v, want %v", got, ids)
	}
	if got := walk("/2015-02-01/resource-tags/"+ids[0], "?MaxResults=2", "NextToken", "NextToken", "Tags", "Key"); strings.Join(got, ",") != "a,b,c" {
		t.Fatalf("tags %v", got)
	}
	var aps []string
	var mts []string
	for i, s := range []string{subnetA, subnetB, subnetC} {
		aps = append(aps, str(efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": fmt.Sprint(i), "FileSystemId": ids[0]}).body["AccessPointId"]))
		mts = append(mts, str(efsCreateMT(h, ids[0], s, nil).body["MountTargetId"]))
	}
	str(efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "elsewhere", "FileSystemId": ids[1]}).body["AccessPointId"])
	if got := walk("/2015-02-01/access-points", "?FileSystemId="+ids[0]+"&MaxResults=2", "NextToken", "NextToken", "AccessPoints", "AccessPointId"); strings.Join(got, ",") != strings.Join(aps, ",") {
		t.Fatalf("access points %v, want %v", got, aps)
	}
	if got := walk("/2015-02-01/access-points", "?MaxResults=3", "NextToken", "NextToken", "AccessPoints", "AccessPointId"); len(got) != 4 {
		t.Fatalf("all access points %v", got)
	}
	if got := walk("/2015-02-01/mount-targets", "?FileSystemId="+ids[0]+"&MaxItems=1", "Marker", "NextMarker", "MountTargets", "MountTargetId"); strings.Join(got, ",") != strings.Join(mts, ",") {
		t.Fatalf("mount targets %v, want %v", got, mts)
	}
	// A token of one scope is refused in another.
	all := efsDo(h, "GET", "/2015-02-01/access-points?MaxResults=1", nil)
	expect(t, all, 200, "")
	next := str(all.body["NextToken"])
	if next == "" {
		t.Fatal("unfiltered access points did not return a continuation")
	}
	expect(t, efsDo(h, "GET", "/2015-02-01/access-points?AccessPointId="+aps[0]+"&NextToken="+url.QueryEscape(next), nil), 400, "BadRequest")
	expect(t, efsDo(h, "GET", "/2015-02-01/access-points?AccessPointId="+aps[0], nil), 200, "")
	first := efsDo(h, "GET", "/2015-02-01/mount-targets?FileSystemId="+ids[0]+"&MaxItems=1", nil)
	expect(t, efsDo(h, "GET", "/2015-02-01/mount-targets?FileSystemId="+ids[1]+"&Marker="+str(first.body["NextMarker"]), nil), 400, "BadRequest")
	expect(t, efsDo(h, "GET", "/2015-02-01/resource-tags/"+ids[0]+"?NextToken="+pageToken("ListTagsForResource", "us-east-1", ids[0], 9), nil), 400, "BadRequest")
	// The default mount target page is 10, as the reference states.
	if r := efsDo(h, "GET", "/2015-02-01/mount-targets?FileSystemId="+ids[0], nil); len(r.body["MountTargets"].([]any)) != 3 || r.body["NextMarker"] != nil {
		t.Fatalf("default page %v", r.body)
	}
}

func TestEFSAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h, _ := efsHarness(t)
	fs := efsCreateFS(t, h, "auth", nil)
	id, arn := str(fs["FileSystemId"]), str(fs["FileSystemArn"])
	ap := efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "c", "FileSystemId": id})
	apID, apARN := str(ap.body["AccessPointId"]), str(ap.body["AccessPointArn"])
	mt := str(efsCreateMT(h, id, subnetA, nil).body["MountTargetId"])
	decisions := map[string]string{}
	var calls []string
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		calls = append(calls, action+" "+resource)
		if d, ok := decisions[action+" "+resource]; ok {
			return d, nil
		}
		return "allowed", nil
	}
	missingFS := "arn:aws:elasticfilesystem:us-east-1:" + efsAccount + ":file-system/fs-0123456789abcdef0"
	anyFS := "arn:aws:elasticfilesystem:us-east-1:" + efsAccount + ":file-system/*"
	cases := []struct {
		name, method, path string
		input              any
		action, resource   string
		allowed            int
	}{
		{"create", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "new"}, "elasticfilesystem:CreateFileSystem", "*", 201},
		{"describe one", "GET", "/2015-02-01/file-systems?FileSystemId=" + id, nil, "elasticfilesystem:DescribeFileSystems", arn, 200},
		{"describe missing", "GET", "/2015-02-01/file-systems?FileSystemId=fs-0123456789abcdef0", nil, "elasticfilesystem:DescribeFileSystems", missingFS, 404},
		{"describe all", "GET", "/2015-02-01/file-systems", nil, "elasticfilesystem:DescribeFileSystems", "*", 200},
		{"update", "PUT", "/2015-02-01/file-systems/" + id, map[string]any{"ThroughputMode": "elastic"}, "elasticfilesystem:UpdateFileSystem", arn, 202},
		{"protection", "PUT", "/2015-02-01/file-systems/" + id + "/protection", map[string]any{"ReplicationOverwriteProtection": "ENABLED"}, "elasticfilesystem:UpdateFileSystemProtection", arn, 200},
		{"create access point", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "c2", "FileSystemId": id}, "elasticfilesystem:CreateAccessPoint", arn, 200},
		{"describe access point", "GET", "/2015-02-01/access-points?AccessPointId=" + apID, nil, "elasticfilesystem:DescribeAccessPoints", apARN, 200},
		{"describe access points of file system", "GET", "/2015-02-01/access-points?FileSystemId=" + id, nil, "elasticfilesystem:DescribeAccessPoints", arn, 200},
		{"describe every access point", "GET", "/2015-02-01/access-points", nil, "elasticfilesystem:DescribeAccessPoints", "*", 200},
		{"create mount target", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetB, "SecurityGroups": []any{"sg-00000001"}}, "elasticfilesystem:CreateMountTarget", arn, 200},
		{"describe mount targets", "GET", "/2015-02-01/mount-targets?FileSystemId=" + id, nil, "elasticfilesystem:DescribeMountTargets", arn, 200},
		{"describe mount target", "GET", "/2015-02-01/mount-targets?MountTargetId=" + mt, nil, "elasticfilesystem:DescribeMountTargets", arn, 200},
		{"describe mount targets by access point", "GET", "/2015-02-01/mount-targets?AccessPointId=" + apID, nil, "elasticfilesystem:DescribeMountTargets", apARN, 200},
		{"describe missing mount target", "GET", "/2015-02-01/mount-targets?MountTargetId=fsmt-0123456789abcdef0", nil, "elasticfilesystem:DescribeMountTargets", anyFS, 404},
		{"describe groups", "GET", "/2015-02-01/mount-targets/" + mt + "/security-groups", nil, "elasticfilesystem:DescribeMountTargetSecurityGroups", arn, 200},
		{"modify groups", "PUT", "/2015-02-01/mount-targets/" + mt + "/security-groups", map[string]any{"SecurityGroups": []any{"sg-00000002"}}, "elasticfilesystem:ModifyMountTargetSecurityGroups", arn, 204},
		{"tag", "POST", "/2015-02-01/resource-tags/" + apID, map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, "elasticfilesystem:TagResource", apARN, 200},
		{"untag", "DELETE", "/2015-02-01/resource-tags/" + id + "?tagKeys=k", nil, "elasticfilesystem:UntagResource", arn, 200},
		{"list tags", "GET", "/2015-02-01/resource-tags/" + id, nil, "elasticfilesystem:ListTagsForResource", arn, 200},
		{"list tags of missing", "GET", "/2015-02-01/resource-tags/fs-0123456789abcdef0", nil, "elasticfilesystem:ListTagsForResource", missingFS, 404},
		{"delete mount target", "DELETE", "/2015-02-01/mount-targets/" + mt, nil, "elasticfilesystem:DeleteMountTarget", arn, 204},
		{"delete access point", "DELETE", "/2015-02-01/access-points/" + apID, nil, "elasticfilesystem:DeleteAccessPoint", apARN, 204},
	}
	for _, decision := range []string{"implicit-deny", "explicit-deny"} {
		for _, c := range cases {
			decisions = map[string]string{c.action + " " + c.resource: decision}
			before := efsRows(t, h)
			r := efsDo(h, c.method, c.path, c.input)
			if r.status != 403 || r.code() != "AccessDeniedException" {
				t.Fatalf("%s %s: want 403, got %d %s", decision, c.name, r.status, r.raw)
			}
			if efsRows(t, h) != before {
				t.Fatalf("%s %s changed state", decision, c.name)
			}
		}
	}
	decisions = map[string]string{}
	for _, c := range cases {
		calls = nil
		r := efsDo(h, c.method, c.path, c.input)
		if r.status != c.allowed {
			t.Fatalf("allowed %s: want %d, got %d %s", c.name, c.allowed, r.status, r.raw)
		}
		if len(calls) != 1 || calls[0] != c.action+" "+c.resource {
			t.Fatalf("allowed %s evaluated %v", c.name, calls)
		}
	}
	// Tags on create also require TagResource on the new resource.
	for _, decision := range []string{"implicit-deny", "explicit-deny"} {
		h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
			if action == "elasticfilesystem:TagResource" {
				return decision, nil
			}
			return "allowed", nil
		}
		before := efsRows(t, h)
		tagged := []any{map[string]any{"Key": "k", "Value": "v"}}
		expect(t, efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "tagged", "Tags": tagged}), 403, "AccessDeniedException")
		expect(t, efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "tagged", "FileSystemId": id, "Tags": tagged}), 403, "AccessDeniedException")
		if efsRows(t, h) != before {
			t.Fatalf("%s tag-on-create stored a resource", decision)
		}
	}
	calls = nil
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		calls = append(calls, action+" "+resource)
		return "allowed", nil
	}
	created := efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "tagged", "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
	expect(t, created, 201, "")
	if len(calls) != 2 || calls[1] != "elasticfilesystem:TagResource "+str(created.body["FileSystemArn"]) {
		t.Fatalf("tag on create evaluated %v", calls)
	}
	calls = nil
	expect(t, efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "untagged"}), 201, "")
	if len(calls) != 1 {
		t.Fatalf("create without tags evaluated %v", calls)
	}
}

func TestEFSRegionsAreIsolatedAndForeignARNsAreNotFound(t *testing.T) {
	h, _ := efsHarness(t)
	fs := efsCreateFS(t, h, "iso", map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
	id, arn := str(fs["FileSystemId"]), str(fs["FileSystemArn"])
	ap := efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "c", "FileSystemId": id})
	apID := str(ap.body["AccessPointId"])
	expect(t, efsCreateMT(h, id, subnetA, nil), 200, "")
	tokyo := func(method, path string, input any) reply { return efsCall(h, "ap-northeast-1", method, path, input) }
	if list := tokyo("GET", "/2015-02-01/file-systems", nil).body["FileSystems"].([]any); len(list) != 0 {
		t.Fatalf("other Region lists %v", list)
	}
	if list := tokyo("GET", "/2015-02-01/access-points", nil).body["AccessPoints"].([]any); len(list) != 0 {
		t.Fatalf("other Region lists access points %v", list)
	}
	expect(t, tokyo("GET", "/2015-02-01/file-systems?FileSystemId="+id, nil), 404, "FileSystemNotFound")
	expect(t, tokyo("GET", "/2015-02-01/file-systems?FileSystemId="+url.QueryEscape(arn), nil), 404, "FileSystemNotFound")
	expect(t, tokyo("DELETE", "/2015-02-01/access-points/"+apID, nil), 404, "AccessPointNotFound")
	expect(t, tokyo("GET", "/2015-02-01/mount-targets?FileSystemId="+id, nil), 404, "FileSystemNotFound")
	// A row with the same ID in another Region is never reached through an ARN
	// of this Region, nor this Region's row through the other Region's ARN.
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		SELECT service,'ap-northeast-1',kind,parent,id,name,replace(arn,'us-east-1','ap-northeast-1'),replace(document,'us-east-1','ap-northeast-1'),tags,seq+5000,1
		FROM aws_catalog_resources WHERE id='`+id+`'`)
	before := efsRows(t, h)
	tokyoARN := strings.Replace(arn, "us-east-1", "ap-northeast-1", 1)
	otherAccount := strings.Replace(arn, efsAccount, "111111111111", 1)
	otherAP := strings.Replace(str(ap.body["AccessPointArn"]), efsAccount, "111111111111", 1)
	for _, c := range []struct {
		method, path string
		input        any
		code         string
	}{
		{"POST", "/2015-02-01/resource-tags/" + url.PathEscape(tokyoARN), map[string]any{"Tags": []any{map[string]any{"Key": "x", "Value": "y"}}}, "FileSystemNotFound"},
		{"DELETE", "/2015-02-01/resource-tags/" + url.PathEscape(otherAccount) + "?tagKeys=k", nil, "FileSystemNotFound"},
		{"GET", "/2015-02-01/resource-tags/" + url.PathEscape(otherAP), nil, "AccessPointNotFound"},
		{"DELETE", "/2015-02-01/file-systems/" + url.PathEscape(otherAccount), nil, "FileSystemNotFound"},
		{"PUT", "/2015-02-01/file-systems/" + url.PathEscape(tokyoARN), map[string]any{"ThroughputMode": "elastic"}, "FileSystemNotFound"},
		{"GET", "/2015-02-01/access-points?AccessPointId=" + url.QueryEscape(otherAP), nil, "AccessPointNotFound"},
	} {
		expect(t, efsDo(h, c.method, c.path, c.input), 404, c.code)
		expect(t, tokyo(c.method, strings.Replace(c.path, url.PathEscape(tokyoARN), url.PathEscape(arn), 1), c.input), 404, c.code)
	}
	if efsRows(t, h) != before {
		t.Fatal("foreign ARN changed state")
	}
}

func TestEFSStateSurvivesRestart(t *testing.T) {
	h, n := efsHarness(t)
	fs := efsCreateFS(t, h, "keep", map[string]any{"ThroughputMode": "provisioned", "ProvisionedThroughputInMibps": 64.0})
	id := str(fs["FileSystemId"])
	expect(t, efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "keep", "FileSystemId": id}), 200, "")
	mt := str(efsCreateMT(h, id, subnetA, nil).body["MountTargetId"])
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: efsAccount, DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }, EFSNetwork: n.resolve}, []*Service{efs})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	got := efsDo(h, "GET", "/2015-02-01/file-systems?FileSystemId="+id, nil).body["FileSystems"].([]any)[0].(map[string]any)
	if got["ProvisionedThroughputInMibps"] != json.Number("64") || got["NumberOfMountTargets"] != json.Number("1") || got["CreationToken"] != "keep" {
		t.Fatalf("after restart %v", got)
	}
	if list := efsDo(h, "GET", "/2015-02-01/access-points?FileSystemId="+id, nil).body["AccessPoints"].([]any); len(list) != 1 {
		t.Fatalf("access points after restart %v", list)
	}
	expect(t, efsDo(h, "DELETE", "/2015-02-01/mount-targets/"+mt, nil), 204, "")
}

// TestEFSRowsOfThePreviousReleaseKeepWorking stores a file system exactly as
// the generic release before the native one wrote it (document, tags and the
// shared idempotency record of its creation token).
func TestEFSRowsOfThePreviousReleaseKeepWorking(t *testing.T) {
	h, _ := efsHarness(t)
	arn := "arn:aws:elasticfilesystem:us-east-1:000000000000:file-system/fs-cdb840e71a0790fe7"
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('efs','us-east-1','fileSystem','','fs-cdb840e71a0790fe7','fs-cdb840e71a0790fe7','`+arn+`',
		'{"CreationTime":"2026-11-06T12:00:00Z","Encrypted":true,"FileSystemArn":"`+arn+`","FileSystemId":"fs-cdb840e71a0790fe7","FileSystemProtection":{"ReplicationOverwriteProtection":"ENABLED"},"LifeCycleState":"available","NumberOfMountTargets":0,"OwnerId":"000000000000","PerformanceMode":"generalPurpose","ProvisionedThroughputInMibps":12.5,"SizeInBytes":{"Value":0,"ValueInArchive":0,"ValueInIA":0,"ValueInStandard":0},"ThroughputMode":"provisioned"}',
		'{"Name":"n","bad key#":"v"}',900,1)`,
		`INSERT INTO aws_catalog_idempotency VALUES('efs','us-east-1','CreateFileSystem','legacy-token','`+fingerprint(map[string]any{"CreationToken": "legacy-token"})+`','`+arn+`',1793966400)`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('efs','us-east-1','fileSystem','','fs-0000000000000aaaa','fs-0000000000000aaaa','arn:aws:elasticfilesystem:us-east-1:000000000000:file-system/fs-0000000000000aaaa',
		'{"CreationTime":"2026-11-06T12:00:00Z","Encrypted":false,"FileSystemArn":"arn:aws:elasticfilesystem:us-east-1:000000000000:file-system/fs-0000000000000aaaa","FileSystemId":"fs-0000000000000aaaa","LifeCycleState":"available","NumberOfMountTargets":0,"OwnerId":"000000000000","PerformanceMode":"generalPurpose","SizeInBytes":{"Value":0,"ValueInArchive":0,"ValueInIA":0,"ValueInStandard":0},"ThroughputMode":"bursting"}',
		'{}',901,1)`,
	)
	list := efsDo(h, "GET", "/2015-02-01/file-systems", nil)
	expect(t, list, 200, "")
	systems := list.body["FileSystems"].([]any)
	first, second := systems[0].(map[string]any), systems[1].(map[string]any)
	if len(systems) != 2 || first["CreationToken"] != "legacy-token" || first["Name"] != "n" || first["ProvisionedThroughputInMibps"] != json.Number("12.5") || first["CreationTime"] != json.Number("1793966400") {
		t.Fatalf("legacy row %v", first)
	}
	if _, ok := second["CreationToken"]; ok || second["ThroughputMode"] != "bursting" {
		t.Fatalf("legacy row without idempotency record %v", second)
	}
	expect(t, efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "legacy-token"}), 409, "FileSystemAlreadyExists")
	if l := efsDo(h, "GET", "/2015-02-01/file-systems?CreationToken=legacy-token", nil).body["FileSystems"].([]any); len(l) != 1 {
		t.Fatalf("legacy token filter %v", l)
	}
	expect(t, efsDo(h, "DELETE", "/2015-02-01/resource-tags/fs-cdb840e71a0790fe7?tagKeys="+url.QueryEscape("bad key#"), nil), 200, "")
	if r := efsDo(h, "PUT", "/2015-02-01/file-systems/fs-0000000000000aaaa/protection", map[string]any{}); r.status != 200 || r.body["ReplicationOverwriteProtection"] != "ENABLED" {
		t.Fatalf("legacy protection default %s", r.raw)
	}
	expect(t, efsCreateMT(h, "fs-cdb840e71a0790fe7", subnetA, nil), 200, "")
	updated := efsDo(h, "PUT", "/2015-02-01/file-systems/fs-cdb840e71a0790fe7", map[string]any{"ProvisionedThroughputInMibps": 20.0})
	if updated.status != 202 || updated.body["CreationToken"] != "legacy-token" || updated.body["NumberOfMountTargets"] != json.Number("1") {
		t.Fatalf("legacy update %v", updated.raw)
	}
	mt := str(efsDo(h, "GET", "/2015-02-01/mount-targets?FileSystemId=fs-cdb840e71a0790fe7", nil).body["MountTargets"].([]any)[0].(map[string]any)["MountTargetId"])
	expect(t, efsDo(h, "DELETE", "/2015-02-01/mount-targets/"+mt, nil), 204, "")
	expect(t, efsDo(h, "DELETE", "/2015-02-01/file-systems/fs-cdb840e71a0790fe7", nil), 204, "")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency WHERE service='efs'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("idempotency record of a deleted file system kept: %d %v", n, err)
	}
	expect(t, efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "legacy-token"}), 201, "")
}

func TestEFSDamagedRowsFailWithoutChange(t *testing.T) {
	h, _ := efsHarness(t)
	id := str(efsCreateFS(t, h, "dmg", nil)["FileSystemId"])
	dated := str(efsCreateFS(t, h, "dated", nil)["FileSystemId"])
	healthy := str(efsCreateFS(t, h, "healthy", nil)["FileSystemId"])
	ap := str(efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "c", "FileSystemId": healthy}).body["AccessPointId"])
	mt := str(efsCreateMT(h, healthy, subnetA, nil).body["MountTargetId"])
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.ThroughputMode','turbo') WHERE id='`+id+`'`,
		`UPDATE aws_catalog_resources SET document=json_set(document,'$.CreationTime','yesterday') WHERE id='`+dated+`'`,
		`UPDATE aws_catalog_resources SET document=json_set(document,'$.FileSystemId','fs-ffffffffffffffff0') WHERE id='`+ap+`'`,
		`UPDATE aws_efs_mount_targets SET groups='[]' WHERE id='`+mt+`'`)
	before := efsRows(t, h)
	for _, c := range []struct{ method, path string }{
		{"GET", "/2015-02-01/file-systems"},
		{"PUT", "/2015-02-01/file-systems/" + id},
		{"GET", "/2015-02-01/file-systems?FileSystemId=" + dated},
		{"GET", "/2015-02-01/access-points?FileSystemId=" + healthy},
		{"GET", "/2015-02-01/mount-targets?FileSystemId=" + healthy},
		{"GET", "/2015-02-01/mount-targets/" + mt + "/security-groups"},
		{"POST", "/2015-02-01/mount-targets"},
	} {
		var input any = map[string]any{}
		if c.path == "/2015-02-01/mount-targets" {
			input = map[string]any{"FileSystemId": healthy, "SubnetId": subnetB, "SecurityGroups": []any{"sg-00000001"}}
		}
		if c.method == "GET" {
			input = nil
		}
		if r := efsDo(h, c.method, c.path, input); r.status != 500 {
			t.Fatalf("%s %s: want 500, got %d %s", c.method, c.path, r.status, r.raw)
		}
	}
	if efsRows(t, h) != before {
		t.Fatal("damaged rows were changed")
	}
}

func TestEFSRowReplacedAfterAuthorizationIsNotFound(t *testing.T) {
	h, _ := efsHarness(t)
	id := str(efsCreateFS(t, h, "swap", nil)["FileSystemId"])
	ap := str(efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "c", "FileSystemId": id}).body["AccessPointId"])
	mt := str(efsCreateMT(h, id, subnetA, nil).body["MountTargetId"])
	for _, c := range []struct {
		statement, method, path string
		input                   any
		code                    string
	}{
		{"UPDATE aws_catalog_resources SET seq=seq+1000 WHERE id='" + id + "'", "PUT", "/2015-02-01/file-systems/" + id, map[string]any{"ThroughputMode": "elastic"}, "FileSystemNotFound"},
		{"UPDATE aws_catalog_resources SET seq=seq+1000 WHERE id='" + id + "'", "DELETE", "/2015-02-01/file-systems/" + id, nil, "FileSystemNotFound"},
		{"UPDATE aws_catalog_resources SET seq=seq+1000 WHERE id='" + id + "'", "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "x", "FileSystemId": id}, "FileSystemNotFound"},
		{"UPDATE aws_catalog_resources SET seq=seq+1000 WHERE id='" + id + "'", "POST", "/2015-02-01/mount-targets", map[string]any{"FileSystemId": id, "SubnetId": subnetB, "SecurityGroups": []any{"sg-00000001"}}, "FileSystemNotFound"},
		{"UPDATE aws_catalog_resources SET seq=seq+1000 WHERE id='" + ap + "'", "DELETE", "/2015-02-01/access-points/" + ap, nil, "AccessPointNotFound"},
		{"UPDATE aws_catalog_resources SET seq=seq+1000 WHERE id='" + ap + "'", "POST", "/2015-02-01/resource-tags/" + ap, map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, "AccessPointNotFound"},
		{"UPDATE aws_efs_mount_targets SET seq=seq+1000 WHERE id='" + mt + "'", "DELETE", "/2015-02-01/mount-targets/" + mt, nil, "MountTargetNotFound"},
		{"UPDATE aws_efs_mount_targets SET seq=seq+1000 WHERE id='" + mt + "'", "PUT", "/2015-02-01/mount-targets/" + mt + "/security-groups", map[string]any{"SecurityGroups": []any{"sg-00000002"}}, "MountTargetNotFound"},
	} {
		before := ""
		h.engine.cfg.Authorize = func(ctx context.Context, p, a, r string) (string, error) {
			if _, err := h.db.Exec(c.statement); err != nil {
				return "", err
			}
			before = efsRows(t, h)
			return "allowed", nil
		}
		expect(t, efsDo(h, c.method, c.path, c.input), 404, c.code)
		if efsRows(t, h) != before {
			t.Fatalf("%s %s changed the replaced row", c.method, c.path)
		}
	}
}

func TestEFSConcurrentWritesNeverAnswer500(t *testing.T) {
	h, _ := efsHarness(t)
	id := str(efsCreateFS(t, h, "busy", nil)["FileSystemId"])
	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := map[int]int{}
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var r reply
			switch i % 4 {
			case 0:
				r = efsCreateMT(h, id, []string{subnetA, subnetB, subnetC}[i%3], nil)
			case 1:
				r = efsDo(h, "PUT", "/2015-02-01/file-systems/"+id, map[string]any{"ThroughputMode": []string{"elastic", "bursting"}[i%2]})
			case 2:
				r = efsDo(h, "POST", "/2015-02-01/resource-tags/"+id, map[string]any{"Tags": []any{map[string]any{"Key": fmt.Sprint("k", i), "Value": "v"}}})
			default:
				r = efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "same", "FileSystemId": id})
			}
			mu.Lock()
			statuses[r.status]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if statuses[500] != 0 {
		t.Fatalf("concurrent statuses %v", statuses)
	}
	if n := efsDo(h, "GET", "/2015-02-01/file-systems?FileSystemId="+id, nil).body["FileSystems"].([]any)[0].(map[string]any)["NumberOfMountTargets"]; n != json.Number("3") {
		t.Fatalf("mount targets after concurrent creation %v", n)
	}
	if aps := efsDo(h, "GET", "/2015-02-01/access-points?FileSystemId="+id, nil).body["AccessPoints"].([]any); len(aps) != 1 {
		t.Fatalf("access points with one client token %v", aps)
	}
}

func TestEFSUnboundOperationsAnswer501(t *testing.T) {
	h, _ := efsHarness(t)
	id := str(efsCreateFS(t, h, "x", nil)["FileSystemId"])
	for _, c := range []struct{ method, path string }{
		{"PUT", "/2015-02-01/file-systems/" + id + "/lifecycle-configuration"},
		{"GET", "/2015-02-01/file-systems/" + id + "/policy"},
		{"PUT", "/2015-02-01/file-systems/" + id + "/backup-policy"},
		{"POST", "/2015-02-01/file-systems/" + id + "/replication-configuration"},
		{"POST", "/2015-02-01/create-tags/" + id},
		{"GET", "/2015-02-01/tags/" + id + "/"},
	} {
		expect(t, efsDo(h, c.method, c.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestEFSDocumentedQuotasAreCountedInTheWriteTransaction(t *testing.T) {
	h, _ := efsHarness(t)
	id := str(efsCreateFS(t, h, "quota", nil)["FileSystemId"])
	inject(t, h.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10000)
		INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		SELECT 'efs','us-east-1','accessPoint','`+id+`',printf('fsap-%017x',i),printf('fsap-%017x',i),printf('arn:aws:elasticfilesystem:us-east-1:000000000000:access-point/fsap-%017x',i),'{}','{}',100000+i,1 FROM n`)
	full := efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "one-more", "FileSystemId": id})
	expect(t, full, 403, "AccessPointLimitExceeded")
	efsErrorBody(t, full, "AccessPointLimitExceeded")
	inject(t, h.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<998)
		INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		SELECT 'efs','us-east-1','fileSystem','',printf('fs-%017x',i),printf('fs-%017x',i),printf('arn:aws:elasticfilesystem:us-east-1:000000000000:file-system/fs-%017x',i),'{}','{}',200000+i,1 FROM n`)
	expect(t, efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "last"}), 201, "")
	over := efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "one-more"})
	expect(t, over, 403, "FileSystemLimitExceeded")
	efsErrorBody(t, over, "FileSystemLimitExceeded")
	// The quota is per Region.
	expect(t, efsCall(h, "ap-northeast-1", "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "one-more"}), 201, "")
}
