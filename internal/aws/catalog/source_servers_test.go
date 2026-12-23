package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// sourceLab drives the source servers of one service.
type sourceLab struct {
	*harness
	model string
}

func newSourceLab(h *harness, model string) sourceLab {
	if err := InitEBSStorage(h.db); err != nil {
		h.t.Fatal(err)
	}
	return sourceLab{h, model}
}

func (l sourceLab) call(op string, input map[string]any, status int, code string) map[string]any {
	l.t.Helper()
	r := l.rest(l.model, "POST", "/"+op, input)
	expect(l.t, r, status, code)
	return r.body
}

// report supplies the first block of the first of two disks; status is 0 or
// that of the refusal, whose message contains names.
func (l sourceLab) report(server, content string, full bool, status int, names ...string) SourceDiskReceipt {
	l.t.Helper()
	receipt, err := l.engine.ReportSourceDisks(context.Background(), SourceDiskReport{Service: l.model, Region: "us-east-1", SourceServerID: server, Full: full,
		SourceProperties: json.RawMessage(`{"identificationHints":{"hostname":"web-1","vmWareUuid":"uuid-1"}}`),
		Disks:            []SourceDisk{{DeviceName: "/dev/sda", Bytes: 1 << 30, Blocks: []SourceBlock{{Data: []byte(content)}}}, {DeviceName: "/dev/sdb", Bytes: 1 << 30}}})
	var refused *ControlError
	if status == 0 && err != nil || status != 0 && (!errors.As(err, &refused) || refused.Status != status) {
		l.t.Fatalf("report %q: want %d, got %v", content, status, err)
	}
	for _, name := range names {
		if !strings.Contains(err.Error(), name) {
			l.t.Fatalf("report %q: %v does not name %s", content, err, name)
		}
	}
	return receipt
}

// stored checks how many EBS resources of a kind carry the service's tag.
func (l sourceLab) stored(kind, server string, want int) {
	l.t.Helper()
	var tagged, all int
	if err := l.db.QueryRow("SELECT count(*), count(CASE WHEN json_extract(document,'$.Tags."+replicationRules[l.model].tag+"')=? THEN 1 END) FROM aws_ebs_resources WHERE kind=?", server, kind).Scan(&all, &tagged); err != nil || all != want || tagged != want {
		l.t.Fatalf("want %d %ss, got %d, %d with the tag: %v", want, kind, all, tagged, err)
	}
}

// launch checks the log of the job that op starts and that the first volume it
// names holds content; "" means that no volume was made.
func (l sourceLab) launch(op string, input map[string]any, content string) map[string]any {
	l.t.Helper()
	job := l.call(op, input, 202, "")["job"].(map[string]any)
	events, detail := "", ""
	for _, item := range l.call("DescribeJobLogItems", map[string]any{"jobID": job["jobID"]}, 200, "")["items"].([]any) {
		events += str(item.(map[string]any)["event"]) + " "
		detail += str(lookupPath(item.(map[string]any), "eventData.rawError"))
	}
	made, data := "USING_PREVIOUS_SNAPSHOT ", make([]byte, EBSBlockBytes)
	if copy(data, content) == 0 {
		made = ""
	}
	at := strings.Index(detail, "volume vol-")
	if events != "JOB_START "+made+"LAUNCH_START LAUNCH_FAILED JOB_END " || (at < 0) != (made == "") || !strings.HasSuffix(detail, noInstanceLaunched) || job["status"] != "COMPLETED" || lookupPath(job["participatingServers"].([]any)[0].(map[string]any), "launchStatus") != "FAILED" {
		l.t.Fatalf("job %v: %s%s", job, events, detail)
	}
	if made != "" {
		sum := sha256.Sum256(data)
		if blocks, err := ebsBlocks(l.db, detail[at+7:at+28]); err != nil || len(blocks) != 1 || !bytes.Equal(blocks[0].checksum, sum[:]) {
			l.t.Fatalf("%s holds %v %v", detail, blocks, err)
		}
	}
	return job
}

