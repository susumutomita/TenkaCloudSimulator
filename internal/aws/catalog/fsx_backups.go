package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Backups of FSx for OpenZFS and FSx for Lustre file systems. A backup holds the
// settings of the file system and of its volumes, with the files of the volumes;
// a Lustre file system has no files here. It is AVAILABLE at once. A backup that
// an earlier version stored as FAILED holds no volumes and cannot be restored.

// fsxBackupVolumes holds the volumes of the file system, the root volume first.
// It is stored beside the official backup members and never answered.
const fsxBackupVolumes = "SimulatorVolumes"

// fsxBackupFilters are the filters that DescribeBackups documents.
var fsxBackupFilters = fsxFilters{"file-system-id": "FileSystem.FileSystemId", "backup-type": "Type", "file-system-type": "FileSystem.FileSystemType", "volume-id": "Volume.VolumeId"}

// fsxLustreVersions are the versions a restore can name, the oldest first.
var fsxLustreVersions = []string{"2.10", "2.12", "2.15"}

// fsxBackupKept applies the filters, which BackupIds overrides.
func fsxBackupKept(input, document map[string]any) bool {
	return input["BackupIds"] != nil || fsxBackupFilters.keep(input, document)
}

// fsxCreateBackup accepts the backup of a file system.
func fsxCreateBackup(input map[string]any) error {
	if err := refuseMembers(input, "UnsupportedOperation", "only an ONTAP volume can be backed up by itself, and the simulator has none. Back up an OpenZFS file system with FileSystemId.", "VolumeId"); err != nil {
		return err
	}
	if input["FileSystemId"] == nil {
		return Failure("BadRequest", "FileSystemId is required.")
	}
	return nil
}

// fsxBackupTargets are the backups and the file system, the resource types of
// CreateBackup in the service authorization reference.
func fsxBackupTargets(q *request) []string {
	return []string{q.fsxARN("backup", "*"), q.fsxARN("fileSystem", dataText(q.input["FileSystemId"]))}
}

func (q *request) fsxARN(kind, id string) string {
	return q.formatARN(q.b.spec.resource(kind), id, id, nil)
}

func fsxBackUp(q *request, tx *sql.Tx, r *row) error {
	id := dataText(q.input["FileSystemId"])
	system, err := findBy(tx, r.Service, r.Region, "fileSystem", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return &fault{kind: "notfound", code: "FileSystemNotFound", message: "The file system " + id + " does not exist."}
	}
	if err != nil {
		return err
	}
	return fsxFillBackup(q, tx, system, r, "UnsupportedOperation")
}

// fsxFillBackup keeps the description of the file system in its backup, which
// outlives the file system, and its volumes with their files. Refusals have the
// code that the operation documents.
func fsxFillBackup(q *request, tx *sql.Tx, system row, backup *row, code string) error {
	if strings.HasPrefix(dataText(lookupPath(system.Document, "LustreConfiguration.DeploymentType")), "SCRATCH_") {
		return Failure(code, "Backups are supported for persistent Lustre file systems, not for scratch file systems.")
	}
	volumes, err := list(tx, system.Service, system.Region, "volume", system.ID)
	if err != nil {
		return err
	}
	kept := make([]any, 0, len(volumes))
	for _, volume := range volumes {
		kept = append(kept, map[string]any{"VolumeId": volume.ID, "Name": volume.Document["Name"], "OpenZFSConfiguration": volume.Document["OpenZFSConfiguration"]})
		if err := fsxCopyFiles(q, tx, volume.ID, "", backup.ID, volume.ID); err != nil {
			return err
		}
	}
	var size int64
	if err := tx.QueryRow("SELECT coalesce(sum(cost),0) FROM aws_fsx_blocks WHERE id IN (SELECT block FROM aws_fsx_extents JOIN aws_fsx_trees ON id=tree WHERE owner=?)", backup.ID).Scan(&size); err != nil {
		return err
	}
	described := maps.Clone(system.Document)
	if described["FileSystemType"] == "OPENZFS" {
		delete(described, "Lifecycle") // It depends on the port, and later the file system may be gone.
	}
	backup.Document["FileSystem"], backup.Document[fsxBackupVolumes], backup.Document["SizeInBytes"] = described, kept, size
	fsxCopyTags(backup, system, "CopyTagsToBackups")
	return nil
}

