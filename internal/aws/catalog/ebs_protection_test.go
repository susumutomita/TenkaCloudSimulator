package catalog

import (
	"crypto/sha256"
	"database/sql"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

const ebsDay = 24 * time.Hour

// ebsLab drives the EBS operations of Amazon EC2 and the rules of Recycle Bin.
type ebsLab struct{ *harness }

func newEBSLab(t *testing.T) ebsLab {
	return ebsLab{newHarness(t, recycleBin, ec2Networking, elasticBlockStore)}
}

// ec2 sends one request and requires its status and every text of want in the
// answer; a text that starts with "!" must not be there.
func (l ebsLab) ec2(status int, action, parameters string, want ...string) string {
	l.t.Helper()
	request := httptest.NewRequest("POST", "/", strings.NewReader("Version=2016-11-15&Action="+action+"&"+parameters))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	sign(request, "ec2", "us-east-1")
	r := l.send(request)
	for _, text := range want {
		if absent, not := strings.CutPrefix(text, "!"); strings.Contains(r.raw, absent) == not {
			l.t.Errorf("%s %s: want %s in %s", action, parameters, text, r.raw)
		}
	}
	if r.status != status {
		l.t.Fatalf("%s %s: want %d, got %d %s", action, parameters, status, r.status, r.raw)
	}
	return r.raw
}

// change runs one change of the store as another service would.
func (l ebsLab) change(run func(*sql.Tx) error) {
	l.t.Helper()
	tx, err := l.db.Begin()
	if err != nil {
		l.t.Fatal(err)
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		l.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		l.t.Fatal(err)
	}
}

func (l ebsLab) volume(snapshot string, tags map[string]string) (id string) {
	l.t.Helper()
	l.change(func(tx *sql.Tx) error {
		v, err := CreateEBSVolume(tx, l.now, EBSVolume{ID: NewEBSID("volume"), Region: "us-east-1", Zone: "us-east-1a", Type: "gp3", SnapshotID: snapshot, SizeGiB: 1, Tags: tags}, "")
		id = v.ID
		return err
	})
	return id
}

// snapshot stores a completed snapshot with one block of content.
func (l ebsLab) snapshot(content string, tags map[string]string) string {
	l.t.Helper()
	id, data := NewEBSID("snapshot"), make([]byte, EBSBlockBytes)
	copy(data, content)
	l.change(func(tx *sql.Tx) error {
		return importEBSSnapshot(tx, l.now, EBSSnapshot{ID: id, Region: "us-east-1", SizeGiB: 1, Tags: tags}, []ebsContent{{index: 0, sum: sha256.Sum256(data), data: data}})
	})
	return id
}

func (l ebsLab) remove(kind, id string) {
	l.t.Helper()
	l.change(func(tx *sql.Tx) error { return DeleteEBS(tx, l.now, kind, "us-east-1", id) })
}

func (l ebsLab) rule(status int, body map[string]any) string {
	l.t.Helper()
	r := l.rest(rbinModel, "POST", "/rules", body)
	expect(l.t, r, status, map[int]string{400: "ValidationException"}[status])
	return str(r.body["Identifier"])
}

func rbinDaysOf(days int, resource string, more ...any) map[string]any {
	rule := map[string]any{"ResourceType": resource, "RetentionPeriod": map[string]any{"RetentionPeriodValue": days, "RetentionPeriodUnit": "DAYS"}}
	for i := 0; i < len(more); i += 2 {
		rule[more[i].(string)] = more[i+1]
	}
	return rule
}

func rbinPairs(key, value string) []any {
	return []any{map[string]any{"ResourceTagKey": key, "ResourceTagValue": value}}
}

// The matching rule with the longest retention keeps a deleted resource. It is
// missing everywhere until it is restored, and gone when its time has passed.
func TestRecycleBinKeepsWhatItsRulesMatch(t *testing.T) {
	l := newEBSLab(t)
	l.rule(400, rbinDaysOf(8, "EBS_VOLUME"))
	l.rule(400, rbinDaysOf(1, "EC2_IMAGE"))
	l.rule(400, rbinDaysOf(1, "EBS_VOLUME", "ResourceTags", rbinPairs("a", ""), "ExcludeResourceTags", rbinPairs("b", "")))
	l.rule(201, rbinDaysOf(2, "EBS_SNAPSHOT", "ExcludeResourceTags", rbinPairs("tier", "scratch")))
	longest := l.rule(201, rbinDaysOf(9, "EBS_SNAPSHOT", "ResourceTags", rbinPairs("tier", "gold")))
	plain, gold, scratch := l.snapshot("plain", nil), l.snapshot("gold", map[string]string{"tier": "gold"}), l.snapshot("scratch", map[string]string{"tier": "scratch"})
	volume := l.volume("", nil)
	for _, id := range []string{plain, gold, scratch} {
		l.remove("snapshot", id)
	}
	l.remove("volume", volume)
	expect(t, l.rest(rbinModel, "DELETE", "/rules/"+longest, nil), 204, "") // It stays for what is in the bin.

	l.ec2(200, "ListSnapshotsInRecycleBin", "", plain, gold, "!"+scratch, "<recycleBinExitTime>2026-11-15T12:00:00.000Z<")
	l.ec2(200, "ListVolumesInRecycleBin", "", "!"+volume)
	l.ec2(400, "DescribeSnapshotAttribute", "Attribute=createVolumePermission&SnapshotId="+gold, "InvalidSnapshot.NotFound")
	if left, err := EBSSnapshots(l.db, "us-east-1", l.now); err != nil || len(left) != 0 {
		t.Fatal("in use", left, err)
	}
	l.now = l.now.Add(2 * ebsDay)
	l.ec2(200, "ListSnapshotsInRecycleBin", "", "!"+plain, gold)
	l.ec2(400, "RestoreSnapshotFromRecycleBin", "SnapshotId="+plain, "InvalidSnapshot.NotFound")
	l.ec2(200, "RestoreSnapshotFromRecycleBin", "SnapshotId="+gold, "<status>completed<")
	l.ec2(200, "ListSnapshotsInRecycleBin", "", "!"+gold)
	if left, err := EBSSnapshots(l.db, "us-east-1", l.now); err != nil || len(left) != 1 || left[0].Blocks != 1 {
		t.Fatal("restored", left, err)
	}
	l.volume("", nil)
	var rows, blocks int
	if err := l.db.QueryRow("SELECT (SELECT count(*) FROM aws_ebs_resources WHERE kind='snapshot'), (SELECT count(*) FROM aws_ebs_blocks)").Scan(&rows, &blocks); err != nil || rows != 1 || blocks != 1 {
		t.Fatal("content of what left the bin", rows, blocks, err)
	}
}

// A rule that is locked, or waits for its unlock, cannot change.
func TestRecycleBinRuleLock(t *testing.T) {
	l := newEBSLab(t)
	delay := func(days int) map[string]any {
		return map[string]any{"LockConfiguration": map[string]any{"UnlockDelay": map[string]any{"UnlockDelayValue": days, "UnlockDelayUnit": "DAYS"}}}
	}
	l.rule(400, rbinDaysOf(1, "EBS_VOLUME", "ResourceTags", rbinPairs("a", "b"), "LockConfiguration", delay(7)["LockConfiguration"]))
	path := "/rules/" + l.rule(201, rbinDaysOf(1, "EBS_VOLUME", "LockConfiguration", delay(7)["LockConfiguration"]))
	step := func(status int, method, path string, body, state any) {
		t.Helper()
		r := l.rest(rbinModel, method, path, body)
		expect(t, r, status, map[int]string{409: "ConflictException", 400: "ValidationException"}[status])
		if status == 200 && r.body["LockState"] != state {
			t.Fatalf("%s %s: want %v, got %v", method, path, state, r.raw)
		}
	}
	step(409, "PATCH", path, map[string]any{"Description": "x"}, nil)
	step(409, "PATCH", path+"/lock", delay(7), nil)
	step(200, "PATCH", path+"/unlock", nil, "pending_unlock")
	step(409, "PATCH", path+"/unlock", nil, nil)
	step(409, "DELETE", path, nil, nil)
	step(409, "PATCH", path+"/lock", delay(8), nil)
	step(200, "PATCH", path+"/lock", delay(7), "locked")
	step(200, "PATCH", path+"/unlock", nil, "pending_unlock")
	l.now = l.now.Add(7*ebsDay - time.Second)
	step(409, "PATCH", path, map[string]any{"Description": "x"}, nil)
	l.now = l.now.Add(time.Second)
	step(200, "GET", path, nil, "unlocked")
	step(400, "PATCH", path, map[string]any{"ResourceType": "EBS_VOLUME"}, nil)
	step(200, "PATCH", path, map[string]any{"ResourceTags": rbinPairs("a", "b")}, "unlocked")
	step(400, "PATCH", path+"/lock", delay(8), nil)
	expect(t, l.rest(rbinModel, "DELETE", path, nil), 204, "")
}

// No service deletes a locked snapshot, and a lock in compliance mode only
// grows once its cooling-off period is over.
func TestLockedSnapshotsCannotBeDeleted(t *testing.T) {
	l := newEBSLab(t)
	id := l.snapshot("a", nil)
	lock := func(status int, parameters string, want ...string) {
		t.Helper()
		l.ec2(status, "LockSnapshot", "SnapshotId="+id+"&"+parameters, want...)
	}
	kept := func() {
		t.Helper()
		l.change(func(tx *sql.Tx) error {
			if deleted, err := rbinRules(nil).expire(tx, l.now, "us-east-1", id); err != nil || deleted {
				t.Fatal("a policy deleted a locked snapshot", err)
			}
			if err := DeleteEBS(tx, l.now, "snapshot", "us-east-1", id); err == nil {
				t.Fatal("a locked snapshot was deleted")
			}
			return nil
		})
	}
	lock(400, "LockMode=governance", "InvalidParameterCombination")
	lock(400, "LockMode=governance&LockDuration=1&CoolOffPeriod=1", "InvalidParameterCombination")
	lock(400, "LockMode=governance&ExpirationDate=2026-11-06T12:00:00Z", "InvalidParameterValue")
	lock(200, "LockMode=governance&LockDuration=1", "<lockState>governance<", "<lockExpiresOn>2026-11-07T12:00:00.000Z<", "!coolOff")
	kept()
	l.ec2(200, "UnlockSnapshot", "SnapshotId="+id)
	l.ec2(400, "UnlockSnapshot", "SnapshotId="+id, "IncorrectState")
	lock(200, "LockMode=compliance&LockDuration=2&CoolOffPeriod=3", "<lockState>compliance-cooloff<", "<coolOffPeriodExpiresOn>2026-11-06T15:00:00.000Z<")
	kept()
	l.now = l.now.Add(3 * time.Hour)
	l.ec2(200, "DescribeLockedSnapshots", "Filter.1.Name=lock-state&Filter.1.Value.1=compliance", id)
	l.ec2(400, "UnlockSnapshot", "SnapshotId="+id, "IncorrectState")
	lock(400, "LockMode=compliance&LockDuration=1", "IncorrectState")
	lock(400, "LockMode=governance&LockDuration=9", "IncorrectState")
	lock(400, "LockMode=compliance&LockDuration=9&CoolOffPeriod=1", "IncorrectState")
	lock(200, "LockMode=compliance&LockDuration=3", "<lockExpiresOn>2026-11-09T12:00:00.000Z<")
	kept()
	l.now = l.now.Add(3 * ebsDay)
	l.ec2(200, "DescribeLockedSnapshots", "", "<lockState>expired<")
	if s, err := ebsSnapshot(l.db, "us-east-1", id, l.now); err != nil || !s.Released {
		t.Fatal("a policy manages a snapshot it could not delete", err)
	}
	l.remove("snapshot", id)

	// The lock of a pending snapshot starts when the snapshot is completed.
	pending := EBSSnapshot{ID: NewEBSID("snapshot"), Region: "us-east-1", SizeGiB: 1, Timeout: 3 * ebsDay}
	l.change(func(tx *sql.Tx) (err error) {
		pending, err = startEBSSnapshot(tx, l.now, pending, "")
		return err
	})
	l.ec2(200, "LockSnapshot", "LockMode=governance&LockDuration=1&SnapshotId="+pending.ID, "!lockExpiresOn")
	l.now = l.now.Add(2 * ebsDay)
	l.ec2(200, "DescribeLockedSnapshots", "SnapshotId.1="+pending.ID, "<lockState>governance<")
	l.change(func(tx *sql.Tx) error {
		s, err := ebsPending(tx, "us-east-1", pending.ID, l.now)
		if err != nil {
			return err
		}
		return ebsFinish(tx, l.now, s)
	})
	l.now = l.now.Add(ebsDay - time.Second)
	l.ec2(200, "DescribeLockedSnapshots", "SnapshotId.1="+pending.ID, "<lockState>governance<")
}

// An archived snapshot has no readable blocks and is not shared; a temporary
// restore ends on the clock.
func TestArchivedAndSharedSnapshots(t *testing.T) {
	l := newEBSLab(t)
	id := "SnapshotId=" + l.snapshot("a", nil)
	usable := func(want bool) {
		t.Helper()
		if _, err := ebsUsable(l.db, "us-east-1", strings.TrimPrefix(id, "SnapshotId="), l.now); (err == nil) != want {
			t.Fatal("usable", err)
		}
	}
	shared := func(want ...string) {
		t.Helper()
		l.ec2(200, "DescribeSnapshotAttribute", "Attribute=createVolumePermission&"+id, want...)
	}
	l.ec2(200, "EnableSnapshotBlockPublicAccess", "State=block-new-sharing")
	l.ec2(400, "ModifySnapshotAttribute", id+"&CreateVolumePermission.Add.1.Group=all", "OperationNotPermitted")
	l.ec2(200, "DisableSnapshotBlockPublicAccess", "", "<state>unblocked<")
	l.ec2(200, "ModifySnapshotAttribute", id+"&CreateVolumePermission.Add.1.Group=all&CreateVolumePermission.Add.2.UserId=111122223333")
	l.ec2(200, "ModifySnapshotAttribute", id+"&OperationType=add&UserId.1=444455556666")
	l.ec2(200, "ModifySnapshotAttribute", id+"&OperationType=remove&UserId.1=111122223333")
	for _, wrong := range []string{"&OperationType=add&UserId.1=12", "&OperationType=add&UserId.1=all", "&OperationType=add&UserGroup.1=111122223333", "&CreateVolumePermission.Add.1.UserId=all"} {
		l.ec2(400, "ModifySnapshotAttribute", id+wrong, "InvalidUserID.Malformed")
	}
	l.ec2(400, "ModifySnapshotAttribute", id+"&CreateVolumePermission.Add.1.UserId=111122223333&CreateVolumePermission.Remove.1.UserId=444455556666", "InvalidParameterCombination")
	shared("<group>all<", "444455556666", "!111122223333")

	l.ec2(400, "RestoreSnapshotTier", id, "IncorrectState")
	l.ec2(200, "ModifySnapshotTier", id+"&StorageTier=archive")
	usable(false)
	shared("!444455556666")
	l.ec2(400, "ModifySnapshotTier", id, "IncorrectState")
	l.ec2(400, "ModifySnapshotAttribute", id+"&OperationType=add&UserId.1=444455556666", "IncorrectState")
	l.ec2(400, "RestoreSnapshotTier", id+"&TemporaryRestoreDays=181", "InvalidParameterValue")
	l.ec2(200, "RestoreSnapshotTier", id, "<restoreDuration>1<")
	l.ec2(200, "RestoreSnapshotTier", id+"&TemporaryRestoreDays=2")
	l.ec2(200, "DescribeSnapshotTierStatus", "Filter.1.Name=last-tiering-operation&Filter.1.Value.1=temporary-restore-completed", "<storageTier>standard<", "<restoreExpiryTime>2026-11-08T12:00:00.000Z<")
	l.ec2(400, "ModifySnapshotTier", id, "IncorrectState")
	usable(true)
	l.now = l.now.Add(2 * ebsDay)
	usable(false)
	l.ec2(200, "RestoreSnapshotTier", id+"&PermanentRestore=true", "!restoreDuration")
	l.now = l.now.Add(200 * ebsDay)
	usable(true)
}

// A copy holds the content of its source, and the records name what was asked.
func TestVolumeCopiesAndRecords(t *testing.T) {
	l := newEBSLab(t)
	source := l.volume(l.snapshot("a", nil), map[string]string{"owner": "a"})
	l.ec2(412, "CopyVolumes", "DryRun=true&SourceVolumeId="+source, "DryRunOperation")
	l.ec2(400, "CopyVolumes", "SourceVolumeId=vol-1", "InvalidVolumeID.Malformed")
	request := "ClientToken=one&Size=2&TagSpecification.1.ResourceType=volume&TagSpecification.1.Tag.1.Key=team&TagSpecification.1.Tag.1.Value=b&SourceVolumeId=" + source
	l.policy.deny["ec2:CreateTags"] = true
	l.ec2(403, "CopyVolumes", request, "UnauthorizedOperation")
	delete(l.policy.deny, "ec2:CreateTags")
	made := l.ec2(200, "CopyVolumes", request, "<volumeType>gp2<", "<sourceVolumeId>"+source, "<key>team<", "!owner")
	copied := regexp.MustCompile(`<volumeId>(vol-\w+)<`).FindStringSubmatch(made)[1]
	if blocks, err := ebsBlocks(l.db, copied); err != nil || len(blocks) != 1 {
		t.Fatal("content of the copy", blocks, err)
	}
	l.ec2(200, "CopyVolumes", request, copied)
	l.ec2(400, "CopyVolumes", "ClientToken=one&SourceVolumeId="+source, "IdempotentParameterMismatch")
	l.ec2(400, "CopyVolumes", "Size=1&SourceVolumeId="+copied, "InvalidParameterValue")
	l.change(func(tx *sql.Tx) error {
		_, _, err := ModifyEBSVolume(tx, l.now, "us-east-1", source, EBSVolumeChange{SizeGiB: 3})
		return err
	})
	l.ec2(200, "DescribeVolumesModifications", "", source, "!"+copied, "<originalSize>1<", "<targetSize>3<", "<startTime>2026-11-06T12:00:00.000Z<")
	first := l.ec2(200, "DescribeVolumeStatus", "MaxResults=1", source, "!"+copied, "<initializationType>default<")
	token := regexp.MustCompile(`<nextToken>(\w+)<`).FindStringSubmatch(first)[1]
	l.ec2(200, "DescribeVolumeStatus", "MaxResults=1&NextToken="+token, copied, "!"+source, "<initializationType>volume-copy<", "!nextToken")
	l.ec2(400, "DescribeVolumesModifications", "NextToken="+token, "InvalidNextToken")
	l.ec2(400, "DescribeVolumeStatus", "VolumeId.1=vol-ffffffff", "InvalidVolume.NotFound")
	l.ec2(200, "DescribeVolumeStatus", url.Values{"Filter.1.Name": {"tag:team"}, "Filter.1.Value.1": {"b"}}.Encode(), copied, "!"+source)
	l.policy.deny["ec2:DescribeVolumeStatus"], l.policy.deny["ec2:ModifyVolumeAttribute"] = true, true
	l.ec2(403, "DescribeVolumeStatus", "", "UnauthorizedOperation")
	l.ec2(403, "ModifyVolumeAttribute", "AutoEnableIO.Value=true&VolumeId="+source, "UnauthorizedOperation")
	delete(l.policy.deny, "ec2:ModifyVolumeAttribute")
	l.ec2(200, "ModifyVolumeAttribute", "AutoEnableIO.Value=true&VolumeId="+source)
	l.ec2(200, "DescribeVolumeAttribute", "Attribute=autoEnableIO&VolumeId="+source, "<value>true<")
}
