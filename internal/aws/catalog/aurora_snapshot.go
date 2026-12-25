package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Manual DB cluster snapshots, their copies, the final snapshot of a delete and
// the restore of a DB cluster.
//
// The snapshot of an Aurora DB cluster holds the tables and rows that the RDS
// Data API keeps for the cluster, and that of a DocumentDB cluster its
// databases. They are copied in the transaction that stores the snapshot, under
// the row of the snapshot instead of the row of the cluster, so they are the
// data of one moment, they outlive the cluster and they are deleted with the
// snapshot. No Neptune data plane exists, so the snapshot of such a cluster
// holds only its configuration.

const (
	// auroraHeld is stored beside the official snapshot members and never
	// projected: the size and the SHA-256 of the SQL data a snapshot holds. A
	// snapshot without it holds none: an earlier release stored it, or its
	// cluster is not Aurora.
	auroraHeld = "SimulatorAuroraData"
	// auroraMaxHeldData bounds the row data of all DB cluster snapshots of the
	// simulator. It is a simulator limit, not an AWS quota.
	auroraMaxHeldData = 64 << 20
	// docdbHeld marks a snapshot that holds the databases of its docdb cluster,
	// in the same way.
	docdbHeld = "SimulatorDocDBDocuments"
)

var (
	// rdsClusterSnapshotMembers are the settings every cluster snapshot takes
	// from its cluster.
	rdsClusterSnapshotMembers = []string{"Engine", "EngineVersion", "ClusterCreateTime", "MasterUsername", "StorageEncrypted", "KmsKeyId", "StorageType",
		"IAMDatabaseAuthenticationEnabled"}
	// rdsClusterRestoredMembers are the settings a restored cluster takes from its
	// snapshot. DatabaseName and BackupRetentionPeriod are no members of the
	// official DBClusterSnapshot, so they are stored without being projected.
	rdsClusterRestoredMembers = []string{"EngineVersion", "EngineMode", "MasterUsername", "DatabaseName", "BackupRetentionPeriod", "StorageEncrypted", "KmsKeyId",
		"AllocatedStorage", "LicenseModel"}
)

func auroraSnapshotState(message string, args ...any) error {
	return &fault{kind: "conflict", code: "InvalidDBClusterSnapshotStateFault", message: fmt.Sprintf(message, args...)}
}

// auroraDigest reads the SQL data stored under a cluster or a snapshot: the
// bytes of its rows and a SHA-256 over every table and row. Data over the limit
// of one cluster is not read.
func auroraDigest(tx *sql.Tx, owner int64) (int64, string, error) {
	var size int64
	if err := tx.QueryRow("SELECT coalesce(sum(length(CAST(data AS BLOB))),0) FROM aws_aurora_sql_rows WHERE cluster_seq=?", owner).Scan(&size); err != nil || size > auroraMaxClusterData {
		return size, "", err
	}
	sum := sha256.New()
	for _, query := range []string{"SELECT name,columns,next_id FROM aws_aurora_sql_tables WHERE cluster_seq=? ORDER BY name",
		"SELECT name,data,id FROM aws_aurora_sql_rows WHERE cluster_seq=? ORDER BY name,id"} {
		rows, err := tx.Query(query, owner)
		if err != nil {
			return 0, "", err
		}
		for rows.Next() {
			var name, text string
			var number int64
			if err := rows.Scan(&name, &text, &number); err != nil {
				_ = rows.Close()
				return 0, "", err
			}
			fmt.Fprintf(sum, "%d:%s%d:%s%d;", len(name), name, len(text), text, number)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return 0, "", err
		}
	}
	return size, hex.EncodeToString(sum.Sum(nil)), nil
}

