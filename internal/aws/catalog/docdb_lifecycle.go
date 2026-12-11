package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Amazon DocumentDB (with MongoDB compatibility) is managed through the RDS
// API (Version 2014-10-31, signing name rds). Records with Engine docdb that
// this release creates carry a lifecycle: their status is evaluated on every
// read against the engine clock from the transition a write recorded, and
// no timer ever writes a row. Records an earlier release stored carry no
// transition and keep their stored status.

const (
	// docdbTransitionMS is how long creating, stopping and starting last.
	// It is a simulator choice, not an AWS duration.
	docdbTransitionMS = 3000
	// docdbAutoStart is the "Stopping and starting an Amazon DocumentDB
	// cluster" rule: a cluster stopped for seven days is started again.
	docdbAutoStart = 7 * 24 * time.Hour
	// docdbInstancesPerCluster is one primary plus the 15 read replicas per
	// cluster of the "Amazon DocumentDB quotas" page.
	docdbInstancesPerCluster = 16
	// docdbSnapshotLimit is "Manual cluster snapshots: 100" per Region of the
	// "Amazon DocumentDB quotas" page.
	docdbSnapshotLimit = 100

	// Stored beside the official members and never projected: the
	// transition the last write started and when it started.
	docdbState = "SimulatorDocDBState"
	docdbSince = "SimulatorDocDBSince"
)

var (
	docdbStopPhases    = []string{"stopping", "stopped", "starting"}
	docdbSnapshotTypes = []string{"automated", "manual", "shared", "public"}
)

func docdbTransition() time.Duration { return docdbTransitionMS * time.Millisecond }

// docdbTracked reports whether a stored row carries the lifecycle.
func docdbTracked(document map[string]any) bool {
	_, ok := document[docdbState]
	return ok
}

// docdbStatus evaluates the lifecycle of a stored cluster, instance or
// snapshot at a time. A row whose transition cannot be read is reported.
func docdbStatus(document map[string]any, now time.Time) (string, error) {
	state, _ := document[docdbState].(string)
	text, _ := document[docdbSince].(string)
	since, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return "", errors.New("stored DocumentDB record has no readable transition time")
	}
	elapsed, t := now.Sub(since), docdbTransition()
	switch state {
	case "creating", "starting":
		if elapsed < t {
			return state, nil
		}
		return "available", nil
	case "stopping":
		switch {
		case elapsed < t:
			return "stopping", nil
		case elapsed < t+docdbAutoStart:
			return "stopped", nil
		case elapsed < 2*t+docdbAutoStart:
			return "starting", nil
		}
		return "available", nil
	}
	return "", errors.New("stored DocumentDB record has an unreadable transition")
}

func docdbMark(document map[string]any, state string, now time.Time) {
	document[docdbState] = state
	document[docdbSince] = now.Format(time.RFC3339Nano)
}

func docdbEngine(document map[string]any) bool {
	engine, _ := document["Engine"].(string)
	return engine == "docdb"
}

