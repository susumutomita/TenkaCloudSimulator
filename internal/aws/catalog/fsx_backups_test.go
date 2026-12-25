package catalog

import (
	"maps"
	"strings"
	"testing"
)

func TestFSxUpdatesFileSystemsAndRestoresBackups(t *testing.T) {
	h := newHarness(t, fsx)
	call := func(op string, input map[string]any) map[string]any {
		t.Helper()
		answer := h.json1("fsx", op, input)
		expect(t, answer, 200, "")
		return answer.body
	}
	refused := func(op string, input map[string]any, status int, code string) {
		t.Helper()
		expect(t, h.json1("fsx", op, input), status, code)
	}
	subnet, tags := []any{"subnet-0a1b2c3d"}, []any{map[string]any{"Key": "team", "Value": "a"}}
	created := call("CreateFileSystem", map[string]any{"FileSystemType": "OPENZFS", "StorageCapacity": 100, "SubnetIds": subnet, "Tags": tags,
		"OpenZFSConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 64, "CopyTagsToVolumes": true}})["FileSystem"].(map[string]any)
	id, root := created["FileSystemId"], lookupPath(created, "OpenZFSConfiguration.RootVolumeId")
	parent := root
	for _, name := range []string{"outer", "inner"} {
		parent = lookupPath(call("CreateVolume", map[string]any{"Name": name, "VolumeType": "OPENZFS", "OpenZFSConfiguration": map[string]any{"ParentVolumeId": parent, "StorageCapacityQuotaGiB": 40}}), "Volume.VolumeId")
	}

	// Settings change at once. Hardware waits as an administrative action, and
	// the file system keeps its values.
	update := func(zfs map[string]any, other ...any) map[string]any {
		input := map[string]any{"FileSystemId": id}
		if zfs != nil {
			input["OpenZFSConfiguration"] = zfs
		}
		for i := 0; i < len(other); i += 2 {
			input[other[i].(string)] = other[i+1]
		}
		return input
	}
	provisioned := func(iops int) map[string]any {
		return map[string]any{"DiskIopsConfiguration": map[string]any{"Mode": "USER_PROVISIONED", "Iops": iops}}
	}
	h.policy.deny["fsx:UpdateFileSystem "+str(created["ResourceARN"])] = true
	refused("UpdateFileSystem", update(map[string]any{"CopyTagsToBackups": true}), 403, "AccessDeniedException")
	clear(h.policy.deny)
	refused("UpdateFileSystem", update(map[string]any{}), 400, "MissingFileSystemConfiguration")
	refused("UpdateFileSystem", update(nil, "LustreConfiguration", map[string]any{"AutomaticBackupRetentionDays": 1}), 400, "UnsupportedOperation")
	for _, input := range []map[string]any{update(nil, "StorageCapacity", 109), update(nil, "StorageCapacity", 524289), update(map[string]any{"ThroughputCapacity": 160}),
		update(map[string]any{"DiskIopsConfiguration": map[string]any{}}), update(provisioned(300), "StorageCapacity", 110), update(map[string]any{"AddRouteTableIds": []any{"rtb-0a1b2c3d"}})} {
		refused("UpdateFileSystem", input, 400, "BadRequest")
	}
	// A client may send back the values it read, also while an update waits.
	present := update(map[string]any{"CopyTagsToBackups": true, "AutomaticBackupRetentionDays": 0, "ThroughputCapacity": 64, "DiskIopsConfiguration": map[string]any{"Mode": "AUTOMATIC", "Iops": 300}}, "StorageCapacity", 100, "NetworkType", "IPV4")
	changed := call("UpdateFileSystem", present)["FileSystem"].(map[string]any)
	if settings := changed["OpenZFSConfiguration"].(map[string]any); settings["CopyTagsToBackups"] != true || num(settings["AutomaticBackupRetentionDays"]) != "0" || changed["AdministrativeActions"] != nil {
		t.Fatalf("changed settings %v", changed)
	}
	// Creation tokens of EFS file systems outlive the purge of old tokens.
	inject(t, h.db, "INSERT INTO aws_catalog_idempotency VALUES('efs','us-east-1','CreateFileSystem','old','f','a',0)")
	grow := update(provisioned(400), "StorageCapacity", 110, "ClientRequestToken", "token-1")
	for range 2 { // The second request is a replay.
		changed = call("UpdateFileSystem", grow)["FileSystem"].(map[string]any)
	}
	if kept := 0; h.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency WHERE service='efs'").Scan(&kept) != nil || kept != 1 {
		t.Fatalf("%d EFS creation tokens", kept)
	}
	actions := changed["AdministrativeActions"].([]any)
	action := actions[0].(map[string]any)
	if len(actions) != 1 || action["Status"] != "PENDING" || num(lookupPath(action, "TargetFileSystemValues.StorageCapacity")) != "110" || num(lookupPath(action, "TargetFileSystemValues.OpenZFSConfiguration.DiskIopsConfiguration.Iops")) != "400" ||
		num(changed["StorageCapacity"]) != "100" || num(lookupPath(changed, "OpenZFSConfiguration.DiskIopsConfiguration.Iops")) != "300" || changed["Lifecycle"] != "CREATING" {
		t.Fatalf("waiting update %v", changed)
	}
	refused("UpdateFileSystem", update(map[string]any{"ThroughputCapacity": 128}), 400, "BadRequest")
	call("UpdateFileSystem", present)
	call("UpdateFileSystem", update(nil, "NetworkType", "DUAL"))

	// The final backup needs the permissions of a backup and keeps the volumes.
	remove := map[string]any{"FileSystemId": id, "OpenZFSConfiguration": map[string]any{"Options": []any{"DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"}}}
	h.policy.deny["fsx:CreateBackup arn:aws:fsx:us-east-1:000000000000:backup/*"] = true
	refused("DeleteFileSystem", remove, 403, "AccessDeniedException")
	clear(h.policy.deny)
	answer := call("DeleteFileSystem", remove)["OpenZFSResponse"].(map[string]any)
	backup := answer["FinalBackupId"]
	if len(answer["FinalBackupTags"].([]any)) != 1 {
		t.Fatalf("final backup %v", answer)
	}

	// A restore takes over what the request leaves out, under new IDs.
	restore := func(other map[string]any) map[string]any {
		input := map[string]any{"BackupId": backup, "SubnetIds": subnet}
		maps.Copy(input, other)
		return input
	}
	for _, denied := range []string{"fsx:CreateFileSystemFromBackup arn:aws:fsx:us-east-1:000000000000:backup/" + str(backup), "fsx:TagResource"} {
		h.policy.deny[denied] = true
		refused("CreateFileSystemFromBackup", restore(map[string]any{"Tags": tags}), 403, "AccessDeniedException")
		clear(h.policy.deny)
	}
	refused("CreateFileSystemFromBackup", restore(map[string]any{"StorageCapacity": 99}), 400, "BadRequest")
	refused("CreateFileSystemFromBackup", restore(map[string]any{"BackupId": "backup-0123456789abcdef0"}), 400, "BackupNotFound")
	restored := call("CreateFileSystemFromBackup", restore(map[string]any{"StorageCapacity": 200, "Tags": tags}))["FileSystem"].(map[string]any)
	if zfs := restored["OpenZFSConfiguration"].(map[string]any); restored["FileSystemId"] == id || zfs["RootVolumeId"] == root || num(zfs["ThroughputCapacity"]) != "64" ||
		num(lookupPath(zfs, "DiskIopsConfiguration.Iops")) != "600" || restored["NetworkType"] != "IPV4" || restored["AdministrativeActions"] != nil {
		t.Fatalf("restored %v", restored)
	}
	paths, volumes := []string{}, call("DescribeVolumes", map[string]any{})["Volumes"].([]any)
	for _, volume := range volumes {
		paths = append(paths, str(lookupPath(volume.(map[string]any), "OpenZFSConfiguration.VolumePath")))
	}
	last := volumes[len(volumes)-1].(map[string]any)
	if strings.ReplaceAll(strings.Join(paths, " "), paths[0], "/fsx") != "/fsx /fsx/outer /fsx/outer/inner" || last["VolumeId"] == parent || last["FileSystemId"] != restored["FileSystemId"] || len(last["Tags"].([]any)) != 1 ||
		lookupPath(last, "OpenZFSConfiguration.ParentVolumeId") != volumes[1].(map[string]any)["VolumeId"] {
		t.Fatalf("restored volumes %v", volumes)
	}

	// Lustre keeps the hardware of its backup.
	lustre := call("CreateFileSystem", map[string]any{"FileSystemType": "LUSTRE", "StorageCapacity": 1200, "SubnetIds": subnet,
		"LustreConfiguration": map[string]any{"DeploymentType": "PERSISTENT_2", "PerUnitStorageThroughput": 125}})["FileSystem"].(map[string]any)
	backup = lookupPath(call("DeleteFileSystem", map[string]any{"FileSystemId": lustre["FileSystemId"], "LustreConfiguration": map[string]any{"SkipFinalBackup": false}}), "LustreResponse.FinalBackupId")
	refused("CreateFileSystemFromBackup", restore(map[string]any{"StorageCapacity": 2400}), 400, "BadRequest")
	restored = call("CreateFileSystemFromBackup", restore(map[string]any{"FileSystemTypeVersion": "2.15"}))["FileSystem"].(map[string]any)
	if num(lookupPath(restored, "LustreConfiguration.PerUnitStorageThroughput")) != "125" || num(restored["StorageCapacity"]) != "1200" || restored["Lifecycle"] != "CREATING" {
		t.Fatalf("restored Lustre file system %v", restored)
	}
}