// auroraHoldRoom refuses a snapshot whose data would pass the bound of all
// snapshots. An unreadable record of another snapshot counts as empty.
func auroraHoldRoom(tx *sql.Tx, size int64) error {
	var held int64
	if err := tx.QueryRow(`SELECT CAST(total(CASE WHEN json_valid(document) THEN json_extract(document,'$.` + auroraHeld + `.Bytes') END) AS INTEGER)
 FROM aws_catalog_resources WHERE service='rds' AND kind='dbClusterSnapshot'`).Scan(&held); err != nil {
		return err
	}
	if held+size > auroraMaxHeldData {
		return &fault{kind: "limit", code: "SnapshotQuotaExceededFault", message: fmt.Sprintf("The simulator keeps at most %d bytes of row data in all DB cluster snapshots.", auroraMaxHeldData)}
	}
	return nil
}

// rdsClusterStored copies the data of the cluster or snapshot that Record chose
// for a new cluster or snapshot, once its row exists.
func (q *request) rdsClusterStored(tx *sql.Tx, r row) error {
	if q.clusterSource == nil {
		return nil
	}
	if docdbEngine(r.Document) != "" {
		return docdbCopy(tx, r, *q.clusterSource)
	}
	for _, statement := range []string{
		"INSERT INTO aws_aurora_sql_tables(cluster_seq,name,columns,next_id) SELECT ?,name,columns,next_id FROM aws_aurora_sql_tables WHERE cluster_seq=?",
		"INSERT INTO aws_aurora_sql_rows(cluster_seq,name,id,data) SELECT ?,name,id,data FROM aws_aurora_sql_rows WHERE cluster_seq=?"} {
		if _, err := tx.Exec(statement, r.Seq, q.clusterSource.Seq); err != nil {
			return err
		}
	}
	return nil
}

// rdsCreateClusterSnapshot is the Record of CreateDBClusterSnapshot for the
// two DB cluster lifecycles of the RDS API. Any other cluster is refused,
// because it never becomes available.
func rdsCreateClusterSnapshot(q *request, tx *sql.Tx, snapshot *row) error {
	name, _ := q.input["DBClusterIdentifier"].(string)
	cluster, found, err := q.docdbCluster(tx, q.region, name)
	if err != nil {
		return err
	}
	if !found || !auroraTracked(cluster.Document) {
		if cluster, err = q.docdbAvailableCluster(tx, name, "available"); err != nil {
			return err
		}
	}
	return q.rdsFillClusterSnapshot(tx, cluster, snapshot)
}

// rdsFillClusterSnapshot gives a new snapshot the settings of its cluster and
// chooses its data. An Aurora cluster must be available here. A cluster
// with CopyTagsToSnapshot gives its tags to the snapshot, unless the request
// names at least one tag, as "Tagging Amazon Neptune resources" states.
func (q *request) rdsFillClusterSnapshot(tx *sql.Tx, cluster row, snapshot *row) error {
	members := append(slices.Clone(rdsClusterSnapshotMembers), "AvailabilityZones")
	if auroraTracked(cluster.Document) {
		status, err := auroraStatus(cluster.Document, q.now())
		if err != nil {
			return err
		}
		if status != "available" {
			return auroraClusterState("The DB cluster %s is %s; a snapshot needs an available cluster.", cluster.Name, status)
		}
		size, digest, err := auroraDigest(tx, cluster.Seq)
		if err != nil {
			return err
		}
		if size > auroraMaxClusterData {
			return &fault{kind: "limit", code: "SnapshotQuotaExceededFault", message: fmt.Sprintf("The DB cluster %s has %d bytes of row data; a snapshot holds at most %d.", cluster.Name, size, auroraMaxClusterData)}
		}
		if err := auroraHoldRoom(tx, size); err != nil {
			return err
		}
		members = append(slices.Clone(rdsClusterSnapshotMembers), rdsClusterRestoredMembers...)
		snapshot.Document[auroraHeld] = map[string]any{"Bytes": size, "SHA256": digest}
		auroraMark(snapshot.Document, "creating", q.now())
		q.clusterSource = &cluster
	} else {
		docdbMark(snapshot.Document, "creating", q.now())
		if docdbEngine(cluster.Document) == "docdb" {
			members = append(members, rdsClusterRestoredMembers...)
			snapshot.Document[docdbHeld] = true
			q.clusterSource = &cluster
		}
	}
	for _, member := range members {
		if value, ok := cluster.Document[member]; ok {
			snapshot.Document[member] = value
		}
	}
	if copied, _ := cluster.Document["CopyTagsToSnapshot"].(bool); copied && len(snapshot.Tags) == 0 {
		snapshot.Tags = maps.Clone(cluster.Tags)
	}
	return nil
}

