package catalog

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

// UpdateFileSystem for OpenZFS and Lustre. Settings that only the API keeps change
// at once. New storage, SSD IOPS, throughput and network type change hardware,
// which does not exist here: they are recorded as an administrative
// action that stays PENDING ("Amazon FSx is waiting to process the
// administrative action"), and the present values stay as they are.

const fsxWaits = "The simulator has no disks or network interfaces that could change, so this update waits and is never processed. The present values stay in effect. Create or restore a file system with the new values instead."

func fsxUpdateFileSystem(input map[string]any) error {
	if err := refuseMembers(input, "UnsupportedOperation", "this update is not supported by the simulator.",
		"WindowsConfiguration", "OntapConfiguration", "FileSystemTypeVersion", "StorageType"); err != nil {
		return err
	}
	if asked, ok := input["LustreConfiguration"].(map[string]any); ok {
		if err := refuseMembers(input, "UnsupportedOperation", "cannot be updated with LustreConfiguration.", "OpenZFSConfiguration", "StorageCapacity", "NetworkType"); err != nil {
			return err
		}
		if len(asked) == 0 {
			return Failure("MissingFileSystemConfiguration", "LustreConfiguration needs at least one setting.")
		}
		for _, name := range slices.Sorted(maps.Keys(asked)) {
			switch name {
			case "WeeklyMaintenanceStartTime", "DailyAutomaticBackupStartTime", "AutomaticBackupRetentionDays", "DataCompressionType":
			default:
				return Failure("UnsupportedOperation", "Updating LustreConfiguration."+name+" is not supported.")
			}
		}
		return nil
	}
	zfs, _ := input["OpenZFSConfiguration"].(map[string]any)
	if len(zfs) == 0 && input["StorageCapacity"] == nil && input["NetworkType"] == nil {
		return Failure("MissingFileSystemConfiguration", "Specify StorageCapacity, NetworkType or settings for OpenZFS or Lustre.")
	}
	return refuseMembers(zfs, "BadRequest", "applies to Multi-AZ or Intelligent-Tiering file systems only.",
		"AddRouteTableIds", "RemoveRouteTableIds", "EndpointIpv6AddressRange", "ReadCacheConfiguration")
}

// fsxChangeFileSystem applies an update to the file system as it is stored now.
// A replay of a client token changes nothing: the first request may wait, and
// would then refuse the second.
func fsxChangeFileSystem(q *request, tx *sql.Tx, r *row) error {
	replayed, _, err := q.updateToken(tx, *r)
	if err != nil {
		return err
	}
	current, err := findARN(tx, r.Service, r.ARN)
	if errors.Is(err, sql.ErrNoRows) {
		return errNotOneRow
	}
	if err != nil {
		return err
	}
	*r = current
	if replayed {
		return nil
	}
	if asked, ok := q.input["LustreConfiguration"].(map[string]any); ok {
		lustre, ok := r.Document["LustreConfiguration"].(map[string]any)
		if !ok {
			return Failure("UnsupportedOperation", "LustreConfiguration requires a Lustre file system.")
		}
		if strings.HasPrefix(dataText(lustre["DeploymentType"]), "SCRATCH_") {
			if err := refuseMembers(asked, "BadRequest", "backups require a persistent Lustre file system.", "DailyAutomaticBackupStartTime", "AutomaticBackupRetentionDays"); err != nil {
				return err
			}
		}
		maps.Copy(lustre, asked)
		return nil
	}
	zfs, ok := r.Document["OpenZFSConfiguration"].(map[string]any)
	if !ok {
		return Failure("UnsupportedOperation", "A Lustre update requires LustreConfiguration.")
	}
	asked, _ := q.input["OpenZFSConfiguration"].(map[string]any)
	target, err := fsxTarget(q.input, asked, r.Document, zfs)
	if err != nil {
		return err
	}
	for _, member := range []string{"AutomaticBackupRetentionDays", "CopyTagsToBackups", "CopyTagsToVolumes", "DailyAutomaticBackupStartTime", "WeeklyMaintenanceStartTime"} {
		if value, sent := asked[member]; sent {
			zfs[member] = value
		}
	}
	if len(target) > 0 {
		actions, _ := r.Document["AdministrativeActions"].([]any)
		r.Document["AdministrativeActions"] = append(actions, map[string]any{"AdministrativeActionType": "FILE_SYSTEM_UPDATE", "Status": "PENDING",
			"RequestTime": q.now().Format(time.RFC3339Nano), "Message": fsxWaits, "TargetFileSystemValues": target})
	}
	return nil
}

