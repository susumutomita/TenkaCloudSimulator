package catalog

import (
	"database/sql"
	"errors"
	"maps"
	"regexp"
	"slices"
	"time"
)

// The Amazon EC2 operations on EBS volumes and snapshots that are not native
// (internal/aws/ec2_volumes.go has those that create, change, list and delete
// them): copies and records of volumes, and what protects a snapshot. State and
// rules are in ebs_store.go and ebs_protection.go; this file has the requests
// and the answers.

// ebsOps are the operations. ebsOn, ebsSetting and ebsListing are the only ways
// to declare one, and each authorizes the caller before the store is read.
var ebsOps = slices.Concat([]Op{
	{Name: "CopyVolumes", Kind: Native, Handle: ebsCopyVolume},
	ebsOn("DescribeVolumeAttribute", "volume", ebsVolumeAttribute),
	ebsOn("ModifyVolumeAttribute", "volume", ebsChangeVolumeAttribute),
	ebsOn("RestoreVolumeFromRecycleBin", "volume", func(q *request, tx *sql.Tx, id string) (map[string]any, error) {
		return ebsDone, restoreEBS(tx, q.now(), "volume", q.region, id)
	}),
	ebsOn("RestoreSnapshotFromRecycleBin", "snapshot", ebsRestoreSnapshot),
	ebsOn("DescribeSnapshotAttribute", "snapshot", ebsSnapshotAttribute),
	ebsOn("ModifySnapshotAttribute", "snapshot", ebsChangeSnapshotAttribute),
	ebsOn("ResetSnapshotAttribute", "snapshot", ebsResetSnapshotAttribute),
	ebsOn("LockSnapshot", "snapshot", ebsLockSnapshot),
	ebsOn("UnlockSnapshot", "snapshot", func(q *request, tx *sql.Tx, id string) (map[string]any, error) {
		return map[string]any{"SnapshotId": id}, unlockEBSSnapshot(tx, q.now(), q.region, id)
	}),
	ebsOn("ModifySnapshotTier", "snapshot", func(q *request, tx *sql.Tx, id string) (map[string]any, error) {
		return map[string]any{"SnapshotId": id, "TieringStartTime": q.now()}, archiveEBSSnapshot(tx, q.now(), q.region, id)
	}),
	ebsOn("RestoreSnapshotTier", "snapshot", ebsRestoreTier),
	ebsSetting("GetSnapshotBlockPublicAccessState", nil),
	ebsSetting("EnableSnapshotBlockPublicAccess", func(q *request) (string, error) {
		if state := dataText(q.input["State"]); state != ebsUnblocked {
			return state, nil
		}
		return "", ebsRefuse("InvalidParameterValue", "State must be block-all-sharing or block-new-sharing.")
	}),
	ebsSetting("DisableSnapshotBlockPublicAccess", func(*request) (string, error) { return ebsUnblocked, nil }),
}, ebsListings)

var ebsDone = map[string]any{"Return": true}

var ebsBounds = []string{
	"EBS: CopyVolumes, the volume and snapshot attributes, DescribeVolumeStatus, DescribeVolumesModifications, snapshot locks, the archive tier, block public access and the Recycle Bin work on the volumes and snapshots of the native EC2 operations. A copy of a volume is in the zone of its source, gp2 unless VolumeType says otherwise, available at once and shares the stored blocks; Encrypted is not in the pinned model, and MultiAttachEnabled true is refused. Its snapshots cannot be compared with those of the source by ListChangedBlocks, a simulator choice.",
	"DescribeVolumeStatus answers ok with io-enabled passed for every volume, because nothing here can impair a stored block, and has no events or actions. AutoEnableIO is stored and changes nothing. DescribeVolumesModifications has the last ModifyVolume of each volume, always completed, and leaves out volumes that never changed. EnableVolumeIO returns UnsupportedOperation.",
	"Sharing settings are stored: up to 100 accounts per snapshot (a simulator limit) and the group all. The simulator has one account per team, so no other account ever sees or uses a shared snapshot. Block public access refuses the group all with OperationNotPermitted and keeps the settings that exist. Product codes are always empty.",
	"A locked snapshot cannot be deleted by any local service. The states governance, compliance-cooloff, compliance and expired follow from the simulator clock. A changed LockDuration counts from the time of the first lock, a simulator choice. Archiving and restoring a snapshot finish at once. An archived snapshot cannot be read, copied, shared or used for a volume, and archiving removes its sharing settings; the documented 90-day minimum is a price and is not simulated, and neither are the quotas of archived snapshots.",
	"The EC2 reference names no error code for a locked, archived or not archived snapshot; the simulator answers IncorrectState. Each list has at most 100 items per page. IAM checks the volume or snapshot ARN, or * for lists and block public access, as the service authorization reference says; the condition keys of snapshot locks are not evaluated.",
}