// rdsFinalClusterSnapshot stores the snapshot that DeleteDBCluster names in the
// transaction of the delete, so a snapshot that cannot be stored leaves the
// cluster and its data. It is the row CreateDBClusterSnapshot would create.
func (q *request) rdsFinalClusterSnapshot(tx *sql.Tx, cluster row) error {
	name, given := q.input["FinalDBSnapshotIdentifier"].(string)
	if !given {
		return nil
	}
	// A snapshot whose key cannot be used could not be restored, and the delete
	// takes the only other copy of the data.
	if docdbEngine(cluster.Document) != "neptune" {
		if err := q.rdsClusterKeyUsable(tx, cluster); err != nil {
			return err
		}
	}
	one := *q
	one.op = &Op{Name: "CreateDBClusterSnapshot", Kind: Create, Resource: "dbClusterSnapshot"}
	one.official = q.b.model.Operations[one.op.Name]
	one.input = map[string]any{"DBClusterSnapshotIdentifier": name, "DBClusterIdentifier": cluster.Name}
	snapshot, _, err := one.prepareCreate(0)
	if err != nil {
		return err
	}
	if err := one.rdsFillClusterSnapshot(tx, cluster, &snapshot); err != nil {
		return err
	}
	if err := insertNewResource(tx, one.resource(), &snapshot, nil); err != nil {
		return err
	}
	if err := q.rdsEvents(tx, snapshot, one.op.Name); err != nil {
		return err
	}
	return one.rdsClusterStored(tx, snapshot)
}

// rdsDeleteClusterSnapshot removes the SQL data of a snapshot with it. A trigger
// does the same for documents.
func rdsDeleteClusterSnapshot(_ *request, tx *sql.Tx, snapshot *row) error {
	return auroraDropData(tx, snapshot.Seq)
}

// rdsHeldSnapshot reads the snapshot a copy or a restore starts from and
// chooses its data. The snapshot must be available and hold data, that of an
// Aurora cluster as it was stored, and a customer managed key it names must be
// usable.
func (q *request) rdsHeldSnapshot(tx *sql.Tx, member string) (row, error) {
	identifier, _ := q.input[member].(string)
	if strings.HasPrefix(identifier, "arn:") && !strings.HasPrefix(identifier, q.docdbARN("dbClusterSnapshot", "")) {
		return row{}, invalid("%s names no DB cluster snapshot of this Region and account, and the simulator uses no other.", member)
	}
	snapshot, err := find(tx, "rds", q.region, "dbClusterSnapshot", "", identifier)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "notfound", code: "DBClusterSnapshotNotFoundFault", message: fmt.Sprintf("DBClusterSnapshot %s not found.", identifier)}
	}
	if err != nil {
		return row{}, err
	}
	stored, holds := snapshot.Document[auroraHeld]
	_, documents := snapshot.Document[docdbHeld]
	if !holds && !documents {
		return row{}, auroraSnapshotState("The DB cluster snapshot %s holds only a configuration and no SQL data or documents: its cluster is neither Aurora nor DocumentDB, or an earlier simulator release stored it. The simulator neither copies nor restores it.", snapshot.Name)
	}
	evaluate := auroraStatus
	if documents {
		evaluate = docdbStatus
	}
	status, err := evaluate(snapshot.Document, q.now())
	if err != nil {
		return row{}, err
	}
	if status != "available" {
		return row{}, auroraSnapshotState("The DB cluster snapshot %s is %s, not available.", snapshot.Name, status)
	}
	if err := q.rdsClusterKeyUsable(tx, snapshot); err != nil {
		return row{}, err
	}
	q.clusterSource = &snapshot
	if documents {
		return snapshot, nil
	}
	held, _ := stored.(map[string]any)
	expected, _ := bkInt(held["Bytes"])
	size, digest, err := auroraDigest(tx, snapshot.Seq)
	if err != nil {
		return row{}, err
	}
	if size != expected || digest == "" || digest != held["SHA256"] {
		return row{}, auroraSnapshotState("The SQL data of the DB cluster snapshot %s is damaged: it is not what the snapshot was stored with.", snapshot.Name)
	}
	return snapshot, nil
}

