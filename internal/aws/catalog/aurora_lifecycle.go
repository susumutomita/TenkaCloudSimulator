package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// Amazon Aurora is managed through the RDS API (Version 2014-10-31, signing
// name rds). DB clusters and DB instances with Engine aurora-mysql or
// aurora-postgresql that this release creates carry a lifecycle: the time a
// create or a reboot started is stored beside the official members and the
// status is evaluated on every read against the engine clock. No timer writes a
// row.
// Records an earlier release stored carry no such time and keep their stored
// status (creating).

const (
	// auroraTransition is how long creating lasts for an Aurora DB cluster,
	// DB instance or DB cluster snapshot, and rebooting for a DB instance. It is
	// a simulator choice, not an AWS duration.
	auroraTransition = 3 * time.Second
	// auroraInstancesPerCluster is one writer plus the 15 Aurora Replicas
	// of "Replication with Amazon Aurora" ("An Aurora DB cluster can contain
	// up to 15 Aurora Replicas.").
	auroraInstancesPerCluster = 16
	// auroraSnapshotLimit is "Manual DB cluster snapshots: 100" per Region
	// of "Quotas for Amazon Aurora".
	auroraSnapshotLimit = 100

	// auroraSince and auroraState are stored beside the official members and
	// never projected: when the last transition of a tracked record started,
	// and which one it is. A record without auroraState was created then.
	auroraSince = "SimulatorAuroraSince"
	auroraState = "SimulatorAuroraState"
)

