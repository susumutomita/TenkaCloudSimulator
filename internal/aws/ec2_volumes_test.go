package aws

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Blocks written through the EBS direct APIs are the content of an EC2
// snapshot: a volume made from it and a snapshot of that volume keep them after
// the first snapshot is gone, and nothing stays stored after the last one.
func TestEBSBlocksSurviveInVolumesAndTheirSnapshots(t *testing.T) {
	db, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	identities := core.NewIdentities(db)
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["ec2:CreateVolume","ebs:ListSnapshotBlocks"],"Resource":"arn:aws:ec2:us-east-1:*"}]}`))
	if err != nil || identities.Set("builder", policy) != nil {
		t.Fatal("builder identity", err)
	}
	stacks, err := NewStackStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	engine, err := catalog.New(db.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator, Authorize: identities.DecisionContext},
		slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "ebs" }))
	if err != nil {
		t.Fatal(err)
	}
	gateway := &Gateway{Store: db, Identities: identities, Stacks: stacks, Catalog: engine, CatalogOwns: engine.Owns}
	principal := core.Administrator
	send := func(service, method, path string, status int, body []byte, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, bytes.NewReader(body))
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		r.Header.Set("X-Simulator-Service", service)
		r.Header.Set("X-Simulator-Region", "us-east-1")
		r.Header.Set("X-Simulator-Principal", principal)
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: want %d, got %d %.600s", method, path, status, w.Code, w.Body.String())
		}
		return w
	}
	ec2 := func(status int, action string, pairs ...string) string {
		t.Helper()
		form := url.Values{"Action": {action}, "Version": {"2016-11-15"}}
		for i := 0; i < len(pairs); i += 2 {
			form.Set(pairs[i], pairs[i+1])
		}
		return send("ec2", "POST", "/", status, []byte(form.Encode()), "Content-Type", "application/x-www-form-urlencoded").Body.String()
	}
	ebs := func(status int, method, path, body string, headers ...string) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal(send("ebs", method, path, status, []byte(body), headers...).Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	id := func(answer, member string) string {
		t.Helper()
		found := regexp.MustCompile(`<` + member + `>([^<]+)<`).FindStringSubmatch(answer)
		if found == nil {
			t.Fatalf("no %s in %s", member, answer)
		}
		return found[1]
	}
	digest := func(data string) string {
		sum := sha256.Sum256([]byte(data))
		return base64.StdEncoding.EncodeToString(sum[:])
	}
	put := func(status int, snapshot string, block int, data, checksum string) {
		t.Helper()
		send("ebs", "PUT", fmt.Sprintf("/snapshots/%s/blocks/%d", snapshot, block), status, []byte(data), "x-amz-Data-Length", "524288", "x-amz-Checksum", checksum, "x-amz-Checksum-Algorithm", "SHA256")
	}
	complete := func(status int, snapshot, blocks, content string) {
		t.Helper()
		sum := sha256.Sum256([]byte(content))
		ebs(status, "POST", "/snapshots/completion/"+snapshot, "", "x-amz-ChangedBlocksCount", blocks, "x-amz-Checksum", digest(string(sum[:])), "x-amz-Checksum-Algorithm", "SHA256", "x-amz-Checksum-Aggregation-Method", "LINEAR")
	}
	first, second := strings.Repeat("a", catalog.EBSBlockBytes), strings.Repeat("b", catalog.EBSBlockBytes)

	origin := ebs(201, "POST", "/snapshots", `{"VolumeSize":1,"Tags":[{"Key":"Name","Value":"origin"}]}`)["SnapshotId"].(string)
	put(400, origin, 3, first, digest(second))
	put(201, origin, 3, first, digest(first))
	complete(400, origin, "2", first)
	complete(202, origin, "1", first)
	put(400, origin, 4, second, digest(second))

	principal = "builder"
	ec2(403, "DeleteSnapshot", "SnapshotId", origin)
	ec2(403, "CreateVolume", "AvailabilityZone", "us-east-1a", "SnapshotId", origin, "TagSpecification.1.ResourceType", "volume", "TagSpecification.1.Tag.1.Key", "backup")
	volume := id(ec2(200, "CreateVolume", "AvailabilityZone", "us-east-1a", "SnapshotId", origin, "Size", "2", "VolumeType", "gp3"), "volumeId")
	principal = core.Administrator
	ec2(200, "CreateTags", "ResourceId.1", volume, "Tag.1.Key", "backup", "Tag.1.Value", "daily")
	if found := ec2(200, "DescribeVolumes", "Filter.1.Name", "tag:backup", "Filter.1.Value.1", "dai*"); id(found, "volumeId") != volume || id(found, "iops") != "3000" || id(found, "size") != "2" {
		t.Fatal("volume", found)
	}
	if refused := ec2(400, "AttachVolume", "VolumeId", volume, "InstanceId", "i-0123456789abcdef0", "Device", "/dev/sdf"); !strings.Contains(refused, "UnsupportedOperation") {
		t.Fatal("attachment", refused)
	}
	copied := id(ec2(200, "CreateSnapshot", "VolumeId", volume), "snapshotId")
	ec2(200, "DeleteSnapshot", "SnapshotId", origin)
	ec2(200, "DeleteVolume", "VolumeId", volume)

	child := ebs(201, "POST", "/snapshots", `{"VolumeSize":2,"ParentSnapshotId":"`+copied+`"}`)["SnapshotId"].(string)
	put(201, child, 5, second, digest(second))
	complete(202, child, "1", second)
	changed := ebs(200, "GET", "/snapshots/"+child+"/changedblocks?firstSnapshotId="+copied, "")["ChangedBlocks"].([]any)
	if len(changed) != 1 || changed[0].(map[string]any)["BlockIndex"] != float64(5) || changed[0].(map[string]any)["FirstBlockToken"] != nil {
		t.Fatal("changed blocks", changed)
	}
	principal = "builder"
	blocks := ebs(200, "GET", "/snapshots/"+child+"/blocks", "")["Blocks"].([]any)
	principal = core.Administrator
	kept := blocks[0].(map[string]any)
	read := func(status, block int) *httptest.ResponseRecorder {
		t.Helper()
		return send("ebs", "GET", fmt.Sprintf("/snapshots/%s/blocks/%d?blockToken=%s", child, block, url.QueryEscape(kept["BlockToken"].(string))), status, nil)
	}
	if got := read(200, 3); len(blocks) != 2 || got.Body.String() != first || got.Header().Get("x-amz-Checksum") != digest(first) {
		t.Fatal("the content of the first snapshot is lost", blocks, got.Header())
	}
	read(400, 5)
	ec2(200, "DeleteSnapshot", "SnapshotId", copied)
	ec2(200, "DeleteSnapshot", "SnapshotId", child)
	var stored int
	if err := db.Database().QueryRow("SELECT (SELECT count(*) FROM aws_ebs_blocks)+(SELECT count(*) FROM aws_ebs_block_map)").Scan(&stored); err != nil || stored != 0 {
		t.Fatal("content nothing maps", stored, err)
	}
}

// Every documented selector of the listings works on volumes and snapshots, and
// a request that the operations do not take is refused with its own code before
// anything changes.
func TestEC2VolumeRequestsSelectOrAreRefused(t *testing.T) {
	db, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	identities := core.NewIdentities(db)
	stacks, err := NewStackStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.New(db.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator, Authorize: identities.DecisionContext},
		slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "ebs" })); err != nil {
		t.Fatal(err)
	}
	gateway := &Gateway{Store: db, Identities: identities, Stacks: stacks}
	// send sends "Action name=value …" and returns the error code, or the resource
	// IDs of the answer.
	send := func(request string) (string, []string) {
		t.Helper()
		action, rest, _ := strings.Cut(request, " ")
		form := url.Values{"Action": {action}, "Version": {"2016-11-15"}}
		for _, pair := range strings.Fields(rest) {
			name, value, _ := strings.Cut(pair, "=")
			form.Add(name, value)
		}
		r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-Simulator-Service", "ec2")
		r.Header.Set("X-Simulator-Region", "us-east-1")
		r.Header.Set("X-Simulator-Principal", core.Administrator)
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		if code := regexp.MustCompile(`<Code>([^<]+)<`).FindStringSubmatch(w.Body.String()); code != nil || w.Code != 200 {
			if code == nil {
				t.Fatalf("%s: %d %s", request, w.Code, w.Body.String())
			}
			return code[1], nil
		}
		var ids []string
		member := map[bool]string{true: "volumeId", false: "snapshotId"}[strings.Contains(action, "Volume")]
		for _, found := range regexp.MustCompile(`<(`+member+`|nextToken)>([^<]+)<`).FindAllStringSubmatch(w.Body.String(), -1) {
			ids = append(ids, found[2])
		}
		return "", ids
	}
	create := func(request string) string {
		t.Helper()
		code, ids := send(request)
		if code != "" || len(ids) == 0 {
			t.Fatal(request, code, ids)
		}
		return ids[0]
	}
	small := create("CreateVolume AvailabilityZone=us-east-1a Size=1 Encrypted=false TagSpecification.1.ResourceType=volume TagSpecification.1.Tag.1.Key=team TagSpecification.1.Tag.1.Value=red TagSpecification.1.Tag.2.Key=empty")
	large := create("CreateVolume AvailabilityZone=us-east-1b Size=20 VolumeType=io1 Iops=100")
	snapshot := create("CreateSnapshot VolumeId=" + small + " Description=nightly")
	copied := create("CopySnapshot SourceRegion=us-east-1 DestinationRegion=us-east-1 SourceSnapshotId=" + snapshot + " TagSpecification.1.ResourceType=snapshot TagSpecification.1.Tag.1.Key=team")
	for request, want := range map[string][]string{
		"DescribeVolumes":                     {small, large},
		"DescribeVolumes VolumeId.1=" + large: {large},
		"DescribeVolumes Filter.1.Name=size Filter.1.Value.1=2? Filter.1.Value.2=3":                               {large},
		"DescribeVolumes Filter.1.Name=tag-key Filter.1.Value.1=empty Filter.2.Name=tag:team Filter.2.Value.1=r*": {small},
		"DescribeVolumes Filter.1.Name=tag:team Filter.1.Value.1=blue":                                            nil,
		"DescribeVolumes Filter.1.Name=tag:other Filter.1.Value.1=*":                                              nil,
		"DescribeSnapshots Owner.1=self Filter.1.Name=description Filter.1.Value.1=night*":                        {snapshot},
		"DescribeSnapshots Owner.1=000000000000 SnapshotId.1=" + copied:                                           {copied},
		"DescribeSnapshots Owner.1=amazon":                                                                        nil,
	} {
		if code, ids := send(request); code != "" || !slices.Equal(ids, want) {
			t.Errorf("%s: %s %v, want %v", request, code, ids, want)
		}
	}
	for range 4 {
		create("CreateVolume AvailabilityZone=us-east-1a Size=1")
	}
	code, page := send("DescribeVolumes MaxResults=5")
	if code != "" || len(page) != 6 {
		t.Fatal("first page", code, page)
	}
	token := " NextToken=" + page[5]
	if code, page = send("DescribeVolumes MaxResults=5" + token); code != "" || len(page) != 1 {
		t.Fatal("second page", code, page)
	}
	if code, _ = send("DescribeVolumes Filter.1.Name=size Filter.1.Value.1=1" + token); code != "InvalidNextToken" {
		t.Fatal("the token of another listing", code)
	}
	if code, ids := send("ModifyVolume VolumeId=" + small + " Size=2 VolumeType=gp3 Throughput=200"); code != "" || len(ids) != 1 {
		t.Fatal("modify", code, ids)
	}
	const missingVolume, missingSnapshot = "vol-0123456789abcdef0", "snap-0123456789abcdef0"
	for request, want := range map[string]string{
		"CreateVolume Size=1":                                                                                                       "MissingParameter",
		"CreateVolume AvailabilityZone=us-east-1a Size=0":                                                                           "InvalidParameterValue",
		"CreateVolume AvailabilityZone=us-east-1a Size=1 Size=2":                                                                    "InvalidParameterValue",
		"CreateVolume AvailabilityZone=nowhere Size=1":                                                                              "InvalidZone.NotFound",
		"CreateVolume AvailabilityZone=us-east-1a Size=1 Encrypted=true":                                                            "UnsupportedOperation",
		"CreateVolume AvailabilityZone=us-east-1a Size=1 KmsKeyId=key":                                                              "UnsupportedOperation",
		"CreateVolume AvailabilityZone=us-east-1a Size=1 DryRun=true":                                                               "DryRunOperation",
		"CreateVolume AvailabilityZone=us-east-1a Size=1 DryRun=yes":                                                                "InvalidParameterValue",
		"CreateVolume AvailabilityZone=us-east-1a Size=1 ClientToken=" + strings.Repeat("t", 65):                                    "InvalidParameterValue",
		"CreateVolume AvailabilityZone=us-east-1a SnapshotId=snap-1":                                                                "InvalidSnapshotID.Malformed",
		"CreateVolume AvailabilityZone=us-east-1a SnapshotId=" + missingSnapshot:                                                    "InvalidSnapshot.NotFound",
		"CreateVolume AvailabilityZone=us-east-1a Size=1 TagSpecification.1.ResourceType=instance":                                  "InvalidParameterValue",
		"CreateVolume AvailabilityZone=us-east-1a Size=1 TagSpecification.1.Tag.1.Key=a":                                            "InvalidParameterValue",
		"CreateVolume AvailabilityZone=us-east-1a Size=1 TagSpecification.1.ResourceType=volume TagSpecification.1.Tag.1.Key=aws:a": "InvalidParameterValue",
		"ModifyVolume VolumeId=" + small:                                                                                            "MissingParameter",
		"ModifyVolume VolumeId=" + missingVolume + " Size=3":                                                                        "InvalidVolume.NotFound",
		"DeleteVolume VolumeId=vol-1":                                                                                               "InvalidVolumeID.Malformed",
		"DeleteVolume VolumeId=" + missingVolume:                                                                                    "InvalidVolume.NotFound",
		"DeleteSnapshot SnapshotId=" + missingSnapshot:                                                                              "InvalidSnapshot.NotFound",
		"CreateSnapshot VolumeId=" + missingVolume:                                                                                  "InvalidVolume.NotFound",
		"CopySnapshot SourceRegion=nowhere SourceSnapshotId=" + snapshot:                                                            "InvalidParameterValue",
		"CopySnapshot SourceRegion=us-east-1 DestinationRegion=eu-west-1 SourceSnapshotId=" + snapshot:                              "InvalidParameterValue",
		"DescribeVolumes VolumeId.2=" + small:                                                                                       "InvalidParameterValue",
		"DescribeVolumes VolumeId.1=vol-1":                                                                                          "InvalidVolumeID.Malformed",
		"DescribeVolumes VolumeId.1=" + missingVolume:                                                                               "InvalidVolume.NotFound",
		"DescribeVolumes VolumeId.1=" + small + " MaxResults=5":                                                                     "InvalidParameterCombination",
		"DescribeVolumes MaxResults=no":                                                                                             "InvalidMaxResults",
		"DescribeVolumes NextToken=no":                                                                                              "InvalidNextToken",
		"DescribeVolumes Filter.1.Name=color Filter.1.Value.1=red":                                                                  "InvalidParameterValue",
		"DescribeVolumes Filter.1.Name=size":                                                                                        "InvalidParameterValue",
		"DescribeVolumes Filter.1.Name=size Filter.1.Value.2=1":                                                                     "InvalidParameterValue",
	} {
		if code, ids := send(request); code != want {
			t.Errorf("%s: %s %v, want %s", request, code, ids, want)
		}
	}
}