// rdsClusterKeyUsable requires the customer managed key that a cluster or a
// snapshot names to be usable, as a real final snapshot, restore or copy would. The key
// encrypts nothing here. The AWS managed key of Amazon RDS, which is also the
// key of an encrypted cluster that names none, cannot be disabled.
func (q *request) rdsClusterKeyUsable(tx *sql.Tx, r row) error {
	const managed = "alias/aws/rds"
	key, _ := r.Document["KmsKeyId"].(string)
	if key == "" || key == managed || key == "arn:aws:kms:"+q.region+":"+q.e.cfg.Account+":"+managed {
		return nil
	}
	if q.e.cfg.KMSKeyOrAlias != nil {
		_, exists, enabled, err := q.e.cfg.KMSKeyOrAlias(q.ctx, tx, q.region, key)
		if err != nil {
			return err
		}
		if exists && enabled {
			return nil
		}
	}
	return &fault{kind: "validation", code: "KMSKeyNotAccessibleFault", message: fmt.Sprintf("The KMS key %s of %s is not an enabled key of this Region.", key, r.Name)}
}

func rdsCopyClusterSnapshotInput(input map[string]any) error {
	if err := refuseMembers(input, "InvalidParameterValue", "the simulator copies a DB cluster snapshot only within its Region and account, with its encryption settings.",
		"KmsKeyId", "PreSignedUrl"); err != nil {
		return err
	}
	lowerMember(input, "SourceDBClusterSnapshotIdentifier")
	if err := docdbSnapshotName(input, "TargetDBClusterSnapshotIdentifier", 63); err != nil {
		return err
	}
	return rdsTags(input)
}

// rdsCopyClusterSnapshot takes over everything the copy does not state itself:
// its name, ARN, creation time and lifecycle are its own.
func rdsCopyClusterSnapshot(q *request, tx *sql.Tx, snapshot *row) error {
	source, err := q.rdsHeldSnapshot(tx, "SourceDBClusterSnapshotIdentifier")
	if err != nil {
		return err
	}
	if held, aurora := source.Document[auroraHeld].(map[string]any); aurora {
		size, _ := bkInt(held["Bytes"])
		if err := auroraHoldRoom(tx, size); err != nil {
			return err
		}
		auroraMark(snapshot.Document, "creating", q.now())
	} else {
		docdbMark(snapshot.Document, "creating", q.now())
	}
	snapshot.Document["SourceDBClusterSnapshotArn"] = source.ARN
	rdsMissing(snapshot.Document, source.Document)
	return q.rdsCopyTags(snapshot, source)
}

func rdsRestoreClusterInput(input map[string]any) error {
	if err := refuseMembers(input, "InvalidParameterValue", "a restored DB cluster keeps the encryption settings of its source.", "KmsKeyId"); err != nil {
		return err
	}
	lowerMember(input, "SnapshotIdentifier")
	return rdsCreateCluster(input)
}

