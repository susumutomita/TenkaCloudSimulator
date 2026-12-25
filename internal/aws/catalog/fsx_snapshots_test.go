package catalog

import "testing"

func TestFSxSnapshotsOfOpenZFSVolumes(t *testing.T) {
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
	system := func() (string, string) {
		made := call("CreateFileSystem", map[string]any{"FileSystemType": "OPENZFS", "StorageCapacity": 64, "SubnetIds": []any{"subnet-0a1b2c3d"},
			"OpenZFSConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 64}})["FileSystem"].(map[string]any)
		return str(made["FileSystemId"]), str(lookupPath(made, "OpenZFSConfiguration.RootVolumeId"))
	}
	volume := func(name, parent string, settings map[string]any) map[string]any {
		settings["ParentVolumeId"] = parent
		return map[string]any{"Name": name, "VolumeType": "OPENZFS", "OpenZFSConfiguration": settings}
	}
	from := func(snapshot any, strategy string) map[string]any {
		return map[string]any{"OriginSnapshot": map[string]any{"SnapshotARN": snapshot, "CopyStrategy": strategy}}
	}
	fs, root := system()
	_, elsewhere := system()
	tagged := volume("v", root, map[string]any{"CopyTagsToSnapshots": true})
	tagged["Tags"] = []any{map[string]any{"Key": "team", "Value": "a"}}
	made := call("CreateVolume", tagged)["Volume"].(map[string]any)
	id := str(made["VolumeId"])
	snap := func(name string) map[string]any {
		return call("CreateSnapshot", map[string]any{"VolumeId": id, "Name": name})["Snapshot"].(map[string]any)
	}

	h.policy.deny["fsx:CreateSnapshot "+str(made["ResourceARN"])] = true
	refused("CreateSnapshot", map[string]any{"VolumeId": id, "Name": "one"}, 403, "AccessDeniedException")
	clear(h.policy.deny)
	one := snap("one")
	if one["ResourceARN"] != "arn:aws:fsx:us-east-1:000000000000:snapshot/"+id+"/"+str(one["SnapshotId"]) || one["Lifecycle"] != "AVAILABLE" || len(one["Tags"].([]any)) != 1 || one[fsxSnapshotSystem] != nil {
		t.Fatal(one)
	}
	refused("CreateSnapshot", map[string]any{"VolumeId": id, "Name": "one"}, 400, "BadRequest")
	refused("CreateSnapshot", map[string]any{"VolumeId": "fsvol-0123456789abcdef0", "Name": "one"}, 400, "VolumeNotFound")
	two := snap("two")
	refused("UpdateSnapshot", map[string]any{"SnapshotId": two["SnapshotId"], "Name": "one"}, 400, "BadRequest")
	call("UpdateSnapshot", map[string]any{"SnapshotId": two["SnapshotId"], "Name": "second"})
	filters := []any{map[string]any{"Name": "file-system-id", "Values": []any{fs}}, map[string]any{"Name": "volume-id", "Values": []any{id}}}
	if listed := call("DescribeSnapshots", map[string]any{"Filters": filters})["Snapshots"].([]any); len(listed) != 2 || lookupPath(listed[1].(map[string]any), "Name") != "second" {
		t.Fatal(listed)
	}
	filters[1].(map[string]any)["Values"] = []any{root}
	refused("DescribeSnapshots", map[string]any{"Filters": filters, "SnapshotIds": []any{one["SnapshotId"]}}, 400, "SnapshotNotFound")

	// A clone keeps its snapshot, and a copy does not.
	h.policy.deny["fsx:CreateVolume "+str(two["ResourceARN"])] = true
	refused("CreateVolume", volume("clone", root, from(two["ResourceARN"], "CLONE")), 403, "AccessDeniedException")
	clear(h.policy.deny)
	refused("CreateVolume", volume("clone", elsewhere, from(two["ResourceARN"], "CLONE")), 400, "BadRequest")
	refused("CreateVolume", volume("clone", root, from(two["ResourceARN"], "INCREMENTAL_COPY")), 400, "BadRequest")
	refused("CreateVolume", volume("clone", root, from("arn:aws:fsx:us-east-1:000000000000:snapshot/"+id+"/fsvolsnap-0123456789abcdef0", "CLONE")), 400, "BadRequest")
	call("CreateVolume", volume("copy", elsewhere, from(two["ResourceARN"], "FULL_COPY")))
	clone := str(lookupPath(call("CreateVolume", volume("clone", root, from(two["ResourceARN"], "CLONE"))), "Volume.VolumeId"))
	refused("DeleteSnapshot", map[string]any{"SnapshotId": two["SnapshotId"]}, 400, "BadRequest")
	call("CreateVolume", volume("below", clone, map[string]any{}))

	back := map[string]any{"VolumeId": id, "SnapshotId": one["SnapshotId"], "Options": []any{"DELETE_INTERMEDIATE_SNAPSHOTS"}}
	h.policy.deny["fsx:RestoreVolumeFromSnapshot "+str(one["ResourceARN"])] = true
	refused("RestoreVolumeFromSnapshot", back, 403, "AccessDeniedException")
	clear(h.policy.deny)
	refused("RestoreVolumeFromSnapshot", back, 400, "BadRequest")
	back["Options"] = []any{"DELETE_CLONED_VOLUMES"}
	refused("RestoreVolumeFromSnapshot", back, 400, "BadRequest")
	refused("RestoreVolumeFromSnapshot", map[string]any{"VolumeId": root, "SnapshotId": one["SnapshotId"]}, 400, "BadRequest")
	back["Options"] = []any{"DELETE_CLONED_VOLUMES", "DELETE_INTERMEDIATE_SNAPSHOTS"}
	if answer := call("RestoreVolumeFromSnapshot", back); answer["VolumeId"] != id || answer["Lifecycle"] != "PENDING" {
		t.Fatal(answer)
	}
	count := func(volumes, snapshots int) {
		t.Helper()
		if v, s := len(call("DescribeVolumes", map[string]any{})["Volumes"].([]any)), len(call("DescribeSnapshots", map[string]any{})["Snapshots"].([]any)); v != volumes || s != snapshots {
			t.Fatalf("%d volumes and %d snapshots", v, s)
		}
	}
	count(4, 1)

	// Deletions take the snapshots and clones along, on request.
	call("CreateVolume", volume("clone", root, from(one["ResourceARN"], "CLONE")))
	remove := map[string]any{"VolumeId": id}
	refused("DeleteVolume", remove, 400, "BadRequest")
	remove["OpenZFSConfiguration"] = map[string]any{"Options": []any{"DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"}}
	call("DeleteVolume", remove)
	count(3, 0)
	id = root
	if gone := call("DeleteSnapshot", map[string]any{"SnapshotId": snap("last")["SnapshotId"]}); gone["Lifecycle"] != "DELETING" {
		t.Fatal(gone)
	}
	snap("root")
	call("DeleteFileSystem", map[string]any{"FileSystemId": fs})
	count(2, 0)
}
