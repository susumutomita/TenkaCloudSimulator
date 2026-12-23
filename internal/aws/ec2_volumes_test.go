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