// rdsRestoreCluster creates a DB cluster with the data and the settings of a
// snapshot. It has no DB instance, and the Data API of an Aurora cluster is
// disabled like that of every new one; groups, zones, tags and the other
// settings are those of the request, as the restore guide states.
func rdsRestoreCluster(q *request, tx *sql.Tx, cluster *row) error {
	snapshot, err := q.rdsHeldSnapshot(tx, "SnapshotIdentifier")
	if err != nil {
		return err
	}
	for _, member := range []string{"Engine", "EngineVersion", "DatabaseName"} {
		if given, ok := cluster.Document[member]; ok && given != snapshot.Document[member] {
			return invalid("The simulator restores the DB cluster snapshot %s only with its own %s, which is not %v.", snapshot.Name, member, given)
		}
	}
	saved := map[string]any{}
	for _, member := range rdsClusterRestoredMembers {
		if value, ok := snapshot.Document[member]; ok {
			saved[member] = value
		}
	}
	rdsMissing(cluster.Document, saved)
	if docdbTracked(cluster.Document) {
		return nil
	}
	return q.auroraClusterCreating(cluster.Document)
}

const docdbClone = "copy-on-write" // the RestoreType that clones a cluster

// docdbPointInTimeDefaults are the settings that the API reference and the
// guide give their defaults unless the request states them.
var docdbPointInTimeDefaults = []string{"DBClusterParameterGroup", "DeletionProtection", "VpcSecurityGroups", "StorageType", "CopyTagsToSnapshot",
	"IAMDatabaseAuthenticationEnabled", "MonitoringInterval", "MonitoringRoleArn"}

// docdbPointInTimeInput accepts the one time that the simulator can restore.
func docdbPointInTimeInput(input map[string]any) error {
	if latest, _ := input["UseLatestRestorableTime"].(bool); !latest || input["RestoreToTime"] != nil {
		return invalid("The simulator restores only docdb clusters to a point in time and keeps no earlier state of them, so the latest restorable time, which is now, is the only one: set UseLatestRestorableTime to true and omit RestoreToTime.")
	}
	if kind, given := input["RestoreType"].(string); given && kind != "full-copy" && kind != docdbClone {
		return invalid("RestoreType must be full-copy or copy-on-write.")
	}
	if _, named := input["SourceDBClusterIdentifier"]; !named {
		return invalid("SourceDBClusterIdentifier is required.")
	}
	lowerMember(input, "SourceDBClusterIdentifier")
	return rdsRestoreClusterInput(input)
}

// docdbRestoreToPointInTime creates a docdb cluster with the documents that
// another one has at this moment. It keeps the settings of the other cluster
// that the request leaves out, but for those with a documented default.
func docdbRestoreToPointInTime(q *request, tx *sql.Tx, cluster *row) error {
	name, _ := q.input["SourceDBClusterIdentifier"].(string)
	source, found, err := q.docdbCluster(tx, q.region, name)
	if err != nil {
		return err
	}
	if found && docdbEngine(source.Document) != "docdb" {
		return invalid("The simulator restores only docdb clusters to a point in time; %s runs %v.", name, source.Document["Engine"])
	}
	if source, err = q.docdbAvailableCluster(tx, name, "available"); err != nil {
		return err
	}
	if q.input["RestoreType"] == docdbClone {
		members, err := docdbMembers(tx, source)
		if err != nil {
			return err
		}
		if len(members) == 0 {
			return docdbClusterState(fmt.Sprintf("The cluster %s has no instance; only a cluster with at least one can be cloned.", name))
		}
	}
	if err := q.rdsClusterKeyUsable(tx, source); err != nil {
		return err
	}
	docdbMark(cluster.Document, "creating", q.now())
	saved := maps.Clone(source.Document)
	for _, member := range docdbPointInTimeDefaults {
		delete(saved, member)
	}
	rdsMissing(cluster.Document, saved)
	q.clusterSource = &source
	return nil
}
