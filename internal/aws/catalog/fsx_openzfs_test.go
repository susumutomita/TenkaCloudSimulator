package catalog

import (
	"maps"
	"strings"
	"testing"
)

func TestFSxRecordsOpenZFSVolumesAndBackups(t *testing.T) {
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
	system := func(zfs map[string]any) map[string]any {
		configuration := map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 64, "CopyTagsToVolumes": true, "CopyTagsToBackups": true}
		maps.Copy(configuration, zfs)
		return map[string]any{"FileSystemType": "OPENZFS", "StorageCapacity": 64, "SubnetIds": []any{"subnet-0a1b2c3d"}, "OpenZFSConfiguration": configuration,
			"Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}
	}
	volume := func(name, parent string, zfs map[string]any) map[string]any {
		configuration := map[string]any{"ParentVolumeId": parent}
		maps.Copy(configuration, zfs)
		return map[string]any{"Name": name, "VolumeType": "OPENZFS", "OpenZFSConfiguration": configuration}
	}
	for _, kind := range []string{"WINDOWS", "ONTAP"} {
		refused("CreateFileSystem", map[string]any{"FileSystemType": kind, "SubnetIds": []any{"subnet-0a1b2c3d"}}, 400, "BadRequest")
	}
	refused("CreateFileSystem", system(map[string]any{"DeploymentType": "MULTI_AZ_1", "ThroughputCapacity": 160}), 400, "BadRequest")
	refused("CreateFileSystem", system(map[string]any{"ThroughputCapacity": 160}), 400, "BadRequest")

	// A file system and its root volume are created together, with the
	// permissions that file systems needed before volumes were served.
	h.policy.deny["fsx:TagResource"], h.policy.deny["fsx:DescribeFileSystems *"] = true, true
	created := call("CreateFileSystem", system(nil))["FileSystem"].(map[string]any)
	id := str(created["FileSystemId"])
	call("DescribeFileSystems", map[string]any{})
	root := str(created["OpenZFSConfiguration"].(map[string]any)["RootVolumeId"])
	named := call("DescribeVolumes", map[string]any{"VolumeIds": []any{root}})["Volumes"].([]any)[0].(map[string]any)
	path := str(lookupPath(named, "OpenZFSConfiguration.VolumePath"))
	if settings := named["OpenZFSConfiguration"].(map[string]any); created["Lifecycle"] != "CREATING" || named["Name"] != "fsx" || named["Lifecycle"] != "PENDING" ||
		!strings.HasPrefix(path, "/fsx-") || num(settings["RecordSizeKiB"]) != "128" || len(named["Tags"].([]any)) != 1 {
		t.Fatalf("root volume %v of %v", named, created)
	}

	// Volumes stay below their parent volume, also after it is renamed.
	tagged := volume("tagged", root, nil)
	tagged["Tags"] = []any{map[string]any{"Key": "team", "Value": "b"}}
	refused("CreateVolume", tagged, 403, "AccessDeniedException")
	clear(h.policy.deny)
	outer := call("CreateVolume", volume("outer", root, map[string]any{"StorageCapacityQuotaGiB": 40, "StorageCapacityReservationGiB": 30}))["Volume"].(map[string]any)
	inner := call("CreateVolume", volume("inner", str(outer["VolumeId"]), map[string]any{"StorageCapacityReservationGiB": 30, "DataCompressionType": "LZ4"}))["Volume"].(map[string]any)
	if outer["ResourceARN"] != "arn:aws:fsx:us-east-1:000000000000:volume/"+id+"/"+str(outer["VolumeId"]) || outer["FileSystemId"] != id {
		t.Fatalf("volume %v", outer)
	}
	refused("CreateVolume", volume("outer", root, nil), 400, "BadRequest")
	refused("CreateVolume", volume("large", root, map[string]any{"StorageCapacityReservationGiB": 35}), 400, "BadRequest")
	refused("CreateVolume", volume("own", root, map[string]any{"StorageCapacityQuotaGiB": 10, "StorageCapacityReservationGiB": 11}), 400, "BadRequest")
	refused("CreateVolume", volume("deep", str(inner["VolumeId"]), map[string]any{"StorageCapacityReservationGiB": 41}), 400, "BadRequest")
	refused("CreateVolume", volume("lost", "fsvol-0123456789abcdef0", nil), 400, "VolumeNotFound")
	refused("CreateVolume", map[string]any{"Name": "v", "VolumeType": "ONTAP", "OntapConfiguration": map[string]any{"StorageVirtualMachineId": "svm-0123456789abcdef0"}}, 400, "UnsupportedOperation")
	resize := func(quota int) map[string]any {
		return map[string]any{"VolumeId": outer["VolumeId"], "Name": "renamed", "OpenZFSConfiguration": map[string]any{"StorageCapacityQuotaGiB": quota}}
	}
	refused("UpdateVolume", resize(20), 400, "BadRequest")
	updated := call("UpdateVolume", resize(-1))["Volume"].(map[string]any)["OpenZFSConfiguration"].(map[string]any)
	if _, limited := updated["StorageCapacityQuotaGiB"]; limited || num(updated["StorageCapacityReservationGiB"]) != "30" {
		t.Fatalf("updated volume %v", updated)
	}
	listed := call("DescribeVolumes", map[string]any{"Filters": []any{map[string]any{"Name": "file-system-id", "Values": []any{id}}}})["Volumes"].([]any)
	if last := listed[2].(map[string]any); len(listed) != 3 || last["VolumeId"] != inner["VolumeId"] || last["OpenZFSConfiguration"].(map[string]any)["VolumePath"] != path+"/renamed/inner" {
		t.Fatalf("volumes %v", listed)
	}
	// Pages of named volumes lose none, whatever the order of the names.
	pages, request := 0, map[string]any{"VolumeIds": []any{inner["VolumeId"], root}, "MaxResults": 1}
	for next := any(""); next != nil; pages++ {
		page := call("DescribeVolumes", request)
		if len(page["Volumes"].([]any)) != 1 {
			t.Fatalf("page %d of named volumes %v", pages, page)
		}
		next = page["NextToken"]
		request["NextToken"] = next
	}
	if pages != 2 {
		t.Fatalf("%d pages of named volumes", pages)
	}

	// A backup of the settings outlives the file system, also for a replay.
	request = map[string]any{"FileSystemId": id, "ClientRequestToken": "token-1"}
	for _, denied := range []string{"arn:aws:fsx:us-east-1:000000000000:backup/*", str(created["ResourceARN"])} {
		h.policy.deny["fsx:CreateBackup "+denied] = true
		refused("CreateBackup", request, 403, "AccessDeniedException")
		clear(h.policy.deny)
	}
	backup := call("CreateBackup", request)["Backup"].(map[string]any)
	if backup["Lifecycle"] != "AVAILABLE" || num(backup["SizeInBytes"]) != "0" || backup["Type"] != "USER_INITIATED" || len(backup["Tags"].([]any)) != 1 || backup[fsxBackupVolumes] != nil {
		t.Fatalf("backup %v", backup)
	}
	refused("CreateBackup", map[string]any{"FileSystemId": "fs-0123456789abcdef0"}, 400, "FileSystemNotFound")
	refused("CreateBackup", map[string]any{"VolumeId": root}, 400, "UnsupportedOperation")
	scratch := call("CreateFileSystem", map[string]any{"FileSystemType": "LUSTRE", "StorageCapacity": 1200, "SubnetIds": []any{"subnet-0a1b2c3d"}})["FileSystem"].(map[string]any)
	refused("CreateBackup", map[string]any{"FileSystemId": scratch["FileSystemId"]}, 400, "UnsupportedOperation")

	change := func(token string, settings map[string]any) map[string]any {
		return map[string]any{"FileSystemId": scratch["FileSystemId"], "ClientRequestToken": token, "LustreConfiguration": settings}
	}
	refused("UpdateFileSystem", change("first", map[string]any{"AutomaticBackupRetentionDays": 1, "WeeklyMaintenanceStartTime": "1:02:03"}), 400, "BadRequest")
	first := change("first", map[string]any{"WeeklyMaintenanceStartTime": "2:12:00"})
	call("UpdateFileSystem", first)
	call("UpdateFileSystem", change("second", map[string]any{"WeeklyMaintenanceStartTime": "3:13:10"}))
	if got := lookupPath(call("UpdateFileSystem", first), "FileSystem.LustreConfiguration.WeeklyMaintenanceStartTime"); got != "3:13:10" {
		t.Fatalf("Lustre maintenance time after token replay: %v", got)
	}

	// Deletions name what they take with them.
	below := map[string]any{"SkipFinalBackup": true}
	refused("DeleteVolume", map[string]any{"VolumeId": root}, 400, "BadRequest")
	refused("DeleteVolume", map[string]any{"VolumeId": outer["VolumeId"]}, 400, "BadRequest")
	refused("DeleteFileSystem", map[string]any{"FileSystemId": id}, 400, "BadRequest")
	refused("DeleteFileSystem", map[string]any{"FileSystemId": id, "OpenZFSConfiguration": below}, 400, "BadRequest")
	call("DeleteVolume", map[string]any{"VolumeId": outer["VolumeId"], "OpenZFSConfiguration": map[string]any{"Options": []any{"DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"}}})
	h.policy.deny["fsx:DeleteVolume"] = true
	call("DeleteFileSystem", map[string]any{"FileSystemId": id, "OpenZFSConfiguration": below})
	if left := call("DescribeVolumes", map[string]any{})["Volumes"].([]any); len(left) != 0 {
		t.Fatalf("volumes outlived their file system: %v", left)
	}
	if replay := call("CreateBackup", request)["Backup"].(map[string]any); replay["BackupId"] != backup["BackupId"] || replay["FileSystem"].(map[string]any)["FileSystemId"] != id {
		t.Fatalf("replayed backup %v", replay)
	}
	if gone := call("DeleteBackup", map[string]any{"BackupId": backup["BackupId"]}); gone["Lifecycle"] != "DELETED" {
		t.Fatalf("deleted backup %v", gone)
	}
	refused("DescribeBackups", map[string]any{"BackupIds": []any{backup["BackupId"]}}, 400, "BackupNotFound")

	// SSD IOPS stop at the maximum of the deployment type and at 1000 per GiB.
	for _, c := range [][3]int{{524288, 0, 160000}, {64, 64001, 0}, {64, 160000, 0}, {64, 64000, 64000}} {
		input := system(nil)
		input["StorageCapacity"] = c[0]
		if c[1] > 0 {
			input["OpenZFSConfiguration"].(map[string]any)["DiskIopsConfiguration"] = map[string]any{"Mode": "USER_PROVISIONED", "Iops": c[1]}
		}
		answer := h.json1("fsx", "CreateFileSystem", input)
		if iops := lookupPath(answer.body, "FileSystem.OpenZFSConfiguration.DiskIopsConfiguration.Iops"); (answer.status == 200) != (c[2] > 0) || c[2] > 0 && num(iops) != num(c[2]) {
			t.Fatalf("SSD IOPS %v: %v", c, answer.body)
		}
		root = str(lookupPath(answer.body, "FileSystem.OpenZFSConfiguration.RootVolumeId"))
	}

	// Reservations in different branches share the 64 GiB of the last one.
	reserved := map[string]any{"StorageCapacityReservationGiB": 64}
	a := lookupPath(call("CreateVolume", volume("a", root, nil)), "Volume.VolumeId")
	b := lookupPath(call("CreateVolume", volume("b", root, reserved)), "Volume.VolumeId")
	refused("CreateVolume", volume("a1", str(a), reserved), 400, "BadRequest")
	call("UpdateVolume", map[string]any{"VolumeId": b, "OpenZFSConfiguration": map[string]any{"StorageCapacityReservationGiB": -1}})
	call("CreateVolume", volume("a1", str(a), reserved))
	refused("UpdateVolume", map[string]any{"VolumeId": b, "OpenZFSConfiguration": map[string]any{"StorageCapacityReservationGiB": 1}}, 400, "BadRequest")
}
