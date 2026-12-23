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
// the restore of an Aurora DB cluster.
//
// The snapshot of an Aurora DB cluster holds the tables and rows that the RDS
// Data API keeps for the cluster. They are copied in the transaction that
// stores the snapshot, under the row of the snapshot instead of the row of the
// cluster, so they are the data of one moment, they outlive the cluster and
// they are deleted with the snapshot. No DocumentDB or Neptune data plane
// exists, so the snapshot of such a cluster holds only its configuration.

const (
	// auroraHeld is stored beside the official snapshot members and never
	// projected: the size and the SHA-256 of the SQL data a snapshot holds. A
	// snapshot without it holds none: an earlier release stored it, or its
	// cluster is not Aurora.
	auroraHeld = "SimulatorAuroraData"
	// auroraMaxHeldData bounds the row data of all DB cluster snapshots of the
	// simulator. It is a simulator limit, not an AWS quota.
	auroraMaxHeldData = 64 << 20
)

var (
	// rdsClusterSnapshotMembers are the settings every cluster snapshot takes
	// from its cluster.
	rdsClusterSnapshotMembers = []string{"Engine", "EngineVersion", "ClusterCreateTime", "MasterUsername", "StorageEncrypted", "KmsKeyId", "StorageType",
		"IAMDatabaseAuthenticationEnabled"}
	// auroraRestoredMembers are the settings a restored cluster takes from the
	// snapshot. DatabaseName and BackupRetentionPeriod are no members of the
	// official DBClusterSnapshot, so they are stored without being projected.
	auroraRestoredMembers = []string{"EngineVersion", "EngineMode", "MasterUsername", "DatabaseName", "BackupRetentionPeriod", "StorageEncrypted", "KmsKeyId",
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

// auroraStored copies the SQL data that Record chose for a new cluster or
// snapshot, once its row exists.
func (q *request) auroraStored(tx *sql.Tx, r row) error {
	if q.auroraSource == 0 {
		return nil
	}
	for _, statement := range []string{
		"INSERT INTO aws_aurora_sql_tables(cluster_seq,name,columns,next_id) SELECT ?,name,columns,next_id FROM aws_aurora_sql_tables WHERE cluster_seq=?",
		"INSERT INTO aws_aurora_sql_rows(cluster_seq,name,id,data) SELECT ?,name,id,data FROM aws_aurora_sql_rows WHERE cluster_seq=?"} {
		if _, err := tx.Exec(statement, r.Seq, q.auroraSource); err != nil {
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
// chooses the SQL data of an Aurora cluster, which must be available. A cluster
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
		members = append(slices.Clone(rdsClusterSnapshotMembers), auroraRestoredMembers...)
		snapshot.Document[auroraHeld] = map[string]any{"Bytes": size, "SHA256": digest}
		auroraMark(snapshot.Document, "creating", q.now())
		q.auroraSource = cluster.Seq
	} else {
		docdbMark(snapshot.Document, "creating", q.now())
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
	if auroraTracked(cluster.Document) {
		if err := q.auroraKeyUsable(tx, cluster); err != nil {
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
	return one.auroraStored(tx, snapshot)
}

// rdsDeleteClusterSnapshot removes the SQL data of a snapshot with it.
func rdsDeleteClusterSnapshot(_ *request, tx *sql.Tx, snapshot *row) error {
	return auroraDropData(tx, snapshot.Seq)
}

// auroraHeldSnapshot reads the snapshot a copy or a restore starts from and
// chooses its SQL data. The snapshot must be available and hold the data it was
// stored with, and a customer managed key it names must be usable.
func (q *request) auroraHeldSnapshot(tx *sql.Tx, member string) (row, error) {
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
	if !holds {
		return row{}, auroraSnapshotState("The DB cluster snapshot %s holds only a configuration and no SQL data: its cluster is not Aurora, or an earlier simulator release stored it. The simulator neither copies nor restores it.", snapshot.Name)
	}
	status, err := auroraStatus(snapshot.Document, q.now())
	if err != nil {
		return row{}, err
	}
	if status != "available" {
		return row{}, auroraSnapshotState("The DB cluster snapshot %s is %s, not available.", snapshot.Name, status)
	}
	if err := q.auroraKeyUsable(tx, snapshot); err != nil {
		return row{}, err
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
	q.auroraSource = snapshot.Seq
	return snapshot, nil
}

// auroraKeyUsable requires the customer managed key that a cluster or a snapshot
// names to be usable, as a real final snapshot, restore or copy would. The key
// encrypts nothing here. The AWS managed key of Amazon RDS, which is also the
// key of an encrypted cluster that names none, cannot be disabled.
func (q *request) auroraKeyUsable(tx *sql.Tx, r row) error {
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

func auroraCopySnapshotInput(input map[string]any) error {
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

// auroraCopySnapshot takes over everything the copy does not state itself: its
// name, ARN, creation time and lifecycle are its own.
func auroraCopySnapshot(q *request, tx *sql.Tx, snapshot *row) error {
	source, err := q.auroraHeldSnapshot(tx, "SourceDBClusterSnapshotIdentifier")
	if err != nil {
		return err
	}
	size, _ := bkInt(source.Document[auroraHeld].(map[string]any)["Bytes"])
	if err := auroraHoldRoom(tx, size); err != nil {
		return err
	}
	auroraMark(snapshot.Document, "creating", q.now())
	snapshot.Document["SourceDBClusterSnapshotArn"] = source.ARN
	rdsMissing(snapshot.Document, source.Document)
	return q.rdsCopyTags(snapshot, source)
}

func auroraRestoreInput(input map[string]any) error {
	if err := refuseMembers(input, "InvalidParameterValue", "a restored DB cluster keeps the encryption settings of its snapshot.", "KmsKeyId"); err != nil {
		return err
	}
	lowerMember(input, "SnapshotIdentifier")
	return rdsCreateCluster(input)
}

// auroraRestoreCluster creates an Aurora DB cluster with the SQL data and the
// settings of a snapshot. It has no DB instance, and its Data API is disabled
// like that of every new cluster; groups, zones, tags and the other settings are
// those of the request, as the restore guide states.
func auroraRestoreCluster(q *request, tx *sql.Tx, cluster *row) error {
	snapshot, err := q.auroraHeldSnapshot(tx, "SnapshotIdentifier")
	if err != nil {
		return err
	}
	for _, member := range []string{"Engine", "EngineVersion", "DatabaseName"} {
		if given, ok := cluster.Document[member]; ok && given != snapshot.Document[member] {
			return invalid("The simulator restores the DB cluster snapshot %s only with its own %s, which is not %v.", snapshot.Name, member, given)
		}
	}
	saved := map[string]any{}
	for _, member := range auroraRestoredMembers {
		if value, ok := snapshot.Document[member]; ok {
			saved[member] = value
		}
	}
	rdsMissing(cluster.Document, saved)
	return q.auroraClusterCreating(cluster.Document)
}