var ebsIdentifiers = map[string]*regexp.Regexp{
	"volume": regexp.MustCompile(`^vol-(?:[0-9a-f]{8}|[0-9a-f]{17})$`), "snapshot": regexp.MustCompile(`^snap-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)}

func ebsCheckID(kind, id string) error {
	if !ebsIdentifiers[kind].MatchString(id) {
		return ebsRefuse(map[string]string{"volume": "InvalidVolumeID.Malformed", "snapshot": "InvalidSnapshotID.Malformed"}[kind], "The %s ID '%s' is malformed.", kind, clip(id))
	}
	return nil
}

// ebsEC2 gives a refusal of the store to the caller with its EC2 code.
func ebsEC2(err error) error {
	var refused *EBSFailure
	if errors.As(err, &refused) {
		return &fault{kind: "missing", code: refused.Code, message: refused.Message}
	}
	return err
}

// ebsRun authorizes the caller on every resource and runs change, with all its
// reads and writes in one transaction.
func (q *request) ebsRun(change func(tx *sql.Tx) (map[string]any, error), resource string, more ...string) (out map[string]any, err error) {
	for _, resource := range append(more, resource) {
		if err := q.authorize(resource); err != nil {
			return nil, err
		}
	}
	err = q.commit(func(tx *sql.Tx) (err error) {
		out, err = change(tx)
		return ebsEC2(err)
	})
	if err != nil {
		return nil, err
	}
	if q.official.Output == "" {
		return nil, nil
	}
	return q.ec2Answer(out), nil
}

// ebsOn declares an operation on the volume or snapshot that VolumeId or
// SnapshotId names.
func ebsOn(name, kind string, run func(q *request, tx *sql.Tx, id string) (map[string]any, error)) Op {
	member := map[string]string{"volume": "VolumeId", "snapshot": "SnapshotId"}[kind]
	return Op{Name: name, Kind: Native, Handle: func(q *request) (map[string]any, error) {
		id := dataText(q.input[member])
		if err := ebsCheckID(kind, id); err != nil {
			return nil, ebsEC2(err)
		}
		return q.ebsRun(func(tx *sql.Tx) (map[string]any, error) { return run(q, tx, id) }, EBSARN(kind, q.region, id))
	}}
}

// ebsSetting declares an operation on block public access. next is the state
// that the request sets, and nil only reads it.
func ebsSetting(name string, next func(*request) (string, error)) Op {
	return Op{Name: name, Kind: Native, Handle: func(q *request) (map[string]any, error) {
		return q.ebsRun(func(tx *sql.Tx) (map[string]any, error) {
			if next == nil {
				state, err := ebsPublicAccess(tx, q.region)
				return map[string]any{"State": state, "ManagedBy": "account"}, err
			}
			state, err := next(q)
			if err != nil {
				return nil, err
			}
			_, err = tx.Exec("INSERT INTO aws_ebs_public_access(region,state) VALUES(?,?) ON CONFLICT(region) DO UPDATE SET state=excluded.state", q.region, state)
			return map[string]any{"State": state}, err
		}, "*")
	}}
}

func ebsCopyVolume(q *request) (map[string]any, error) {
	source, id := dataText(q.input["SourceVolumeId"]), NewEBSID("volume")
	if err := ebsCheckID("volume", source); err != nil {
		return nil, ebsEC2(err)
	}
	if q.input["MultiAttachEnabled"] == true {
		return nil, &fault{kind: "unsupported", message: "MultiAttachEnabled is supported only as false: no instance can attach a volume."}
	}
	v := EBSVolume{ID: id, Region: q.region, SourceVolumeID: source, Type: dataText(q.input["VolumeType"]), Tags: map[string]string{}}
	for member, setting := range map[string]*int64{"Size": &v.SizeGiB, "Iops": &v.IOPS, "Throughput": &v.Throughput} {
		if value, sent := q.input[member].(int64); sent {
			if *setting = value; value < 1 {
				return nil, invalid("%s must be a positive integer.", member)
			}
		}
	}
	specifications, _ := q.input["TagSpecifications"].([]any)
	for _, specification := range specifications {
		tags, _ := lookupPath(specification.(map[string]any), "Tags").([]any)
		for _, tag := range tags {
			v.Tags[dataText(lookupPath(tag.(map[string]any), "Key"))] = dataText(lookupPath(tag.(map[string]any), "Value"))
		}
	}
	if err := ebsEC2(CheckEBSTags(v.Tags)); err != nil {
		return nil, err
	}
	if len(v.Tags) > 0 {
		if err := q.authorizeAction("ec2:CreateTags", EBSARN("volume", q.region, id)); err != nil {
			return nil, err
		}
	}
	return q.ebsRun(func(tx *sql.Tx) (map[string]any, error) {
		v, err := CreateEBSVolume(tx, q.now(), v, dataText(q.input["ClientToken"]))
		if err != nil {
			return nil, err
		}
		return map[string]any{"Volumes": []any{map[string]any{"VolumeId": v.ID, "SourceVolumeId": v.SourceVolumeID, "Size": v.SizeGiB, "VolumeType": v.Type, "Iops": ebsSet(v.PerformanceIOPS()),
			"Throughput": ebsSet(v.Throughput), "AvailabilityZone": v.Zone, "State": "available", "CreateTime": v.Created, "Encrypted": false, "MultiAttachEnabled": false,
			"Attachments": []any{}, "Tags": ebsTagSet(v.Tags)}}}, nil
	}, EBSARN("volume", q.region, source), EBSARN("volume", q.region, id))
}

// ebsSet leaves a setting out that the volume type does not have.
func ebsSet(value int64) any {
	if value == 0 {
		return nil
	}
	return value
}

// ebsTime leaves a time out that is not set.
func ebsTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func ebsTagSet(tags map[string]string) []any {
	out := []any{}
	for _, key := range slices.Sorted(maps.Keys(tags)) {
		out = append(out, map[string]any{"Key": key, "Value": tags[key]})
	}
	return out
}

func ebsVolumeAttribute(q *request, tx *sql.Tx, id string) (map[string]any, error) {
	v, err := ebsVolume(tx, q.region, id)
	if q.input["Attribute"] == "productCodes" {
		return map[string]any{"VolumeId": id, "ProductCodes": []any{}}, err
	}
	return map[string]any{"VolumeId": id, "AutoEnableIO": map[string]any{"Value": v.AutoEnableIO}}, err
}

func ebsChangeVolumeAttribute(q *request, tx *sql.Tx, id string) (map[string]any, error) {
	v, err := ebsVolume(tx, q.region, id)
	if err != nil {
		return nil, err
	}
	enable, sent := lookupPath(q.input, "AutoEnableIO.Value").(bool)
	if !sent {
		return nil, ebsRefuse("MissingParameter", "The request must contain the parameter AutoEnableIO.Value.")
	}
	v.AutoEnableIO = enable
	return ebsDone, ebsUpdate(tx, id, v)
}

func ebsRestoreSnapshot(q *request, tx *sql.Tx, id string) (map[string]any, error) {
	if err := restoreEBS(tx, q.now(), "snapshot", q.region, id); err != nil {
		return nil, err
	}
	s, err := ebsSnapshot(tx, q.region, id, q.now())
	out := map[string]any{"SnapshotId": id, "Description": s.Description, "Encrypted": false, "OwnerId": ebsAccount, "StartTime": s.Started, "State": s.State, "VolumeId": s.VolumeID, "VolumeSize": s.SizeGiB}
	if s.State == EBSCompleted {
		out["Progress"] = "100%"
	}
	return out, err
}

func ebsSnapshotAttribute(q *request, tx *sql.Tx, id string) (map[string]any, error) {
	s, err := ebsSnapshot(tx, q.region, id, q.now())
	if q.input["Attribute"] == "productCodes" {
		return map[string]any{"SnapshotId": id, "ProductCodes": []any{}}, err
	}
	permissions := []any{}
	for _, account := range s.Shared {
		member := "UserId"
		if account == ebsEveryone {
			member = "Group"
		}
		permissions = append(permissions, map[string]any{member: account})
	}
	return map[string]any{"SnapshotId": id, "CreateVolumePermissions": permissions}, err
}

// ebsChangeSnapshotAttribute takes the accounts either from
// CreateVolumePermission or from OperationType with UserId and UserGroup.
func ebsChangeSnapshotAttribute(q *request, tx *sql.Tx, id string) (map[string]any, error) {
	if attribute, sent := q.input["Attribute"]; sent && attribute != "createVolumePermission" {
		return nil, ebsRefuse("InvalidParameterValue", "Only the attribute createVolumePermission can be modified.")
	}
	changes := map[string][]string{}
	for member, operation := range map[string]string{"Add": "add", "Remove": "remove"} {
		items, _ := lookupPath(q.input, "CreateVolumePermission."+member).([]any)
		for _, item := range items {
			item := item.(map[string]any) // UserId, Group or both
			for _, member := range []string{"UserId", "Group"} {
				if name, sent := item[member]; sent {
					if err := ebsShareable(member == "Group", dataText(name)); err != nil {
						return nil, err
					}
					changes[operation] = append(changes[operation], dataText(name))
				}
			}
		}
	}
	users, groups := crStrings(q.input["UserIds"]), crStrings(q.input["GroupNames"])
	if err := ebsShareable(false, users...); err != nil {
		return nil, err
	}
	if err := ebsShareable(true, groups...); err != nil {
		return nil, err
	}
	named := slices.Concat(users, groups)
	operation := dataText(q.input["OperationType"])
	if (operation == "") != (len(named) == 0) {
		return nil, ebsRefuse("InvalidParameterCombination", "Send OperationType together with UserId or UserGroup.")
	}
	changes[operation] = append(changes[operation], named...)
	add, remove := changes["add"], changes["remove"]
	if len(add)+len(remove) == 0 {
		return nil, ebsRefuse("MissingParameter", "The request must name an account or a group to add or remove.")
	}
	account := func(name string) bool { return name != ebsEveryone }
	if slices.ContainsFunc(add, account) && slices.ContainsFunc(remove, account) {
		return nil, ebsRefuse("InvalidParameterCombination", "Accounts cannot be added and removed in one request.")
	}
	return ebsDone, shareEBSSnapshot(tx, q.now(), q.region, id, add, remove)
}

func ebsResetSnapshotAttribute(q *request, tx *sql.Tx, id string) (map[string]any, error) {
	if q.input["Attribute"] != "createVolumePermission" {
		return nil, ebsRefuse("InvalidParameterValue", "Only the attribute createVolumePermission can be reset.")
	}
	s, err := ebsSnapshot(tx, q.region, id, q.now())
	if err != nil {
		return nil, err
	}
	s.Shared = nil
	return ebsDone, ebsUpdate(tx, id, s)
}

func ebsLockSnapshot(q *request, tx *sql.Tx, id string) (map[string]any, error) {
	lock := EBSLock{Mode: dataText(q.input["LockMode"])}
	lock.CoolOff, _ = q.input["CoolOffPeriod"].(int64)
	lock.Days, _ = q.input["LockDuration"].(int64)
	var dated bool
	lock.Expires, dated = q.input["ExpirationDate"].(time.Time)
	if dated == (lock.Days != 0) {
		return nil, ebsRefuse("InvalidParameterCombination", "Specify either LockDuration or ExpirationDate.")
	}
	if lock.CoolOff != 0 && lock.Mode != ebsCompliance {
		return nil, ebsRefuse("InvalidParameterCombination", "CoolOffPeriod is for the compliance mode only.")
	}
	s, err := lockEBSSnapshot(tx, q.now(), q.region, id, lock)
	if err != nil {
		return nil, err
	}
	return s.lockRecord(), nil
}

// lockRecord describes the lock. While the snapshot is pending, a lock for a
// number of days has not started.
func (s EBSSnapshot) lockRecord() map[string]any {
	start, end := s.lockPeriod()
	if s.State == EBSPending {
		start = time.Time{}
		end = s.Lock.Expires
	}
	return map[string]any{"SnapshotId": s.ID, "OwnerId": ebsAccount, "LockState": s.LockState, "LockDuration": ebsSet(s.Lock.Days), "CoolOffPeriod": ebsSet(s.Lock.CoolOff),
		"CoolOffPeriodExpiresOn": ebsTime(s.Lock.CoolOffEnd), "LockCreatedOn": s.Lock.Created, "LockDurationStartTime": ebsTime(start), "LockExpiresOn": ebsTime(end)}
}

func ebsRestoreTier(q *request, tx *sql.Tx, id string) (map[string]any, error) {
	permanent := q.input["PermanentRestore"] == true
	days, sent := q.input["TemporaryRestoreDays"].(int64)
	switch {
	case permanent && sent:
		return nil, ebsRefuse("InvalidParameterCombination", "Omit TemporaryRestoreDays with PermanentRestore.")
	case !permanent && !sent:
		days = 1 // the documented default
	case !permanent && (days < 1 || days > 180):
		return nil, ebsRefuse("InvalidParameterValue", "TemporaryRestoreDays is 1 to 180.")
	}
	return map[string]any{"SnapshotId": id, "RestoreStartTime": q.now(), "RestoreDuration": ebsSet(days), "IsPermanentRestore": permanent}, unarchiveEBSSnapshot(tx, q.now(), q.region, id, days)
}

// ebsItem is one element of a list: its identity, its place in the list, and
// the official element, or nil when the resource is not listed.
type ebsItem struct {
	id      string
	seq     int64
	tags    map[string]string
	element map[string]any
}

var (
	ebsVolumeStatusFilters = map[string]string{"availability-zone": "AvailabilityZone", "volume-status.status": "VolumeStatus.Status",
		"volume-status.details-name": "VolumeStatus.Details[].Name", "volume-status.details-status": "VolumeStatus.Details[].Status"}
	ebsModificationFilters = map[string]string{"modification-state": "ModificationState", "original-iops": "OriginalIops", "original-size": "OriginalSize", "original-volume-type": "OriginalVolumeType",
		"originalMultiAttachEnabled": "OriginalMultiAttachEnabled", "target-iops": "TargetIops", "target-size": "TargetSize", "target-volume-type": "TargetVolumeType",
		"targetMultiAttachEnabled": "TargetMultiAttachEnabled", "volume-id": "VolumeId"}
	ebsTierFilters = map[string]string{"snapshot-id": "SnapshotId", "volume-id": "VolumeId", "last-tiering-operation": "LastTieringOperationStatus"}
)

var ebsListings = []Op{
	ebsListing("DescribeVolumeStatus", "VolumeStatuses", ebsVolumeStatusFilters, ebsVolumeItems(false, func(v EBSVolume) map[string]any {
		details := []any{map[string]any{"Name": "io-enabled", "Status": "passed"}, map[string]any{"Name": "io-performance", "Status": "not-applicable"}}
		status := map[string]any{"VolumeId": v.ID, "AvailabilityZone": v.Zone, "Actions": []any{}, "Events": []any{}, "AttachmentStatuses": []any{}}
		kind := ""
		if v.SnapshotID != "" {
			kind = "default"
		} else if v.SourceVolumeID != "" {
			kind = "volume-copy"
		}
		if kind != "" { // An empty volume has nothing to initialize.
			details = append(details, map[string]any{"Name": "initialization-state", "Status": "completed"})
			status["InitializationStatusDetails"] = map[string]any{"InitializationType": kind, "Progress": 100}
		}
		status["VolumeStatus"] = map[string]any{"Status": "ok", "Details": details}
		return status
	})),
	ebsListing("DescribeVolumesModifications", "VolumesModifications", ebsModificationFilters, ebsVolumeItems(false, func(v EBSVolume) map[string]any {
		if v.Modified == nil {
			return nil
		}
		return map[string]any{"VolumeId": v.ID, "ModificationState": "completed", "Progress": 100, "StartTime": v.Modified.At, "EndTime": v.Modified.At,
			"TargetSize": v.SizeGiB, "TargetVolumeType": v.Type, "TargetIops": ebsSet(v.PerformanceIOPS()), "TargetThroughput": ebsSet(v.Throughput), "TargetMultiAttachEnabled": false,
			"OriginalSize": v.Modified.SizeGiB, "OriginalVolumeType": v.Modified.Type, "OriginalIops": ebsSet(v.Modified.IOPS), "OriginalThroughput": ebsSet(v.Modified.Throughput), "OriginalMultiAttachEnabled": false}
	})),
	ebsListing("ListVolumesInRecycleBin", "Volumes", nil, ebsVolumeItems(true, func(v EBSVolume) map[string]any {
		return map[string]any{"VolumeId": v.ID, "VolumeType": v.Type, "Size": v.SizeGiB, "Iops": ebsSet(v.PerformanceIOPS()), "Throughput": ebsSet(v.Throughput), "AvailabilityZone": v.Zone,
			"SnapshotId": ebsText(v.SnapshotID), "SourceVolumeId": ebsText(v.SourceVolumeID), "CreateTime": v.Created, "RecycleBinEnterTime": time.UnixMilli(v.Bin.Entered), "RecycleBinExitTime": time.UnixMilli(v.Bin.Exit)}
	})),
	ebsListing("ListSnapshotsInRecycleBin", "Snapshots", nil, ebsSnapshotItems(true, func(s EBSSnapshot) map[string]any {
		return map[string]any{"SnapshotId": s.ID, "VolumeId": s.VolumeID, "Description": s.Description, "RecycleBinEnterTime": time.UnixMilli(s.Bin.Entered), "RecycleBinExitTime": time.UnixMilli(s.Bin.Exit)}
	})),
	ebsListing("DescribeLockedSnapshots", "Snapshots", map[string]string{"lock-state": "LockState"}, ebsSnapshotItems(false, func(s EBSSnapshot) map[string]any {
		if s.LockState == "" {
			return nil
		}
		return s.lockRecord()
	})),
	ebsListing("DescribeSnapshotTierStatus", "SnapshotTierStatuses", ebsTierFilters, ebsSnapshotItems(false, func(s EBSSnapshot) map[string]any {
		if s.Tiering == nil {
			return nil
		}
		return map[string]any{"SnapshotId": s.ID, "VolumeId": s.VolumeID, "Status": s.State, "OwnerId": ebsAccount, "Tags": ebsTagSet(s.Tags), "StorageTier": s.StorageTier,
			"LastTieringStartTime": s.Tiering.Started, "LastTieringProgress": 100, "LastTieringOperationStatus": s.Tiering.Operation + "-completed",
			"ArchivalCompleteTime": s.Tiering.Archived, "RestoreExpiryTime": ebsTime(s.RestoreExpiry)}
	})),
}

func ebsText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (q *request) ebsPlace(bin bool) ebsPlace {
	if bin {
		return ebsInBin(q.now())
	}
	return ebsInUse
}

func ebsVolumeItems(bin bool, element func(EBSVolume) map[string]any) func(*request, querier) ([]ebsItem, error) {
	return func(q *request, db querier) (items []ebsItem, err error) {
		volumes, err := ebsVolumes(db, q.ebsPlace(bin), q.region)
		for _, v := range volumes {
			items = append(items, ebsItem{v.ID, v.Seq, v.Tags, element(v)})
		}
		return items, err
	}
}

func ebsSnapshotItems(bin bool, element func(EBSSnapshot) map[string]any) func(*request, querier) ([]ebsItem, error) {
	return func(q *request, db querier) (items []ebsItem, err error) {
		snapshots, err := ebsSnapshots(db, q.ebsPlace(bin), q.region, q.now())
		for _, s := range snapshots {
			items = append(items, ebsItem{s.ID, s.Seq, s.Tags, element(s)})
		}
		return items, err
	}
}

// ebsPage bounds the items of one answer.
const ebsPage = 100

// ebsListing declares a list operation: output is the member that holds the
// elements, and filters names the element member that each filter reads.
func ebsListing(name, output string, filters map[string]string, items func(*request, querier) ([]ebsItem, error)) Op {
	return Op{Name: name, Kind: Native, Handle: func(q *request) (map[string]any, error) {
		return q.ebsRun(func(tx *sql.Tx) (map[string]any, error) {
			if sent, _ := q.input["Filters"].([]any); sent != nil {
				if err := q.ec2ParseFilters(sent, filters); err != nil {
					return nil, err
				}
			}
			ids, limit := slices.Concat(crStrings(q.input["VolumeIds"]), crStrings(q.input["SnapshotIds"])), int64(ebsPage)
			size, sized := q.input["MaxResults"].(int64)
			token, _ := q.input["NextToken"].(string)
			if len(ids) > 0 && (sized || token != "") {
				return nil, ebsRefuse("InvalidParameterCombination", "Resource IDs cannot be combined with MaxResults or NextToken.")
			}
			if sized {
				if size < 1 {
					return nil, ebsRefuse("InvalidParameterValue", "MaxResults must be at least 1.")
				}
				limit = min(limit, size)
			}
			scope, after := fingerprint(q.input, "MaxResults", "NextToken"), int64(0)
			if token != "" {
				var valid bool
				if after, valid = pageAfter(token, name, q.region, scope); !valid {
					return nil, ebsRefuse("InvalidNextToken", "The page token belongs to another request.")
				}
			}
			all, err := items(q, tx)
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				if !slices.ContainsFunc(all, func(item ebsItem) bool { return item.id == id }) {
					return nil, ebsMissing(map[bool]string{true: "volume", false: "snapshot"}[q.input["VolumeIds"] != nil], clip(id))
				}
			}
			elements, last, out := []any{}, int64(0), map[string]any{}
			for _, item := range all {
				if item.element == nil || item.seq <= after || len(ids) > 0 && !slices.Contains(ids, item.id) || !q.ec2Selects(row{Document: item.element, Tags: item.tags}) {
					continue
				}
				if int64(len(elements)) == limit {
					out["NextToken"] = pageToken(name, q.region, scope, last)
					break
				}
				elements, last = append(elements, item.element), item.seq
			}
			out[output] = elements
			return out, nil
		}, "*")
	}}
}

// ebsTagKinds are the resource types of the tags that a native operation takes.
var ebsTagKinds = map[string]string{"CopyVolumes": "volume"}