// fsxRestoreTargets are the backup and the file systems, the resource types of
// CreateFileSystemFromBackup in the service authorization reference.
func fsxRestoreTargets(q *request) []string {
	return []string{q.fsxARN("backup", dataText(q.input["BackupId"])), q.fsxARN("fileSystem", "*")}
}

// fsxPreflight authorizes the resources that an operation names besides its
// own, which the service authorization reference lists for it, and the tags of a
// restored file system. CreateFileSystem does not check the tags yet.
// https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonfsx.html
func fsxPreflight(q *request) error {
	switch q.op.Name {
	case "CreateFileSystemFromBackup":
		if q.input["Tags"] != nil {
			return q.authorizeAction("fsx:TagResource", q.fsxARN("fileSystem", "*"))
		}
	case "CreateVolume":
		if origin := dataText(lookupPath(q.input, "OpenZFSConfiguration.OriginSnapshot.SnapshotARN")); origin != "" {
			return q.authorizeAction("fsx:CreateVolume", origin)
		}
	case "CreateSnapshot":
		return q.fsxAllowed("volume", dataText(q.input["VolumeId"]))
	case "RestoreVolumeFromSnapshot":
		return q.fsxAllowed("snapshot", dataText(q.input["SnapshotId"]))
	}
	return nil
}

// fsxRestore creates a file system with the settings in a backup and those the
// request gives, then its volumes under new IDs, with their files. The network,
// the KMS key and the tags are the request's own.
func fsxRestore(q *request, tx *sql.Tx, r *row) error {
	id := dataText(q.input["BackupId"])
	backup, err := findBy(tx, r.Service, r.Region, "backup", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return &fault{kind: "notfound", code: "BackupNotFound", message: "The backup " + id + " does not exist."}
	}
	if err != nil {
		return err
	}
	if backup.Document["Lifecycle"] != "AVAILABLE" {
		return Failure("BadRequest", fmt.Sprintf("The backup %s is %v. Only an AVAILABLE backup can be restored.", id, backup.Document["Lifecycle"]))
	}
	system := backup.Document["FileSystem"].(map[string]any)
	wanted := stored(q.input).(map[string]any)
	for _, member := range []string{"BackupId", "ClientRequestToken", "Tags"} {
		delete(wanted, member)
	}
	wanted["FileSystemType"] = system["FileSystemType"]
	volumes, _ := backup.Document[fsxBackupVolumes].([]any)
	if system["FileSystemType"] == "OPENZFS" {
		err = fsxRestoredOpenZFS(wanted, system, volumes)
	} else {
		err = fsxRestoredLustre(wanted, system)
	}
	if err != nil {
		return err
	}
	if err := fsxFileSystem(wanted); err != nil {
		return err
	}
	maps.Copy(r.Document, wanted)
	if len(volumes) == 0 {
		return nil
	}
	first := volumes[0].(map[string]any)["VolumeId"]
	root, err := fsxRootVolume(q, tx, r, id, dataText(first))
	if err != nil {
		return err
	}
	// A volume is older than the volumes below it, so its new ID is known first.
	made := map[any]row{first: root}
	for _, item := range volumes[1:] {
		kept := item.(map[string]any)
		settings := kept["OpenZFSConfiguration"].(map[string]any)
		above := made[settings["ParentVolumeId"]]
		settings["ParentVolumeId"], settings["VolumePath"] = above.ID, fsxPath(above)+"/"+dataText(kept["Name"])
		delete(settings, "OriginSnapshot") // It belongs to the former file system.
		volume, err := q.childRow(r, "volume", "CreateVolumeRequest", map[string]any{"Name": kept["Name"], "VolumeType": "OPENZFS", "OpenZFSConfiguration": settings})
		if err != nil {
			return err
		}
		fsxCopyTags(&volume, *r, "CopyTagsToVolumes")
		if err := admitNewResource(tx, q.b.spec.resource("volume"), &volume, nil); err != nil {
			return err
		}
		if err := errors.Join(insertUnchecked(tx, volume), fsxCopyFiles(q, tx, id, dataText(kept["VolumeId"]), volume.ID, "")); err != nil {
			return err
		}
		made[kept["VolumeId"]] = volume
	}
	return withinBudget(tx) // It reads every stored row, so once for all volumes.
}

