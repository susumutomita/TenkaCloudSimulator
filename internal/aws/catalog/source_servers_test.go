package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// reportDisk supplies the first block of the only disk of a source server.
func reportDisk(h *harness, service, server, content string) (SourceDiskReceipt, error) {
	h.t.Helper()
	return h.engine.ReportSourceDisks(context.Background(), SourceDiskReport{Service: service, Region: "us-east-1", SourceServerID: server,
		SourceProperties: json.RawMessage(`{"identificationHints":{"hostname":"web-1","vmWareUuid":"uuid-1"},"os":{"fullString":"Linux"}}`),
		Disks:            []SourceDisk{{DeviceName: "/dev/sda", Bytes: 1 << 30, Blocks: []SourceBlock{{Index: 0, Data: []byte(content)}}}}})
}

// launchedVolume returns the only volume that the last launch log names after
// checking that its first block holds content.
func launchedVolume(h *harness, log reply, content string) string {
	h.t.Helper()
	items := log.body["items"].([]any)
	events, detail := []string{}, ""
	for _, item := range items {
		events = append(events, str(item.(map[string]any)["event"]))
		if raw := str(lookupPath(item.(map[string]any), "eventData.rawError")); raw != "" {
			detail = raw
		}
	}
	at := strings.Index(detail, "vol-")
	if strings.Join(events, " ") != "JOB_START USING_PREVIOUS_SNAPSHOT LAUNCH_START LAUNCH_FAILED JOB_END" || at < 0 || !strings.HasSuffix(detail, noInstanceLaunched) {
		h.t.Fatalf("job log %v", items)
	}
	id := detail[at : at+21]
	blocks, err := ebsBlocks(h.db, id)
	data := make([]byte, EBSBlockBytes)
	copy(data, content)
	if want := sha256.Sum256(data); err != nil || len(blocks) != 1 || hex.EncodeToString(blocks[0].checksum) != hex.EncodeToString(want[:]) {
		h.t.Fatalf("volume %s holds %v %v", id, blocks, err)
	}
	return id
}

func TestDRSRecoversRealBlocksFromAPointInTime(t *testing.T) {
	h := newHarness(t, elasticDisasterRecovery)
	if err := InitEBSStorage(h.db); err != nil {
		t.Fatal(err)
	}
	call := func(op string, input map[string]any, status int, code string) reply {
		t.Helper()
		r := h.rest("drs", "POST", "/"+op, input)
		expect(t, r, status, code)
		return r
	}
	count := func(kind string) (n int) {
		_ = h.db.QueryRow("SELECT count(*) FROM aws_ebs_resources WHERE kind=?", kind).Scan(&n)
		return n
	}
	first, err := reportDisk(h, "drs", "", "one")
	if err != nil {
		t.Fatal(err)
	}
	id := first.SourceServerID
	server := map[string]any{"sourceServerID": id}
	call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "ebsEncryption": "DEFAULT"}, 400, "ValidationException")
	call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "stagingAreaTags": map[string]any{"cost": "dr"}}, 200, "")
	h.now = h.now.Add(time.Minute)
	if _, err := reportDisk(h, "drs", id, "two"); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Minute)
	found := call("DescribeSourceServers", map[string]any{"filters": map[string]any{"hardwareId": "uuid-1"}}, 200, "").body["items"].([]any)
	info := found[0].(map[string]any)["dataReplicationInfo"].(map[string]any)
	if info["dataReplicationState"] != "STALLED" || lookupPath(info, "dataReplicationError.error") != "AGENT_NOT_SEEN" || info["lagDuration"] != "PT60S" {
		t.Fatalf("replication %v", info)
	}
	page := call("DescribeRecoverySnapshots", map[string]any{"sourceServerID": id, "maxResults": 1}, 200, "")
	page = call("DescribeRecoverySnapshots", map[string]any{"sourceServerID": id, "maxResults": 1, "nextToken": page.body["nextToken"]}, 200, "")
	oldest := page.body["items"].([]any)[0].(map[string]any)
	if oldest["timestamp"] != first.Timestamp || page.body["nextToken"] != nil {
		t.Fatalf("second page %v", page.body)
	}
	order := map[string]any{"isDrill": true, "tags": map[string]any{"run": "1"}, "sourceServers": []any{map[string]any{"sourceServerID": id, "recoverySnapshotID": oldest["snapshotID"]}}}
	h.policy.deny["ec2:CreateVolume"] = true
	call("StartRecovery", order, 403, "AccessDeniedException")
	delete(h.policy.deny, "ec2:CreateVolume")
	if jobs := call("DescribeJobs", map[string]any{}, 200, "").body["items"].([]any); len(jobs) != 0 || count("volume") != 0 {
		t.Fatalf("a denied launch left %v", jobs)
	}
	job := call("StartRecovery", order, 202, "").body["job"].(map[string]any)
	if job["status"] != "COMPLETED" || job["initiatedBy"] != "START_DRILL" || job["participatingServers"].([]any)[0].(map[string]any)["launchStatus"] != "FAILED" || lookupPath(job, "tags.run") != "1" {
		t.Fatalf("job %v", job)
	}
	launchedVolume(h, call("DescribeJobLogItems", map[string]any{"jobID": job["jobID"]}, 200, ""), "one")
	call("StartRecovery", map[string]any{"sourceServers": []any{server}}, 202, "")
	jobs := call("DescribeJobs", map[string]any{"maxResults": 1}, 200, "").body["items"].([]any)
	if len(jobs) != 1 || jobs[0].(map[string]any)["initiatedBy"] != "START_RECOVERY" {
		t.Fatalf("the newest job is not first: %v", jobs)
	}
	launchedVolume(h, call("DescribeJobLogItems", map[string]any{"jobID": jobs[0].(map[string]any)["jobID"]}, 200, ""), "two")

	call("DeleteSourceServer", server, 409, "ConflictException")
	call("StopReplication", server, 200, "")
	call("StartRecovery", map[string]any{"sourceServers": []any{server}}, 409, "ConflictException")
	var refused *ControlError
	if _, err := reportDisk(h, "drs", id, "three"); !errors.As(err, &refused) || refused.Status != 409 || count("snapshot") != 0 || count("volume") != 2 {
		t.Fatalf("a stopped server: %v, %d snapshots, %d volumes", err, count("snapshot"), count("volume"))
	}
	call("StartReplication", server, 200, "")
	if _, err := reportDisk(h, "drs", id, "three"); err != nil {
		t.Fatal(err)
	}
	gone := call("DisconnectSourceServer", server, 200, "")
	if disks := lookupPath(gone.body, "dataReplicationInfo.replicatedDisks").([]any); mgnNumber(disks[0].(map[string]any)["totalStorageBytes"]) != 0 || lookupPath(gone.body, "dataReplicationInfo.lagDuration") != nil {
		t.Fatalf("disconnected %v", gone.body)
	}
	call("DeleteSourceServer", server, 204, "")
}
