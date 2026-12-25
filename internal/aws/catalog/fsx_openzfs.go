package catalog

import (
	"database/sql"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Amazon FSx for OpenZFS file systems with their volumes. fsx_files.go serves
// the files of the volumes over NFS.

const (
	fsxRootName   = "fsx" // of the root volume; all others are below it
	fsxMaxDepth   = 32
	fsxMaxPath    = nfsPathBytes // of 2,048 characters in AWS: a client mounts no longer one
	fsxMaxStorage = 524288
)

// fsxVolumeFilters are the filters that DescribeVolumes documents.
var fsxVolumeFilters = fsxFilters{"file-system-id": "FileSystemId", "storage-virtual-machine-id": "OntapConfiguration.StorageVirtualMachineId"}

// fsxVolumeName is a name that a VolumePath can hold.
var fsxVolumeName = regexp.MustCompile(`^[A-Za-z0-9_.:-]*[A-Za-z0-9_:-][A-Za-z0-9_.:-]*$`)

// fsxGeneration holds the documented bounds of a Single-AZ generation: the
// throughput capacities and the most SSD IOPS of a file system.
type fsxGeneration struct {
	throughput []float64
	iops       float64
}

var (
	fsxFirst       = fsxGeneration{[]float64{64, 128, 256, 512, 1024, 2048, 3072, 4096}, 160000}
	fsxSecond      = fsxGeneration{[]float64{160, 320, 640, 1280, 2560, 3840, 5120, 7680, 10240}, 400000}
	fsxDeployments = map[any]fsxGeneration{"SINGLE_AZ_1": fsxFirst, "SINGLE_AZ_HA_1": fsxFirst, "SINGLE_AZ_2": fsxSecond, "SINGLE_AZ_HA_2": fsxSecond}
)

// serves refuses a throughput capacity that the generation does not document.
func (g fsxGeneration) serves(throughput float64) error {
	if !slices.Contains(g.throughput, throughput) {
		return Failure("BadRequest", fmt.Sprintf("ThroughputCapacity of this deployment type must be one of %v.", g.throughput))
	}
	return nil
}

// disk checks the SSD IOPS asked for a storage capacity and returns them with
// the number that AUTOMATIC provisions.
func (g fsxGeneration) disk(asked map[string]any, capacity float64) (map[string]any, error) {
	iops, provisioned := Number(asked["Iops"])
	switch {
	case (asked["Mode"] == "USER_PROVISIONED") != provisioned:
		return nil, Failure("BadRequest", "DiskIopsConfiguration needs Iops with Mode USER_PROVISIONED, and only then.")
	case !provisioned:
		return map[string]any{"Mode": "AUTOMATIC", "Iops": int64(min(3*capacity, g.iops))}, nil
	case iops < 3*capacity || iops > min(1000*capacity, g.iops):
		return nil, Failure("BadRequest", fmt.Sprintf("Iops must be from 3 to 1000 per GiB of StorageCapacity, and at most %.0f.", g.iops))
	}
	return asked, nil
}

// fsxDefaults sets the members that a request leaves out.
func fsxDefaults(settings, defaults map[string]any) {
	for member, value := range defaults {
		if _, sent := settings[member]; !sent {
			settings[member] = value
		}
	}
}

// fsxOpenZFS applies the values the CreateFileSystem reference documents for a
// Single-AZ SSD file system of FSx for OpenZFS.
func fsxOpenZFS(input map[string]any) error {
	zfs, ok := input["OpenZFSConfiguration"].(map[string]any)
	if !ok {
		return Failure("MissingFileSystemConfiguration", "OpenZFSConfiguration is required for an OPENZFS file system.")
	}
	if err := refuseMembers(input, "BadRequest", "applies to FSx for Lustre only.", "FileSystemTypeVersion"); err != nil {
		return err
	}
	if err := refuseMembers(zfs, "BadRequest", "only Single-AZ file systems with SSD storage are supported.",
		"PreferredSubnetId", "EndpointIpAddressRange", "EndpointIpv6AddressRange", "RouteTableIds", "ReadCacheConfiguration"); err != nil {
		return err
	}
	generation, single := fsxDeployments[zfs["DeploymentType"]]
	storage, typed := input["StorageType"]
	capacity, _ := Number(input["StorageCapacity"])
	throughput, _ := Number(zfs["ThroughputCapacity"])
	disk, _ := zfs["DiskIopsConfiguration"].(map[string]any)
	switch {
	case !single:
		return Failure("BadRequest", "MULTI_AZ_1 is not supported: it needs endpoint addresses and routes in a VPC, which the simulator does not create.")
	case typed && storage != "SSD":
		return Failure("BadRequest", "StorageType must be SSD for a Single-AZ OpenZFS file system.")
	case capacity < 64 || capacity > fsxMaxStorage:
		return Failure("BadRequest", "StorageCapacity must be from 64 to 524288 GiB.")
	}
	if err := generation.serves(throughput); err != nil {
		return err
	}
	disk, err := generation.disk(disk, capacity)
	if err != nil {
		return err
	}
	zfs["DiskIopsConfiguration"] = disk
	fsxDefaults(input, map[string]any{"NetworkType": "IPV4"})
	fsxDefaults(zfs, map[string]any{"AutomaticBackupRetentionDays": int64(30), "CopyTagsToBackups": false, "CopyTagsToVolumes": false,
		"RootVolumeConfiguration": map[string]any{}})
	if err := fsxVolumeSettings(zfs["RootVolumeConfiguration"].(map[string]any), true); err != nil {
		return err
	}
	return fsxNetwork(input)
}

// fsxVolumeSettings checks the settings of an OpenZFS volume and gives a new
// volume the documented defaults.
func fsxVolumeSettings(zfs map[string]any, created bool) error {
	if size, sent := Number(zfs["RecordSizeKiB"]); sent && !slices.Contains([]float64{4, 8, 16, 32, 64, 128, 256, 512, 1024}, size) {
		return Failure("BadRequest", "RecordSizeKiB must be 4, 8, 16, 32, 64, 128, 256, 512 or 1024.")
	}
	if _, _, err := fsxExports(zfs); err != nil {
		return err
	}
	if created {
		fsxDefaults(zfs, map[string]any{"CopyTagsToSnapshots": false, "DataCompressionType": "NONE", "ReadOnly": false, "RecordSizeKiB": int64(128),
			"NfsExports": []any{map[string]any{"ClientConfigurations": []any{map[string]any{"Clients": "*", "Options": []any{"rw", "crossmnt"}}}}}})
	}
	return nil
}

func fsxCreateVolume(input map[string]any) error {
	if input["VolumeType"] != "OPENZFS" {
		return Failure("UnsupportedOperation", "ONTAP volumes are not supported: they belong to a storage virtual machine, which the simulator does not provide.")
	}
	zfs, ok := input["OpenZFSConfiguration"].(map[string]any)
	if !ok {
		return Failure("MissingVolumeConfiguration", "OpenZFSConfiguration is required for an OPENZFS volume.")
	}
	if err := fsxVolumeInput(input); err != nil {
		return err
	}
	if err := fsxReservationFits(zfs); err != nil {
		return err
	}
	return fsxVolumeSettings(zfs, true)
}

// fsxReservationFits compares the two sizes of one volume; zero and -1 unset one.
func fsxReservationFits(zfs map[string]any) error {
	reservation, _ := Number(zfs["StorageCapacityReservationGiB"])
	if quota, _ := Number(zfs["StorageCapacityQuotaGiB"]); quota > 0 && reservation > quota {
		return Failure("BadRequest", "StorageCapacityReservationGiB cannot be larger than StorageCapacityQuotaGiB of the same volume.")
	}
	return nil
}

func fsxUpdateVolume(input map[string]any) error {
	zfs, configured := input["OpenZFSConfiguration"].(map[string]any)
	if _, renamed := input["Name"]; !configured && !renamed {
		return Failure("MissingVolumeConfiguration", "Name or OpenZFSConfiguration is required.")
	}
	if err := fsxVolumeInput(input); err != nil {
		return err
	}
	return fsxVolumeSettings(zfs, false)
}

func fsxVolumeInput(input map[string]any) error {
	if name, sent := input["Name"].(string); sent && (!fsxVolumeName.MatchString(name) || name == fsxControlName) {
		return Failure("BadRequest", "Name must fit in a volume path: letters, digits, underscores, periods, colons and hyphens. .zfs is the directory of the snapshots.")
	}
	return refuseMembers(input, "BadRequest", "applies to ONTAP volumes only.", "OntapConfiguration")
}

// fsxMergeVolume keeps the settings that an update does not mention. Sizes that
// an earlier version stored are compared only when the update changes one.
func fsxMergeVolume(previous, document map[string]any) error {
	stored := previous["OpenZFSConfiguration"].(map[string]any)
	settings := maps.Clone(stored)
	maps.Copy(settings, document["OpenZFSConfiguration"].(map[string]any))
	document["OpenZFSConfiguration"] = settings
	for _, member := range []string{"StorageCapacityQuotaGiB", "StorageCapacityReservationGiB"} {
		before, _ := Number(stored[member])
		if size, _ := Number(settings[member]); size != before {
			return fsxReservationFits(settings)
		}
	}
	return nil
}

// fsxCopyTags gives a resource created without tags those of its file system,
// if the member of the file system's configuration asks for it.
func fsxCopyTags(r *row, system row, member string) {
	for _, configuration := range []string{"LustreConfiguration", "OpenZFSConfiguration"} {
		if len(r.Tags) == 0 && lookupPath(system.Document, configuration+"."+member) == true {
			r.Tags = maps.Clone(system.Tags)
		}
	}
}

func fsxNewFileSystem(q *request, tx *sql.Tx, r *row) error {
	_, err := fsxRootVolume(q, tx, r, "", "")
	return err
}

// fsxRootVolume creates the root volume of a new OpenZFS file system with it,
// with the files that a backup has of a volume, if any.
func fsxRootVolume(q *request, tx *sql.Tx, r *row, backup, volume string) (root row, err error) {
	zfs, ok := r.Document["OpenZFSConfiguration"].(map[string]any)
	if !ok {
		return root, nil
	}
	settings := zfs["RootVolumeConfiguration"].(map[string]any)
	settings["VolumePath"] = fsxRootPath()
	root, err = q.childRow(r, "volume", "CreateVolumeRequest", map[string]any{"Name": fsxRootName, "VolumeType": "OPENZFS", "OpenZFSConfiguration": settings})
	if err != nil {
		return root, err
	}
	fsxCopyTags(&root, *r, "CopyTagsToVolumes")
	delete(zfs, "RootVolumeConfiguration")
	zfs["RootVolumeId"] = root.ID
	if err := fsxCopyFiles(q, tx, backup, volume, root.ID, ""); err != nil {
		return root, err
	}
	return root, insertNewResource(tx, q.b.spec.resource("volume"), &root, nil)
}

func fsxNewVolume(q *request, tx *sql.Tx, r *row) error {
	system, err := findBy(tx, r.Service, r.Region, "fileSystem", "", r.Parent, "id")
	if err != nil {
		return err
	}
	fsxCopyTags(r, system, "CopyTagsToVolumes")
	if err := fsxPlaceVolume(q, tx, r); err != nil {
		return err
	}
	origin, err := fsxOrigin(tx, r)
	if err != nil {
		return err
	}
	return fsxCopyFiles(q, tx, origin, "", r.ID, "")
}

// fsxPlaceVolume puts a new or changed volume below its parent volume. It
// refuses a name that a volume beside it has and sizes that do not fit in the
// file system with those of the other volumes, and derives the path, also of the
// volumes below a renamed one.
func fsxPlaceVolume(_ *request, tx *sql.Tx, r *row) error {
	zfs := r.Document["OpenZFSConfiguration"].(map[string]any)
	name, _ := r.Document["Name"].(string)
	for _, member := range []string{"StorageCapacityQuotaGiB", "StorageCapacityReservationGiB"} {
		// Zero and the documented -1 unset a size.
		if size, _ := Number(zfs[member]); size <= 0 {
			delete(zfs, member)
		}
	}
	above := zfs["ParentVolumeId"]
	if above == nil {
		if name != fsxRootName || zfs["StorageCapacityQuotaGiB"] != nil || zfs["StorageCapacityReservationGiB"] != nil {
			return Failure("BadRequest", "The root volume keeps its name and has no quota or reservation: it has no parent volume.")
		}
		return nil
	}
	system, err := findBy(tx, r.Service, r.Region, "fileSystem", "", r.Parent, "id")
	if err != nil {
		return err
	}
	volumes, err := list(tx, r.Service, r.Region, r.Kind, r.Parent)
	if err != nil {
		return err
	}
	var parent *row
	below := map[any][]row{above: {*r}}
	for _, volume := range volumes {
		if volume.ID == r.ID {
			continue
		}
		if volume.ID == above {
			parent = &volume
		}
		over := lookupPath(volume.Document, "OpenZFSConfiguration.ParentVolumeId")
		if over == above && volume.Document["Name"] == name {
			return Failure("BadRequest", "The parent volume already has a volume with this name.")
		}
		below[over] = append(below[over], volume)
	}
	if parent == nil {
		return &fault{kind: "missing", code: "VolumeNotFound", message: fmt.Sprintf("The volume %v does not exist.", above)}
	}
	before, path := zfs["VolumePath"], fsxPath(*parent)+"/"+name
	// A volume that has its name already can hide a file that the parent volume
	// got back from a snapshot.
	taken := before != path
	if err := tx.QueryRow("SELECT ? AND EXISTS(SELECT 1 FROM aws_fsx_files f JOIN aws_fsx_trees t ON t.id=f.tree WHERE t.owner=? AND t.volume='' AND f.parent=? AND f.name=?)", taken, above, fsxRootFile, []byte(name)).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return Failure("BadRequest", "The parent volume has a file or directory with this name.")
	}
	// Only the root volume has no parent volume.
	if _, err := fsxTaken(below[nil], below, system.Document["StorageCapacity"]); err != nil {
		return err
	}
	longest := len(path)
	zfs["VolumePath"] = path
	for _, volume := range volumes {
		rest, moved := strings.CutPrefix(fsxPath(volume), fmt.Sprint(before, "/"))
		if before == nil || before == path || !moved {
			continue
		}
		volume.Document["OpenZFSConfiguration"].(map[string]any)["VolumePath"] = path + "/" + rest
		longest = max(longest, len(path+"/"+rest))
		if err := updateRow(tx, volume); err != nil {
			return err
		}
	}
	if before != path && (strings.Count(path, "/")-1 > fsxMaxDepth || longest > fsxMaxPath) {
		return Failure("BadRequest", fmt.Sprintf("Volumes can be nested %d levels below the root volume, with paths of at most %d bytes.", fsxMaxDepth, fsxMaxPath))
	}
	return nil
}