// fsxTarget checks the hardware that an update asks for and returns the wanted
// values in the form of a file system. A value equal to the present one asks for
// nothing, also while an update waits: a client may send back what it read.
func fsxTarget(input, asked, document, zfs map[string]any) (map[string]any, error) {
	generation := fsxDeployments[zfs["DeploymentType"]]
	present, _ := Number(document["StorageCapacity"])
	capacity, grows := Number(input["StorageCapacity"])
	throughput, scales := Number(asked["ThroughputCapacity"])
	disk, provisions := asked["DiskIopsConfiguration"].(map[string]any)
	network, connects := input["NetworkType"]
	grows, connects = grows && capacity != present, connects && network != document["NetworkType"]
	if before, _ := Number(zfs["ThroughputCapacity"]); throughput == before {
		scales = false
	}
	mode := lookupPath(zfs, "DiskIopsConfiguration.Mode")
	before, _ := Number(lookupPath(zfs, "DiskIopsConfiguration.Iops"))
	named, given := Number(disk["Iops"])
	same := provisions && disk["Mode"] == mode && (named == before || mode == "AUTOMATIC" && !given)
	if same && (mode == "AUTOMATIC" || !grows) {
		provisions = false // USER_PROVISIONED IOPS must fit new storage, even if they stay.
	}

	waiting := func(path string) bool {
		return len(refItems(document, "AdministrativeActions[].TargetFileSystemValues."+path)) > 0
	}
	storage := waiting("StorageCapacity") || waiting("OpenZFSConfiguration.DiskIopsConfiguration.Mode")
	switch {
	case storage && (grows || provisions || scales):
		return nil, Failure("BadRequest", "A storage capacity or SSD IOPS update is waiting. "+fsxWaits)
	case scales && waiting("OpenZFSConfiguration.ThroughputCapacity"), connects && waiting("NetworkType"):
		return nil, Failure("BadRequest", "An update of the same setting is waiting. "+fsxWaits)
	case grows && (capacity*10 < present*11 || capacity > fsxMaxStorage):
		return nil, Failure("BadRequest", "StorageCapacity must be at least 10 percent greater than the present value, and at most 524288 GiB.")
	case grows && !provisions && mode == "USER_PROVISIONED":
		return nil, Failure("BadRequest", "DiskIopsConfiguration is required to increase the storage capacity of a file system with USER_PROVISIONED SSD IOPS.")
	case provisions && disk["Mode"] == nil:
		return nil, Failure("BadRequest", "DiskIopsConfiguration needs a Mode.")
	}
	target, hardware := map[string]any{}, map[string]any{}
	if grows {
		target["StorageCapacity"] = input["StorageCapacity"]
	} else {
		capacity = present
	}
	if provisions {
		disk, err := generation.disk(disk, capacity)
		if err != nil {
			return nil, err
		}
		if !same {
			hardware["DiskIopsConfiguration"] = disk
		}
	}
	if scales {
		if err := generation.serves(throughput); err != nil {
			return nil, err
		}
		hardware["ThroughputCapacity"] = asked["ThroughputCapacity"]
	}
	if len(hardware) > 0 {
		target["OpenZFSConfiguration"] = hardware
	}
	if connects {
		target["NetworkType"] = network
	}
	return target, nil
}
