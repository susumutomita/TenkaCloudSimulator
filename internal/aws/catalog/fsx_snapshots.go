package catalog

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
)

// Snapshots of FSx for OpenZFS volumes. A snapshot is a resource with a tree of
// files of its own, which fsx_files.go shows below .zfs/snapshot.

// fsxSnapshotSystem names the file system of a snapshot for the filter that
// DescribeSnapshots documents. It is never answered.
const fsxSnapshotSystem = "SimulatorFileSystemId"

var fsxSnapshotFilters = fsxFilters{"file-system-id": fsxSnapshotSystem, "volume-id": "VolumeId"}

// fsxNamed reads a volume or a snapshot, whose ID is unique in the Region.
func fsxNamed(db querier, region, kind, id string) (row, error) {
	found, err := listWhere(db, "service='fsx' AND region=? AND kind=? AND id=?", region, kind, id)
	if err == nil && len(found) == 0 {
		err = sql.ErrNoRows
	}
	if err != nil {
		return row{}, err
	}
	return found[0], nil
}

// fsxStoredARN is the ARN of a volume or a snapshot. The ID does not tell the
// resource that it belongs to, so a missing one has a wildcard there.
func (q *request) fsxStoredARN(kind, id string) string {
	if found, err := fsxNamed(q.e.store.db, q.region, kind, id); err == nil {
		return found.ARN
	}
	return q.fsxARN(kind, id)
}

// The resource types of CreateSnapshot, RestoreVolumeFromSnapshot and, for a
// volume with a snapshot as its origin, CreateVolume in the service
// authorization reference:
// https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonfsx.html
func fsxSnapshotTargets(q *request) []string {
	return []string{q.fsxARN("snapshot", "*"), q.fsxStoredARN("volume", dataText(q.input["VolumeId"]))}
}

func fsxRollBackTargets(q *request) []string {
	return []string{q.fsxStoredARN("snapshot", dataText(q.input["SnapshotId"])), q.fsxStoredARN("volume", dataText(q.input["VolumeId"]))}
}

func fsxOriginAllowed(q *request) error {
	if origin := dataText(lookupPath(q.input, "OpenZFSConfiguration.OriginSnapshot.SnapshotARN")); q.op.Name == "CreateVolume" && origin != "" {
		return q.authorizeAction("fsx:CreateVolume", origin)
	}
	return nil
}

func fsxCreateSnapshot(q *request, tx *sql.Tx, r *row) error {
	id := dataText(q.input["VolumeId"])
	volume, err := fsxNamed(tx, r.Region, "volume", id)
	if errors.Is(err, sql.ErrNoRows) {
		return &fault{kind: "notfound", code: "VolumeNotFound", message: "The volume " + id + " does not exist."}
	}
	if err != nil {
		return err
	}
	if len(r.Tags) == 0 && lookupPath(volume.Document, "OpenZFSConfiguration.CopyTagsToSnapshots") == true {
		r.Tags = maps.Clone(volume.Tags)
	}
	r.Document[fsxSnapshotSystem] = volume.Parent
	if err := fsxNameSnapshot(q, tx, r); err != nil {
		return err
	}
	return fsxCopyFiles(q, tx, id, "", r.ID, "")
}

// fsxNameSnapshot refuses a name that another snapshot of the volume has: the
// snapshots are directories beside each other.
func fsxNameSnapshot(_ *request, tx *sql.Tx, r *row) error {
	snapshots, err := listRegion(tx, r.Service, r.Region, "snapshot")
	if err != nil {
		return err
	}
	if name := dataText(r.Document["Name"]); name == "." || name == ".." || slices.ContainsFunc(snapshots, func(s row) bool {
		return s.ID != r.ID && s.Document["VolumeId"] == r.Document["VolumeId"] && s.Document["Name"] == name
	}) {
		return Failure("BadRequest", "Another snapshot of the volume has this name, or no directory can have it.")
	}
	return nil
}