// fsxInherit gives a configuration in the request the members of the backed up
// one that it leaves out.
func fsxInherit(wanted, system map[string]any, member string) (given, merged map[string]any) {
	given, _ = wanted[member].(map[string]any)
	before, _ := system[member].(map[string]any)
	merged = map[string]any{}
	maps.Copy(merged, before)
	maps.Copy(merged, given)
	wanted[member] = merged
	return given, merged
}

func fsxRestoredOpenZFS(wanted, system map[string]any, volumes []any) error {
	before, _ := Number(system["StorageCapacity"])
	fsxDefaults(wanted, map[string]any{"StorageCapacity": system["StorageCapacity"]})
	capacity, _ := Number(wanted["StorageCapacity"])
	if capacity < before {
		return Failure("BadRequest", "StorageCapacity must be at least that of the backup.")
	}
	if capacity > 128*1024 && wanted["KmsKeyId"] != system["KmsKeyId"] {
		return Failure("BadRequest", "A file system of more than 128 TiB is restored with the KmsKeyId of the file system that was backed up.")
	}
	given, zfs := fsxInherit(wanted, system, "OpenZFSConfiguration")
	delete(zfs, "RootVolumeId")
	if given["DiskIopsConfiguration"] == nil && lookupPath(zfs, "DiskIopsConfiguration.Mode") == "AUTOMATIC" {
		delete(zfs, "DiskIopsConfiguration") // They follow the storage capacity.
	}
	root := maps.Clone(volumes[0].(map[string]any)["OpenZFSConfiguration"].(map[string]any))
	changed, _ := given["RootVolumeConfiguration"].(map[string]any)
	maps.Copy(root, changed)
	zfs["RootVolumeConfiguration"] = root
	return nil
}

// fsxRestoredLustre keeps what a restore cannot change: "You can only restore
// your backup to a file system of the same deployment type, storage class,
// throughput capacity, storage capacity, data compression type".
func fsxRestoredLustre(wanted, system map[string]any) error {
	fsxDefaults(wanted, map[string]any{"StorageCapacity": system["StorageCapacity"], "StorageType": system["StorageType"]})
	given, _ := fsxInherit(wanted, system, "LustreConfiguration")
	for _, member := range []string{"DeploymentType", "PerUnitStorageThroughput", "DataCompressionType"} {
		before := lookupPath(system, "LustreConfiguration."+member)
		if before == nil && member == "DataCompressionType" {
			before = "NONE"
		}
		if value, sent := given[member]; sent && fmt.Sprint(value) != fmt.Sprint(before) {
			return Failure("BadRequest", "LustreConfiguration."+member+" must be that of the backup.")
		}
	}
	for _, member := range []string{"StorageCapacity", "StorageType"} {
		if fmt.Sprint(wanted[member]) != fmt.Sprint(system[member]) {
			return Failure("BadRequest", member+" must be that of the backup.")
		}
	}
	oldest, _ := system["FileSystemTypeVersion"].(string)
	if version, given := wanted["FileSystemTypeVersion"].(string); given {
		if at := slices.Index(fsxLustreVersions, version); at < 0 || at < slices.Index(fsxLustreVersions, oldest) {
			return Failure("BadRequest", "FileSystemTypeVersion must be 2.10, 2.12 or 2.15, and not older than that of the backup.")
		}
	} else if oldest != "" {
		wanted["FileSystemTypeVersion"] = oldest
	}
	return nil
}

// fsxFinalBackup returns the member that configures the deletion of a file
// system and its settings, and whether the deletion takes a final backup: AWS
// takes one of an OpenZFS file system unless SkipFinalBackup is true, and one
// of a Lustre file system only if it is false.
func fsxFinalBackup(q *request, system row) (string, map[string]any, bool) {
	member := "LustreConfiguration"
	if system.Document["FileSystemType"] == "OPENZFS" {
		member = "OpenZFSConfiguration"
	}
	settings, _ := q.input[member].(map[string]any)
	skipped, given := settings["SkipFinalBackup"].(bool)
	if !given {
		skipped = member == "LustreConfiguration"
	}
	return member, settings, !skipped
}