// fsxTaken returns the storage that volumes take together from what is above
// them, a volume with the given quota or the file system. A volume takes its
// reservation or, if that is more, what the volumes below it take: a
// reservation of OpenZFS includes the descendants. So every quota on the way up
// and the file system hold all reservations below them.
func fsxTaken(volumes []row, below map[any][]row, quota any) (float64, error) {
	limit, limited := Number(quota)
	taken := 0.0
	for _, volume := range volumes {
		own := lookupPath(volume.Document, "OpenZFSConfiguration.StorageCapacityQuotaGiB")
		if size, _ := Number(own); limited && size > limit {
			return 0, Failure("BadRequest", "StorageCapacityQuotaGiB cannot be larger than the quota of the parent volume.")
		}
		under, err := fsxTaken(below[volume.ID], below, own)
		if err != nil {
			return 0, err
		}
		reservation, _ := Number(lookupPath(volume.Document, "OpenZFSConfiguration.StorageCapacityReservationGiB"))
		taken += max(reservation, under)
	}
	if limited && taken > limit {
		return 0, Failure("BadRequest", "StorageCapacityReservationGiB exceeds the storage that the file system or a quota above the volume has left to reserve.")
	}
	return taken, nil
}

func fsxPath(volume row) string {
	path, _ := lookupPath(volume.Document, "OpenZFSConfiguration.VolumePath").(string)
	return path
}

// fsxDeletesBelow reports whether a request has the only documented option of
// both deletions, DELETE_CHILD_VOLUMES_AND_SNAPSHOTS.
func fsxDeletesBelow(input map[string]any) bool {
	return len(refValues(input, "OpenZFSConfiguration.Options[]")) > 0
}

// fsxDeleteVolume deletes what depends on a volume with it, on request.
func fsxDeleteVolume(q *request, tx *sql.Tx, r *row) error {
	if fsxParent(*r) == nil {
		return Failure("BadRequest", "The root volume is deleted with its file system only.")
	}
	volumes, snapshots, err := fsxDependents(tx, r.Region, r.ID)
	if err != nil {
		return err
	}
	if len(volumes)+len(snapshots) > 0 && !fsxDeletesBelow(q.input) {
		return Failure("BadRequest", "The volume has child volumes, snapshots or clones; delete them with the option DELETE_CHILD_VOLUMES_AND_SNAPSHOTS.")
	}
	return fsxDeleteRows(tx, volumes, snapshots)
}