// fsxDependents returns the volumes and the snapshots that cannot stay without
// some of them: the volumes below a volume, its snapshots, and the clones that
// refer to a snapshot.
func fsxDependents(tx querier, region string, gone ...string) (volumes, snapshots []row, err error) {
	allVolumes, err := listRegion(tx, "fsx", region, "volume")
	if err != nil {
		return nil, nil, err
	}
	allSnapshots, err := listRegion(tx, "fsx", region, "snapshot")
	if err != nil {
		return nil, nil, err
	}
	lost := map[any]bool{}
	for _, id := range gone {
		lost[id] = true
	}
	// Each of them is newer than what it depends on, so once in the order of
	// creation finds all.
	all := append(allVolumes, allSnapshots...)
	slices.SortFunc(all, func(a, b row) int { return int(a.Seq - b.Seq) })
	for _, r := range all {
		if lost[r.ID] {
			continue
		}
		if r.Kind == "snapshot" {
			if lost[r.Document["VolumeId"]] {
				snapshots, lost[r.ID], lost[r.ARN] = append(snapshots, r), true, true
			}
			continue
		}
		origin, _ := lookupPath(r.Document, "OpenZFSConfiguration.OriginSnapshot").(map[string]any)
		if lost[fsxParent(r)] || origin["CopyStrategy"] == "CLONE" && lost[origin["SnapshotARN"]] {
			volumes, lost[r.ID] = append(volumes, r), true
		}
	}
	return volumes, snapshots, nil
}

func fsxDeleteRows(tx *sql.Tx, groups ...[]row) error {
	for _, r := range slices.Concat(groups...) {
		if err := deleteRow(tx, r); err != nil {
			return err
		}
	}
	return nil
}

func fsxDeleteSnapshot(_ *request, tx *sql.Tx, r *row) error {
	clones, _, err := fsxDependents(tx, r.Region, r.ID, r.ARN)
	if err == nil && len(clones) > 0 {
		err = Failure("BadRequest", "Volumes were cloned from the snapshot; delete them first.")
	}
	return err
}

// fsxRollBack returns a volume to one of its snapshots. The newer snapshots and
// the volumes cloned from them go, if the request says so.
func fsxRollBack(q *request, tx *sql.Tx, r *row) error {
	id, options := dataText(q.input["SnapshotId"]), refValues(q.input, "Options[]")
	snapshot, err := fsxNamed(tx, r.Region, "snapshot", id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && snapshot.Document["VolumeId"] != r.ID {
		return Failure("BadRequest", "The volume has no snapshot "+id+".")
	}
	if err != nil {
		return err
	}
	snapshots, err := listRegion(tx, r.Service, r.Region, "snapshot")
	if err != nil {
		return err
	}
	newer := slices.DeleteFunc(snapshots, func(s row) bool { return s.Document["VolumeId"] != r.ID || s.Seq <= snapshot.Seq })
	var gone []string
	for _, s := range newer {
		gone = append(gone, s.ID, s.ARN)
	}
	clones, theirs, err := fsxDependents(tx, r.Region, gone...)
	switch {
	case err != nil:
		return err
	case len(newer) > 0 && !slices.Contains(options, "DELETE_INTERMEDIATE_SNAPSHOTS"):
		return Failure("BadRequest", "The volume has newer snapshots; delete them with the option DELETE_INTERMEDIATE_SNAPSHOTS.")
	case len(clones) > 0 && !slices.Contains(options, "DELETE_CLONED_VOLUMES"):
		return Failure("BadRequest", "Volumes were cloned from newer snapshots; delete them with the option DELETE_CLONED_VOLUMES.")
	}
	if err := fsxDeleteRows(tx, newer, clones, theirs); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM aws_fsx_trees WHERE owner=? AND volume=''", r.ID); err != nil {
		return err
	}
	return fsxCopyFiles(q, tx, id, "", r.ID, "")
}

// fsxRolledBack answers RestoreVolumeFromSnapshot, which is over by then and so
// lists no administrative action.
func fsxRolledBack(q *request, r row) map[string]any {
	doc := maps.Clone(r.Document)
	q.fsxView(r, doc)
	return doc
}

// fsxOrigin returns the ID of the snapshot whose files a new volume begins with,
// or nothing for an empty volume.
func fsxOrigin(tx *sql.Tx, r *row) (string, error) {
	origin, ok := lookupPath(r.Document, "OpenZFSConfiguration.OriginSnapshot").(map[string]any)
	if !ok {
		return "", nil
	}
	arn := dataText(origin["SnapshotARN"])
	snapshot, err := findARN(tx, r.Service, arn)
	switch {
	case errors.Is(err, sql.ErrNoRows) || err == nil && (snapshot.Kind != "snapshot" || snapshot.Region != r.Region):
		return "", Failure("BadRequest", "The snapshot "+arn+" does not exist.")
	case err != nil:
		return "", err
	case origin["CopyStrategy"] == "INCREMENTAL_COPY":
		return "", Failure("BadRequest", "INCREMENTAL_COPY updates a volume that exists; CopyStrategy of a new one is CLONE or FULL_COPY.")
	case origin["CopyStrategy"] == "CLONE" && snapshot.Document[fsxSnapshotSystem] != r.Parent:
		return "", Failure("BadRequest", "The snapshot belongs to another file system; copy it with FULL_COPY.")
	}
	return snapshot.ID, nil
}