var (
	auroraEngines = []string{"aurora-mysql", "aurora-postgresql"}
	// auroraMasterUserPattern is the CreateDBCluster MasterUsername rule:
	// 1 to 16 letters or numbers, the first a letter.
	auroraMasterUserPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,15}$`)
	// The Data API "Supported Regions and Aurora DB engines" minimums.
	auroraPostgresVersion = regexp.MustCompile(`^(\d+)\.(\d+)$`)
	auroraMySQLVersion    = regexp.MustCompile(`^8\.0\.mysql_aurora\.3\.(\d{2})\.(\d+)$`)
	auroraDataAPIMinimum  = map[int]int{13: 11, 14: 8, 15: 3, 16: 1, 17: 4, 18: 3}
)

func auroraEngine(document map[string]any) bool {
	engine, _ := document["Engine"].(string)
	return engine == auroraEngines[0] || engine == auroraEngines[1]
}

// auroraTracked reports whether a stored row carries the lifecycle.
func auroraTracked(document map[string]any) bool {
	_, ok := document[auroraSince]
	return ok
}

// auroraStatus evaluates the lifecycle of a tracked record at a time.
func auroraStatus(document map[string]any, now time.Time) (string, error) {
	text, _ := document[auroraSince].(string)
	since, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return "", errors.New("stored Aurora record has no readable lifecycle time")
	}
	if now.Sub(since) >= auroraTransition {
		return "available", nil
	}
	if state, ok := document[auroraState].(string); ok {
		return state, nil
	}
	return "creating", nil
}

func auroraMark(document map[string]any, state string, now time.Time) {
	document[auroraState] = state
	document[auroraSince] = now.Format(time.RFC3339Nano)
}

func auroraClusterState(message string, args ...any) error {
	return &fault{kind: "conflict", code: "InvalidDBClusterStateFault", message: fmt.Sprintf(message, args...)}
}

func auroraClusterMissing(name string) error {
	return &fault{kind: "notfound", code: "DBClusterNotFoundFault", message: fmt.Sprintf("DBCluster %s not found.", name)}
}

// auroraMembers lists the tracked Aurora DB instances that name a cluster,
// oldest first; the oldest is the writer.
func auroraMembers(db querier, region, cluster string) ([]row, error) {
	rows, err := list(db, "rds", region, "dbInstance", "")
	if err != nil {
		return nil, err
	}
	var members []row
	for _, r := range rows {
		if name, _ := r.Document["DBClusterIdentifier"].(string); name == cluster && auroraEngine(r.Document) && auroraTracked(r.Document) {
			members = append(members, r)
		}
	}
	return members, nil
}

// auroraDataAPIVersion applies the minimum engine versions the Data API
// documentation lists for Aurora PostgreSQL and Aurora MySQL. An omitted
// version means the engine default, which AWS keeps on a supported release.
func auroraDataAPIVersion(engine string, version any) error {
	text, given := version.(string)
	if !given {
		return nil
	}
	if engine == "aurora-postgresql" {
		if m := auroraPostgresVersion.FindStringSubmatch(text); m != nil {
			major, _ := strconv.Atoi(m[1])
			minor, _ := strconv.Atoi(m[2])
			if least, ok := auroraDataAPIMinimum[major]; ok && minor >= least {
				return nil
			}
		}
		return invalid("The RDS Data API needs Aurora PostgreSQL 13.11, 14.8, 15.3, 16.1, 17.4, 18.3 or a later minor version of those majors; EngineVersion %s is not one.", text)
	}
	if m := auroraMySQLVersion.FindStringSubmatch(text); m != nil {
		minor, _ := strconv.Atoi(m[1])
		if minor >= 7 {
			return nil
		}
	}
	return invalid("The RDS Data API needs Aurora MySQL version 3.07 or later, written like 8.0.mysql_aurora.3.07.0; EngineVersion %s is not one the simulator accepts for it.", text)
}

// auroraCreating runs in the create transaction of every RDS record. A new
// Aurora DB cluster starts its lifecycle. A new Aurora DB instance must name
// an existing tracked Aurora DB cluster of the same engine with room for it,
// and no other instance may name a tracked Aurora DB cluster.
func (q *request) auroraCreating(tx *sql.Tx, r row) error {
	if r.Service != "rds" {
		return nil
	}
	switch r.Kind {
	case "dbCluster":
		// A restore takes MasterUsername and more from its snapshot first.
		if !auroraEngine(r.Document) || q.op != nil && q.op.Name == "RestoreDBClusterFromSnapshot" {
			return nil
		}
		return q.auroraClusterCreating(r.Document)
	case "dbInstance":
	default:
		return nil
	}
	name, named := r.Document["DBClusterIdentifier"].(string)
	if !auroraEngine(r.Document) {
		if !named {
			return nil
		}
		cluster, err := findBy(tx, "rds", r.Region, "dbCluster", "", name, "name")
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if auroraEngine(cluster.Document) && auroraTracked(cluster.Document) {
			return invalid("The DB cluster %s is an Aurora DB cluster; only an instance of its engine can join it.", name)
		}
		return nil
	}
	if !named {
		return invalid("An Aurora DB instance must name its DB cluster in DBClusterIdentifier.")
	}
	cluster, err := findBy(tx, "rds", r.Region, "dbCluster", "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return auroraClusterMissing(name)
	}
	if err != nil {
		return err
	}
	if cluster.Document["Engine"] != r.Document["Engine"] {
		return invalid("The DB cluster %s runs %v; an instance of engine %v cannot join it.", name, cluster.Document["Engine"], r.Document["Engine"])
	}
	if !auroraTracked(cluster.Document) {
		return auroraClusterState("The DB cluster %s was stored by an earlier simulator release and has no lifecycle; it stays creating and takes no instances.", name)
	}
	if _, err := auroraStatus(cluster.Document, q.now()); err != nil {
		return err
	}
	members, err := auroraMembers(tx, r.Region, name)
	if err != nil {
		return err
	}
	if len(members) >= auroraInstancesPerCluster {
		return &fault{kind: "limit", code: "InstanceQuotaExceededFault", message: "An Aurora DB cluster holds at most one writer and 15 Aurora Replicas."}
	}
	r.Document[auroraSince] = q.now().Format(time.RFC3339Nano)
	return nil
}

// auroraClusterCreating applies the rules of a new Aurora DB cluster and
// starts its lifecycle.
func (q *request) auroraClusterCreating(document map[string]any) error {
	user, _ := document["MasterUsername"].(string)
	if !auroraMasterUserPattern.MatchString(user) {
		return invalid("An Aurora DB cluster needs MasterUsername: 1 to 16 letters or numbers, the first a letter.")
	}
	if mode, given := document["EngineMode"].(string); given && mode != "provisioned" {
		return invalid("The simulator creates Aurora DB clusters only with EngineMode provisioned (Aurora Serverless v2 uses it too); %s is not simulated.", mode)
	}
	document["EngineMode"] = "provisioned"
	enabled, given := document["HttpEndpointEnabled"].(bool)
	if !given {
		document["HttpEndpointEnabled"] = false
	}
	if enabled {
		if err := auroraDataAPIVersion(document["Engine"].(string), document["EngineVersion"]); err != nil {
			return err
		}
	}
	document[auroraSince] = q.now().Format(time.RFC3339Nano)
	return nil
}

// auroraUpdating runs in the update transaction of every RDS record. A
// tracked Aurora DB cluster or DB instance is modified only while
// available, keeps its engine version, and a cluster with the Data API
// enabled must run a version the Data API supports.
func (q *request) auroraUpdating(tx *sql.Tx, r row) error {
	if r.Service != "rds" || !auroraTracked(r.Document) {
		return nil
	}
	previous, err := findARN(tx, r.Service, r.ARN)
	if err != nil || previous.Seq != r.Seq || previous.Generation != r.Generation {
		// A changed or missing row still receives updateRow's CAS failure.
		return nil
	}
	status, err := auroraStatus(previous.Document, q.now())
	if err != nil {
		return err
	}
	versionChanged := fmt.Sprint(previous.Document["EngineVersion"]) != fmt.Sprint(r.Document["EngineVersion"])
	switch r.Kind {
	case "dbCluster":
		if status != "available" {
			return auroraClusterState("The DB cluster %s is %s; it can be modified only while available.", r.Name, status)
		}
		if versionChanged {
			return invalid("The simulator does not upgrade Aurora engine versions: EngineVersion of an Aurora DB cluster cannot be changed.")
		}
		if enabled, _ := r.Document["HttpEndpointEnabled"].(bool); enabled {
			return auroraDataAPIVersion(r.Document["Engine"].(string), r.Document["EngineVersion"])
		}
	case "dbInstance":
		if status != "available" {
			return &fault{kind: "conflict", code: "InvalidDBInstanceStateFault", message: fmt.Sprintf("The DB instance %s is %s; it can be modified only while available.", r.Name, status)}
		}
		if versionChanged {
			return invalid("The simulator does not upgrade Aurora engine versions: EngineVersion of an Aurora DB instance cannot be changed.")
		}
	}
	return nil
}

// auroraClusterDeletable is the CheckInUse hook of DeleteDBCluster: a
// tracked Aurora DB cluster is deleted only without DB instances. In the same
// transaction the final snapshot is stored and the local SQL data of the
// cluster goes with it.
func auroraClusterDeletable(q *request, tx querier, cluster row) error {
	if err := rdsUnprotected(cluster); err != nil {
		return err
	}
	if !auroraTracked(cluster.Document) {
		if _, final := q.input["FinalDBSnapshotIdentifier"]; final {
			return invalid("The simulator takes a final snapshot only of an Aurora, docdb or neptune cluster created by this release: omit FinalDBSnapshotIdentifier and set SkipFinalSnapshot to true.")
		}
		return nil
	}
	if _, err := auroraStatus(cluster.Document, q.now()); err != nil {
		return err
	}
	members, err := auroraMembers(tx, cluster.Region, cluster.Name)
	if err != nil {
		return err
	}
	if len(members) > 0 {
		return auroraClusterState("Cluster cannot be deleted, it still contains DB instances in non-deleting state.")
	}
	write, ok := tx.(*sql.Tx)
	if !ok {
		return errors.New("an Aurora DB cluster delete needs its write transaction")
	}
	if err := q.rdsFinalClusterSnapshot(write, cluster); err != nil {
		return err
	}
	return auroraDropData(write, cluster.Seq)
}

// auroraSnapshotDeletable is the CheckInUse hook of DeleteDBClusterSnapshot.
func auroraSnapshotDeletable(q *request, _ querier, snapshot row) error {
	status, err := auroraStatus(snapshot.Document, q.now())
	if err != nil {
		return err
	}
	if status != "available" {
		return auroraSnapshotState("The DB cluster snapshot %s is %s; it can be deleted only while available.", snapshot.Name, status)
	}
	return nil
}

// auroraView writes the evaluated status and, in a Describe, the cluster
// members into the response document of a tracked record. A write answers
// after its commit, so its response reports the record's own status and
// lists no members. A record whose lifecycle cannot be read fails the
// request instead of being shown with a made-up status.
func (q *request) auroraView(res *Resource, r row, doc map[string]any) {
	if !auroraTracked(r.Document) || q.op.Kind == Delete && q.op.Resource == res.Kind {
		return
	}
	status, err := auroraStatus(r.Document, q.now())
	if err != nil {
		q.useErr = err
		return
	}
	switch res.Kind {
	case "dbCluster":
		doc["Status"] = status
		if q.op.Kind != List {
			return
		}
		members, err := auroraMembers(q.readStore(), r.Region, r.Name)
		if err != nil {
			q.useErr = err
			return
		}
		listed := make([]any, 0, len(members))
		for i, member := range members {
			entry := map[string]any{"DBInstanceIdentifier": member.Name, "IsClusterWriter": i == 0, "DBClusterParameterGroupStatus": "in-sync"}
			if tier, ok := member.Document["PromotionTier"]; ok {
				entry["PromotionTier"] = tier
			}
			listed = append(listed, entry)
		}
		doc["DBClusterMembers"] = listed
	case "dbInstance":
		doc["DBInstanceStatus"] = status
	case "dbClusterSnapshot":
		doc["Status"] = status
		if status == "available" {
			doc["PercentProgress"] = int64(100)
		} else {
			doc["PercentProgress"] = int64(0)
		}
	}
}

// rdsClusterSnapshotDeletable is the CheckInUse of DeleteDBClusterSnapshot:
// each lifecycle requires its snapshot to be available.
func rdsClusterSnapshotDeletable(q *request, tx querier, snapshot row) error {
	if auroraTracked(snapshot.Document) {
		return auroraSnapshotDeletable(q, tx, snapshot)
	}
	return docdbSnapshotDeletable(q, tx, snapshot)
}

// auroraAuthorizeCreate checks rds:CreateDBInstance on the DB cluster an
// Aurora or Neptune DB instance joins as well, since the service authorization
// reference lists the cluster resource type for CreateDBInstance. A restore
// with tags depends on rds:AddTagsToResource there. Both run with the other
// create checks, before anything is read.
func (q *request) auroraAuthorizeCreate(r row) error {
	if slices.Contains([]string{"RestoreDBInstanceFromDBSnapshot", "RestoreDBClusterFromSnapshot", "RestoreDBClusterToPointInTime"}, q.op.Name) && len(r.Tags) > 0 {
		return q.authorizeAction("rds:AddTagsToResource", r.ARN)
	}
	if r.Service != "rds" || r.Kind != "dbInstance" || !auroraEngine(r.Document) && docdbEngine(r.Document) != "neptune" {
		return nil
	}
	name, named := r.Document["DBClusterIdentifier"].(string)
	if !named {
		return nil
	}
	return q.authorize(q.formatARN(q.b.spec.resource("dbCluster"), name, name, nil))
}