// fsxDeleteFileSystem refuses tags for a final backup that is not taken.
func fsxDeleteFileSystem(input map[string]any) error {
	lustre, _ := input["LustreConfiguration"].(map[string]any)
	zfs, _ := input["OpenZFSConfiguration"].(map[string]any)
	if lustre["FinalBackupTags"] != nil && lustre["SkipFinalBackup"] != false || zfs["FinalBackupTags"] != nil && zfs["SkipFinalBackup"] == true {
		return Failure("BadRequest", "FinalBackupTags need a final backup; change SkipFinalBackup to take one.")
	}
	return nil
}

// fsxFinalBackupAllowed requires the permissions that the service authorization
// reference lists beside fsx:DeleteFileSystem for a final backup.
func fsxFinalBackupAllowed(q *request, system row, _ *row) error {
	_, settings, taken := fsxFinalBackup(q, system)
	if !taken {
		return nil
	}
	for _, arn := range []string{q.fsxARN("backup", "*"), system.ARN} {
		if err := q.authorizeAction("fsx:CreateBackup", arn); err != nil {
			return err
		}
	}
	if settings["FinalBackupTags"] != nil {
		return q.authorizeAction("fsx:TagResource", q.fsxARN("backup", "*"))
	}
	return nil
}

// fsxDeletingFileSystem refuses to delete child volumes that the request does
// not mention and takes the final backup, while the volumes still exist.
func fsxDeletingFileSystem(q *request, tx querier, r row) error {
	member, settings, taken := fsxFinalBackup(q, r)
	for _, other := range []string{"LustreConfiguration", "OpenZFSConfiguration"} {
		if other != member && q.input[other] != nil {
			return Failure("BadRequest", other+": applies to another file system type.")
		}
	}
	volumes, err := list(tx, r.Service, r.Region, "volume", r.ID)
	if err != nil {
		return err
	}
	if len(volumes) > 1 && !fsxDeletesBelow(q.input) {
		return Failure("BadRequest", "The file system has child volumes; delete them with the option DELETE_CHILD_VOLUMES_AND_SNAPSHOTS.")
	}
	write := tx.(*sql.Tx)
	if !taken {
		return fsxDeleteSnapshots(write, r, volumes)
	}
	input := map[string]any{}
	if tags := settings["FinalBackupTags"]; tags != nil {
		input["Tags"] = tags
	}
	backup, err := q.childRow(nil, "backup", "CreateBackupRequest", input)
	if err != nil {
		return err
	}
	if err := fsxFillBackup(q, write, r, &backup, "BadRequest"); err != nil {
		return err
	}
	return errors.Join(insertNewResource(write, q.b.spec.resource("backup"), &backup, nil), fsxDeleteSnapshots(write, r, volumes))
}

// fsxDeleteSnapshots deletes the snapshots of a file system that is about to go
// with its volumes.
func fsxDeleteSnapshots(tx *sql.Tx, system row, volumes []row) error {
	var ids []string
	for _, volume := range volumes {
		ids = append(ids, volume.ID)
	}
	_, snapshots, err := fsxDependents(tx, system.Region, ids...)
	return errors.Join(err, fsxDeleteRows(tx, snapshots))
}

// fsxDeletedFileSystem names the final backup, the newest one of the
// transaction, in the answer to the deletion.
func fsxDeletedFileSystem(q *request, tx *sql.Tx, r *row) error {
	member, _, taken := fsxFinalBackup(q, *r)
	if !taken {
		return nil
	}
	backups, err := list(tx, r.Service, r.Region, "backup", "")
	if err != nil || len(backups) == 0 {
		return err // Without a backup the row was stale, and its deletion fails.
	}
	final := backups[len(backups)-1]
	answer := map[string]any{"FinalBackupId": final.ID}
	if len(final.Tags) > 0 {
		answer["FinalBackupTags"] = q.renderTags("Tags", final.Tags)
	}
	r.Document[strings.TrimSuffix(member, "Configuration")+"Response"] = answer
	return nil
}