// docdbCluster reads the cluster an instance names, if it exists.
func (q *request) docdbCluster(db querier, region, name string) (row, bool, error) {
	r, err := findBy(db, "rds", region, "dbCluster", "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	return r, err == nil, err
}

// docdbMembers lists the docdb instances that name a cluster, oldest first.
func docdbMembers(db querier, region, cluster string) ([]row, error) {
	rows, err := list(db, "rds", region, "dbInstance", "")
	if err != nil {
		return nil, err
	}
	var members []row
	for _, r := range rows {
		if name, _ := r.Document["DBClusterIdentifier"].(string); name == cluster && docdbEngine(r.Document) {
			members = append(members, r)
		}
	}
	return members, nil
}

// docdbInstanceStatus combines an instance's own lifecycle with the stop
// phase of its cluster: stopping a cluster stops its instances.
func docdbInstanceStatus(db querier, instance row, now time.Time) (string, error) {
	own, err := docdbStatus(instance.Document, now)
	if err != nil {
		return "", err
	}
	name, _ := instance.Document["DBClusterIdentifier"].(string)
	cluster, err := findBy(db, "rds", instance.Region, "dbCluster", "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return own, nil
	}
	if err != nil {
		return "", err
	}
	if !docdbTracked(cluster.Document) {
		return own, nil
	}
	phase, err := docdbStatus(cluster.Document, now)
	if err != nil {
		return "", err
	}
	if slices.Contains(docdbStopPhases, phase) {
		return phase, nil
	}
	return own, nil
}

// docdbView writes the evaluated status and the cluster members into a
// response document of a tracked DocumentDB record. Only a Describe reads
// other rows: a write answers after its commit, so its response reports the
// record's own status, which its guards fixed, and lists no members.
func (q *request) docdbView(res *Resource, r row, doc map[string]any) {
	if !docdbTracked(r.Document) || q.op.Kind == Delete && q.op.Resource == res.Kind {
		return
	}
	db := q.e.store.db
	now := q.now()
	describe := q.op.Kind == List
	switch res.Kind {
	case "dbCluster":
		status, err := docdbStatus(r.Document, now)
		if err != nil {
			q.docdbErr = err
			return
		}
		doc["Status"] = status
		if !describe {
			return
		}
		members, err := docdbMembers(db, r.Region, r.Name)
		if err != nil {
			q.docdbErr = err
			return
		}
		listed := make([]any, 0, len(members))
		for i, member := range members {
			entry := map[string]any{"DBInstanceIdentifier": member.Name, "IsClusterWriter": i == 0}
			if tier, ok := member.Document["PromotionTier"]; ok {
				entry["PromotionTier"] = tier
			}
			listed = append(listed, entry)
		}
		doc["DBClusterMembers"] = listed
	case "dbInstance":
		status, err := docdbStatus(r.Document, now)
		if describe {
			status, err = docdbInstanceStatus(db, r, now)
		}
		if err != nil {
			q.docdbErr = err
			return
		}
		doc["DBInstanceStatus"] = status
	case "dbClusterSnapshot":
		status, err := docdbStatus(r.Document, now)
		if err != nil {
			q.docdbErr = err
			return
		}
		doc["Status"] = status
	}
}

// docdbExecute runs an RDS operation and fails it when a returned
// DocumentDB record could not be evaluated, so a damaged row is never shown
// with a made-up status.
func (q *request) docdbExecute() (map[string]any, error) {
	var out map[string]any
	var err error
	if q.op.Handle != nil {
		out, err = q.op.Handle(q)
	} else {
		out, err = q.executeKind()
	}
	if err == nil && q.docdbErr != nil {
		return nil, q.docdbErr
	}
	return out, err
}

func docdbClusterState(message string) error {
	return &fault{kind: "conflict", code: "InvalidDBClusterStateFault", message: message}
}

// docdbCreating runs in the create transaction of every RDS record. A docdb
// cluster starts its lifecycle. A docdb instance must name an existing docdb
// cluster that is not stopped and has room for another instance; any other
// instance may not join a docdb cluster.
func (q *request) docdbCreating(tx *sql.Tx, r row) error {
	if r.Service != "rds" {
		return nil
	}
	switch r.Kind {
	case "dbCluster":
		if docdbEngine(r.Document) {
			docdbMark(r.Document, "creating", q.now())
		}
		return nil
	case "dbInstance":
	default:
		return nil
	}
	name, named := r.Document["DBClusterIdentifier"].(string)
	if !docdbEngine(r.Document) {
		if !named {
			return nil
		}
		cluster, found, err := q.docdbCluster(tx, r.Region, name)
		if err != nil {
			return err
		}
		if found && docdbEngine(cluster.Document) {
			return invalid("The DB cluster %s runs the docdb engine; only a docdb instance can join it.", name)
		}
		return nil
	}
	if !named {
		return invalid("A docdb instance must name the cluster it belongs to in DBClusterIdentifier.")
	}
	cluster, found, err := q.docdbCluster(tx, r.Region, name)
	if err != nil {
		return err
	}
	if !found {
		return &fault{kind: "notfound", code: "DBClusterNotFoundFault", message: fmt.Sprintf("DBCluster %s not found.", name)}
	}
	if !docdbEngine(cluster.Document) {
		return invalid("The DB cluster %s does not run the docdb engine.", name)
	}
	if docdbTracked(cluster.Document) {
		status, err := docdbStatus(cluster.Document, q.now())
		if err != nil {
			return err
		}
		if slices.Contains(docdbStopPhases, status) {
			return docdbClusterState(fmt.Sprintf("The cluster %s is %s: instances cannot be added to a stopped cluster.", name, status))
		}
	}
	members, err := docdbMembers(tx, r.Region, name)
	if err != nil {
		return err
	}
	if len(members) >= docdbInstancesPerCluster {
		return &fault{kind: "limit", code: "InstanceQuotaExceededFault", message: fmt.Sprintf("A cluster holds at most %d instances: one primary and 15 replicas.", docdbInstancesPerCluster)}
	}
	docdbMark(r.Document, "creating", q.now())
	return nil
}

// docdbUpdating runs in the update transaction of every RDS record. A
// tracked cluster or instance is modified only while available, and a
// tracked cluster keeps its engine version.
func (q *request) docdbUpdating(tx *sql.Tx, r row) error {
	if r.Service != "rds" || !docdbTracked(r.Document) {
		return nil
	}
	previous, err := findARN(tx, r.Service, r.ARN)
	if err != nil || previous.Seq != r.Seq || previous.Generation != r.Generation {
		// A changed or missing row still receives updateRow's CAS failure.
		return nil
	}
	now := q.now()
	switch r.Kind {
	case "dbCluster":
		status, err := docdbStatus(previous.Document, now)
		if err != nil {
			return err
		}
		if status != "available" {
			return docdbClusterState(fmt.Sprintf("The cluster %s is %s; it can be modified only while available.", r.Name, status))
		}
		if fmt.Sprint(previous.Document["EngineVersion"]) != fmt.Sprint(r.Document["EngineVersion"]) {
			return invalid("The simulator does not upgrade DocumentDB engine versions: EngineVersion of a docdb cluster cannot be changed.")
		}
	case "dbInstance":
		return docdbInstanceWritable(tx, previous, now, "modified")
	}
	return nil
}

func docdbInstanceWritable(db querier, instance row, now time.Time, verb string) error {
	status, err := docdbInstanceStatus(db, instance, now)
	if err != nil {
		return err
	}
	switch {
	case slices.Contains(docdbStopPhases, status):
		return docdbClusterState(fmt.Sprintf("The cluster of instance %s is %s: its instances cannot be %s.", instance.Name, status, verb))
	case status != "available" && verb == "modified":
		return &fault{kind: "conflict", code: "InvalidDBInstanceStateFault", message: fmt.Sprintf("The instance %s is %s; it can be modified only while available.", instance.Name, status)}
	}
	return nil
}

// docdbInstanceDeletable is the CheckInUse of DeleteDBInstance: an instance
// of a stopped cluster cannot be removed.
func docdbInstanceDeletable(q *request, tx querier, r row) error {
	if !docdbTracked(r.Document) {
		return nil
	}
	return docdbInstanceWritable(tx, r, q.now(), "deleted")
}

// docdbSnapshotDeletable is the CheckInUse of DeleteDBClusterSnapshot: the
// API reference requires the snapshot to be available.
func docdbSnapshotDeletable(q *request, _ querier, r row) error {
	status, err := docdbStatus(r.Document, q.now())
	if err != nil {
		return err
	}
	if status != "available" {
		return &fault{kind: "conflict", code: "InvalidDBClusterSnapshotStateFault", message: fmt.Sprintf("The cluster snapshot %s is %s; only an available snapshot can be deleted.", r.Name, status)}
	}
	return nil
}

// docdbSnapshotName applies the identifier rule of a cluster snapshot:
// 1 to most letters, digits or hyphens, first a letter, no trailing or
// double hyphen. It is stored in lowercase, as the API reference documents.
func docdbSnapshotName(input map[string]any, member string, most int) error {
	name, present := input[member].(string)
	if !present {
		return nil
	}
	if !docdbNamePattern.MatchString(name) || len(name) > most || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
		return invalid("%s must be 1 to %d letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens.", member, most)
	}
	lowerMember(input, member)
	return nil
}

var docdbNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*$`)

func docdbCreateSnapshotInput(input map[string]any) error {
	if err := docdbSnapshotName(input, "DBClusterSnapshotIdentifier", 63); err != nil {
		return err
	}
	lowerMember(input, "DBClusterIdentifier")
	return rdsTags(input)
}

func docdbDescribeSnapshotsInput(input map[string]any) error {
	if err := rdsDescribe("DBClusterSnapshotIdentifier")(input); err != nil {
		return err
	}
	lowerMember(input, "DBClusterIdentifier")
	_, cluster := input["DBClusterIdentifier"]
	_, snapshot := input["DBClusterSnapshotIdentifier"]
	if cluster && snapshot {
		return invalid("DBClusterIdentifier can't be used with DBClusterSnapshotIdentifier.")
	}
	if kind, ok := input["SnapshotType"].(string); ok && !slices.Contains(docdbSnapshotTypes, kind) {
		return invalid("SnapshotType must be one of %s.", strings.Join(docdbSnapshotTypes, ", "))
	}
	return nil
}

// docdbDeleteClusterInput applies the documented SkipFinalSnapshot and
// FinalDBSnapshotIdentifier combination for every DB cluster delete.
func docdbDeleteClusterInput(input map[string]any) error {
	lowerMember(input, "DBClusterIdentifier")
	if err := docdbSnapshotName(input, "FinalDBSnapshotIdentifier", 255); err != nil {
		return err
	}
	skip, _ := input["SkipFinalSnapshot"].(bool)
	_, final := input["FinalDBSnapshotIdentifier"]
	if skip && final {
		return invalid("FinalDBSnapshotIdentifier cannot be combined with SkipFinalSnapshot true.")
	}
	if !skip && !final {
		return invalid("SkipFinalSnapshot is false, so FinalDBSnapshotIdentifier is required.")
	}
	return nil
}

func (q *request) docdbARN(kind, name string) string {
	return q.formatARN(q.b.spec.resource(kind), name, name, nil)
}

// docdbAvailableCluster reads a cluster by identifier in the transaction
// that will use it and requires a tracked, available docdb cluster.
func (q *request) docdbAvailableCluster(tx querier, name string, want string) (row, error) {
	cluster, found, err := q.docdbCluster(tx, q.region, name)
	if err != nil {
		return row{}, err
	}
	if !found {
		return row{}, &fault{kind: "notfound", code: "DBClusterNotFoundFault", message: fmt.Sprintf("DBCluster %s not found.", name)}
	}
	status := fmt.Sprint(cluster.Document["Status"])
	if docdbTracked(cluster.Document) {
		if status, err = docdbStatus(cluster.Document, q.now()); err != nil {
			return row{}, err
		}
	}
	if status != want {
		return row{}, docdbClusterState(fmt.Sprintf("The cluster %s is %s; this operation requires %s.", name, status, want))
	}
	return cluster, nil
}

// docdbTakeSnapshot stores the configuration of a cluster as a manual
// cluster snapshot row, in the caller's transaction. No data is copied: no
// database engine runs.
func (q *request) docdbTakeSnapshot(tx *sql.Tx, name string, tags map[string]string, cluster row) (row, error) {
	now := q.now()
	document := map[string]any{"DBClusterSnapshotIdentifier": name, "DBClusterIdentifier": cluster.Name, "SnapshotType": "manual",
		"SnapshotCreateTime": now.Format(time.RFC3339Nano)}
	for _, member := range []string{"Engine", "EngineVersion", "ClusterCreateTime", "MasterUsername", "StorageEncrypted", "KmsKeyId", "AvailabilityZones", "StorageType"} {
		if value, ok := cluster.Document[member]; ok {
			document[member] = value
		}
	}
	docdbMark(document, "creating", now)
	r := row{Service: "rds", Region: q.region, Kind: "dbClusterSnapshot", ID: name, Name: name, ARN: q.docdbARN("dbClusterSnapshot", name), Document: document, Tags: tags}
	document["DBClusterSnapshotArn"] = r.ARN
	err := insertNewResource(tx, q.b.spec.resource("dbClusterSnapshot"), &r, nil)
	var f *fault
	if errors.As(err, &f) {
		switch f.kind {
		case "limit":
			f.code, f.message = "SnapshotQuotaExceededFault", fmt.Sprintf("A Region holds at most %d manual cluster snapshots.", docdbSnapshotLimit)
		case "conflict":
			f.code, f.message = "DBClusterSnapshotAlreadyExistsFault", fmt.Sprintf("The cluster snapshot %s already exists.", name)
		}
	}
	return r, err
}

// docdbCreateSnapshot authorizes the cluster and the new snapshot, which the
// request fully determines, before anything is read.
func docdbCreateSnapshot(q *request) (map[string]any, error) {
	name, _ := q.input["DBClusterSnapshotIdentifier"].(string)
	clusterName, _ := q.input["DBClusterIdentifier"].(string)
	target := q.docdbARN("dbClusterSnapshot", name)
	for _, arn := range []string{q.docdbARN("dbCluster", clusterName), target} {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	tags := map[string]string{}
	if value, ok := q.input["Tags"]; ok {
		tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members["Tags"].Shape, value)
	}
	if len(tags) > maxTagsPerResource {
		return nil, invalid("A cluster snapshot holds at most %d tags.", maxTagsPerResource)
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("rds:AddTagsToResource", target); err != nil {
			return nil, err
		}
	}
	var snapshot row
	err := q.commit(func(tx *sql.Tx) error {
		cluster, err := q.docdbAvailableCluster(tx, clusterName, "available")
		if err != nil {
			return err
		}
		snapshot, err = q.docdbTakeSnapshot(tx, name, tags, cluster)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.output(snapshot, nil), nil
}

// docdbStartStop moves a cluster between available and stopped.
func docdbStartStop(start bool) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		name, _ := q.input["DBClusterIdentifier"].(string)
		name = strings.ToLower(name)
		if err := q.authorize(q.docdbARN("dbCluster", name)); err != nil {
			return nil, err
		}
		var cluster row
		err := q.commit(func(tx *sql.Tx) error {
			want, next := "available", "stopping"
			if start {
				want, next = "stopped", "starting"
			}
			var err error
			if cluster, err = q.docdbAvailableCluster(tx, name, want); err != nil {
				return err
			}
			if !start {
				members, err := docdbMembers(tx, q.region, name)
				if err != nil {
					return err
				}
				ready := false
				for _, member := range members {
					status, err := docdbInstanceStatus(tx, member, q.now())
					if err != nil {
						return err
					}
					ready = ready || status == "available"
				}
				if !ready {
					return &fault{kind: "conflict", code: "InvalidDBInstanceStateFault", message: "The cluster must have one or more instances in the available state to be stopped."}
				}
			}
			docdbMark(cluster.Document, next, q.now())
			return updateRow(tx, cluster)
		})
		if err != nil {
			return nil, err
		}
		return q.output(cluster, nil), nil
	}
}

// docdbDeleteCluster deletes a tracked docdb cluster that is available and
// has no instances, taking the final snapshot in the same transaction. Any
// other DB cluster keeps the generic delete, which takes no snapshot.
func docdbDeleteCluster(q *request) (map[string]any, error) {
	name, _ := q.input["DBClusterIdentifier"].(string)
	arn := q.docdbARN("dbCluster", name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	// The cluster is read once its own action is allowed. The transaction
	// deletes it only if it is still this row: a cluster recreated under the
	// same identifier meanwhile is not the one this request saw.
	found, ok, err := q.docdbCluster(q.e.store.db, q.region, name)
	if err != nil {
		return nil, err
	}
	final, snapshots := q.input["FinalDBSnapshotIdentifier"].(string)
	if snapshots {
		target := q.docdbARN("dbClusterSnapshot", final)
		if err := q.authorize(target); err != nil {
			return nil, err
		}
		for _, resource := range []string{arn, target} {
			if err := q.authorizeAction("rds:CreateDBClusterSnapshot", resource); err != nil {
				return nil, err
			}
		}
	}
	if !ok || !docdbTracked(found.Document) {
		if snapshots {
			return nil, invalid("The simulator takes a final snapshot only of a docdb cluster created by this release: omit FinalDBSnapshotIdentifier and set SkipFinalSnapshot to true.")
		}
		return q.executeKind()
	}
	var removed row
	err = q.commit(func(tx *sql.Tx) error {
		var err error
		if removed, err = q.docdbAvailableCluster(tx, name, "available"); err != nil {
			return err
		}
		if removed.Seq != found.Seq {
			return &fault{kind: "notfound", code: "DBClusterNotFoundFault", message: fmt.Sprintf("DBCluster %s not found.", name)}
		}
		members, err := docdbMembers(tx, q.region, name)
		if err != nil {
			return err
		}
		if len(members) > 0 {
			return docdbClusterState(fmt.Sprintf("The cluster %s still has %d instances; delete them first.", name, len(members)))
		}
		if snapshots {
			if _, err := q.docdbTakeSnapshot(tx, final, map[string]string{}, removed); err != nil {
				return err
			}
		}
		return deleteRow(tx, removed)
	})
	if err != nil {
		return nil, err
	}
	removed.Document["Status"] = "deleting"
	return q.output(removed, nil), nil
}