func TestDRSRecoversRealBlocksFromAPointInTime(t *testing.T) {
	l := newSourceLab(newHarness(t, elasticDisasterRecovery), "drs")
	first := l.report("", "one", false, 0)
	id := first.SourceServerID
	server := map[string]any{"sourceServerID": id}
	newest := map[string]any{"sourceServers": []any{server}}
	tags := map[string]any{}
	for i := range EBSTagLimit {
		tags[fmt.Sprint("k", i)] = "v"
	}
	for _, refused := range []map[string]any{tags, {"": "v"}, {strings.Repeat("k", 129): "v"}, {"k": strings.Repeat("あ", 86)}, {"AWSElasticDisasterRecoveryManaged": "s-other"}} {
		l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "stagingAreaTags": refused}, 400, "ValidationException")
	}
	delete(tags, "k0")
	l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "stagingAreaTags": tags}, 200, "")
	l.now = l.now.Add(time.Minute)
	l.report(id, "two", false, 0)
	l.now = l.now.Add(time.Minute)
	found := l.call("DescribeSourceServers", map[string]any{"filters": map[string]any{"hardwareId": "uuid-1"}}, 200, "")["items"].([]any)[0].(map[string]any)
	if lookupPath(found, "dataReplicationInfo.dataReplicationState") != "STALLED" || lookupPath(found, "dataReplicationInfo.lagDuration") != "PT60S" {
		t.Fatalf("server %v", found)
	}
	points := l.call("DescribeRecoverySnapshots", server, 200, "")["items"].([]any)
	if len(points) != 2 || lookupPath(points[1].(map[string]any), "timestamp") != first.Timestamp {
		t.Fatalf("points in time %v", points)
	}
	drill := map[string]any{"isDrill": true, "sourceServers": []any{map[string]any{"sourceServerID": id, "recoverySnapshotID": points[1].(map[string]any)["snapshotID"]}}}
	l.policy.deny["ec2:CreateVolume"] = true
	l.call("StartRecovery", drill, 403, "AccessDeniedException")
	delete(l.policy.deny, "ec2:CreateVolume")
	l.stored("volume", id, 0)
	l.launch("StartRecovery", drill, "one")
	job := l.launch("StartRecovery", newest, "two")
	if jobs := l.call("DescribeJobs", map[string]any{}, 200, "")["items"].([]any); len(jobs) != 2 || jobs[0].(map[string]any)["jobID"] != job["jobID"] {
		t.Fatalf("jobs %v", jobs)
	}
	last := first
	for range 9 {
		last = l.report(id, "two", false, 0)
	}
	l.stored("snapshot", id, 20) // the 10 newest of 11 points in time
	l.call("StartRecovery", drill, 409, "ConflictException")
	// The second disk of the newest point loses its snapshot: the volume of the
	// first disk is undone too.
	if _, err := l.db.Exec("DELETE FROM aws_ebs_resources WHERE id=?", last.EBSSnapshotIDs[1]); err != nil {
		t.Fatal(err)
	}
	l.launch("StartRecovery", newest, "")
	l.stored("volume", id, 4)
	l.report(id, "three", false, 409)
	l.report(id, "three", true, 0)
	l.stored("snapshot", id, 2)
	l.call("DeleteSourceServer", server, 409, "ConflictException")
	l.call("StopReplication", server, 200, "")
	l.stored("snapshot", id, 0)
	l.report(id, "four", false, 409)
	l.call("StartReplication", server, 200, "")
	l.report(id, "four", false, 0)
	l.call("DisconnectSourceServer", server, 200, "")
	l.call("DeleteSourceServer", server, 204, "")
	l.stored("snapshot", id, 0)
}

func TestMGNStagingTagsKeepTheLimitsOfTheModel(t *testing.T) {
	m, id, _ := mgnImported(t)
	l := newSourceLab(m.harness, "mgn")
	staging := func(tags map[string]any, status int, code string) {
		t.Helper()
		l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "stagingAreaTags": tags}, status, code)
	}
	full := map[string]any{"": "v", "value": strings.Repeat("あ", 256)}
	for i := len(full); i < 50; i++ {
		full[fmt.Sprint("k", i)] = "v"
	}
	staging(map[string]any{"AWSApplicationMigrationServiceManaged": "s-other"}, 400, "ValidationException")
	for _, tags := range []map[string]any{full, {"": "v"}, {"value": full["value"]}} {
		staging(tags, 200, "")
		l.report(id, "one", false, 409, "stagingAreaTags", id)
	}
	staging(map[string]any{"cost": "移行"}, 200, "")
	l.report(id, "one", false, 0)
	l.stored("snapshot", id, 2)
}

func TestMGNLaunchJobsUseTheReportedDisks(t *testing.T) {
	m, id, _ := mgnImported(t)
	l := newSourceLab(m.harness, "mgn")
	m.put("tag.csv", "mgn:server:id,mgn:replication:staging-area-tag:AWSApplicationMigrationServiceManaged\n"+id+",s-other\n")
	expect(t, m.importFile("tag.csv"), 202, "")
	server, servers := map[string]any{"sourceServerID": id}, map[string]any{"sourceServerIDs": []any{id}}
	custom := map[string]any{"sourceServerID": id, "ebsEncryption": "CUSTOM", "ebsEncryptionKeyArn": "arn:aws:kms:us-east-1:000000000000:key/k"}
	state := func(value string) map[string]any {
		return map[string]any{"sourceServerID": id, "lifeCycle": map[string]any{"state": value}}
	}
	l.report("", "one", false, 400)
	l.call("StartTest", servers, 409, "ConflictException")
	l.report(id, "one", false, 0)
	l.report(id, "two", false, 0)
	l.stored("snapshot", id, 2)
	l.call("UpdateReplicationConfiguration", custom, 200, "")
	l.report(id, "three", false, 409)
	l.call("StartTest", servers, 409, "ConflictException")
	l.stored("volume", id, 0)
	l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "ebsEncryption": "DEFAULT"}, 200, "")
	l.policy.deny["ec2:CreateTags"] = true
	l.call("StartTest", servers, 403, "AccessDeniedException")
	delete(l.policy.deny, "ec2:CreateTags")
	tested := l.launch("StartTest", servers, "two")
	l.call("StartCutover", servers, 409, "ConflictException")
	l.call("ChangeServerLifeCycleState", state("CUTOVER"), 409, "ConflictException")
	l.call("ChangeServerLifeCycleState", state("READY_FOR_CUTOVER"), 200, "")
	cut := l.launch("StartCutover", servers, "two")
	life := m.servers(map[string]any{})[0]["lifeCycle"].(map[string]any)
	if life["state"] != "CUTTING_OVER" || lookupPath(life, "lastTest.initiated.jobID") != tested["jobID"] || lookupPath(life, "lastCutover.initiated.jobID") != cut["jobID"] {
		t.Fatalf("life cycle %v", life)
	}
	l.call("DisconnectFromService", server, 200, "")
	l.stored("snapshot", id, 0)
	l.stored("volume", id, 4)
	l.call("ChangeServerLifeCycleState", state("READY_FOR_TEST"), 409, "ConflictException")
	l.call("DeleteSourceServer", server, 204, "")
}
