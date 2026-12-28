package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Stop, start and reboot of a DB instance, and manual DB snapshots.
//
// No database engine runs behind an instance of Db2, MariaDB, MySQL, Oracle,
// PostgreSQL or SQL Server, so such an instance is never available: it is
// creating or starting because no engine ever comes up, or stopped, which is
// what it really is. An instance of Aurora, DocumentDB or Neptune follows the
// lifecycle of its cluster, whose operations stop, start and snapshot it. A
// DB snapshot stores the configuration of an instance and holds no data.

const (
	// rdsStopLimit is the rule of "Stopping an Amazon RDS DB instance
	// temporarily": after seven consecutive days RDS starts the instance.
	// The guides of the cluster engines state the same rule.
	rdsStopLimit = docdbAutoStart
	// rdsSnapshotTransition is how long a DB snapshot is creating, as for a
	// DB cluster snapshot. It is a simulator choice, not an AWS duration.
	rdsSnapshotTransition = auroraTransition
	// rdsSnapshotLimit is "Manual snapshots: 100" per Region of "Quotas and
	// constraints for Amazon RDS".
	rdsSnapshotLimit = 100
	// rdsSourceTags is stored beside the official snapshot members and never
	// projected: the tags of the DB instance when the snapshot was taken,
	// which RestoreDBInstanceFromDBSnapshot gives to the restored instance.
	rdsSourceTags = "SimulatorSourceTags"
)

var (
	rdsSnapshotTypes = append(slices.Clone(docdbSnapshotTypes), "awsbackup")
	// rdsRestoredMembers are the settings a snapshot keeps and a restored
	// instance takes when the request leaves them out. The official DBSnapshot
	// reports most of them; the others are stored without being projected.
	rdsRestoredMembers = []string{"AllocatedStorage", "BackupRetentionPeriod", "CharacterSetName", "DBInstanceClass", "DBName", "DedicatedLogVolume", "Engine",
		"EngineVersion", "Iops", "KmsKeyId", "LicenseModel", "MasterUsername", "MultiTenant", "NcharCharacterSetName", "ProcessorFeatures", "StorageEncrypted",
		"StorageThroughput", "StorageType", "Timezone"}
	// rdsStoppedMembers are the members ModifyDBInstance takes while the
	// instance is stopped: its class, option group and DB parameter group.
	rdsStoppedMembers = []string{"DBInstanceIdentifier", "ApplyImmediately", "DBInstanceClass", "DBParameterGroups", "OptionGroupMemberships"}
)

// rdsSnapshotMember is the name a DBSnapshot gives to a DBInstance member.
func rdsSnapshotMember(member string) string {
	if member == "StorageEncrypted" {
		return "Encrypted"
	}
	return member
}

func rdsInstanceState(message string, args ...any) error {
	return &fault{kind: "conflict", code: "InvalidDBInstanceStateFault", message: fmt.Sprintf(message, args...)}
}

// rdsInstanceAt starts an instance that has been stopped for seven days.
// Starting is where it stays, because no database engine comes up.
func rdsInstanceAt(document map[string]any, now time.Time) {
	text, _ := document["AutomaticRestartTime"].(string)
	if due, err := time.Parse(time.RFC3339Nano, text); err == nil && !now.Before(due) {
		rdsMarkStarting(document)
	}
}

func rdsMarkStarting(document map[string]any) {
	document["DBInstanceStatus"] = "starting"
	delete(document, "AutomaticRestartTime")
}

func rdsSnapshotAt(document map[string]any, now time.Time) {
	text, _ := document["SnapshotCreateTime"].(string)
	if created, err := time.Parse(time.RFC3339Nano, text); err == nil && now.Sub(created) >= rdsSnapshotTransition {
		document["Status"], document["PercentProgress"] = "available", int64(100)
	}
}

// rdsClusterInstance reports whether the DB cluster operations stop, start and
// snapshot an instance, instead of the DB instance operations.
func rdsClusterInstance(document map[string]any) bool {
	_, named := document["DBClusterIdentifier"]
	return named || auroraEngine(document) || docdbEngine(document) != ""
}

// rdsNamed authorizes an operation on every resource its request names, for an
// operation whose service authorization reference lists several resource types.
// Each target is a resource kind and the path of the member that names it.
func rdsNamed(targets ...[2]string) func(*request) []string {
	return func(q *request) []string {
		arns := []string{}
		for _, target := range targets {
			for _, name := range refValues(q.input, target[1]) {
				if !strings.HasPrefix(name, "arn:") {
					name = q.docdbARN(target[0], name)
				}
				arns = append(arns, name)
			}
		}
		return arns
	}
}

// rdsStopInput and rdsDeleteInstanceInput name the snapshot to take first.
func rdsStopInput(input map[string]any) error {
	lowerMember(input, "DBInstanceIdentifier")
	return docdbSnapshotName(input, "DBSnapshotIdentifier", 255)
}

// A delete may leave both snapshot members out, which skips the snapshot: the
// DocumentDB model has no SkipFinalSnapshot. An explicit false still needs the
// snapshot identifier.
func rdsDeleteInstanceInput(input map[string]any) error {
	lowerMember(input, "DBInstanceIdentifier")
	if err := docdbSnapshotName(input, "FinalDBSnapshotIdentifier", 255); err != nil {
		return err
	}
	skip, given := input["SkipFinalSnapshot"].(bool)
	_, final := input["FinalDBSnapshotIdentifier"]
	if skip && final {
		return invalid("FinalDBSnapshotIdentifier cannot be combined with SkipFinalSnapshot true.")
	}
	if given && !skip && !final {
		return invalid("SkipFinalSnapshot is false, so FinalDBSnapshotIdentifier is required.")
	}
	return nil
}

func rdsRebootInput(input map[string]any) error {
	lowerMember(input, "DBInstanceIdentifier")
	if forced, _ := input["ForceFailover"].(bool); forced {
		return invalid("ForceFailover needs a standby in another Availability Zone, which no simulated DB instance has.")
	}
	return nil
}

// rdsStopGuard allows a stop in every state but stopped. AWS stops only an
// available instance; no engine runs here, so stopped is true at once.
func rdsStopGuard(q *request, instance row, _ *row) error {
	if err := rdsStackOwned(instance); err != nil {
		return err
	}
	if err := q.rdsFinalSnapshotGuard(instance, "DBSnapshotIdentifier"); err != nil {
		return err
	}
	engine, _ := instance.Document["Engine"].(string)
	mirrored, _ := instance.Document["MultiAZ"].(bool)
	switch {
	case rdsClusterInstance(instance.Document):
		return invalid("The DB instance %s belongs to a DB cluster, which is stopped as a whole.", instance.Name)
	case instance.Document["DBInstanceStatus"] == "stopped":
		return rdsInstanceState("The DB instance %s is already stopped.", instance.Name)
	case mirrored && strings.HasPrefix(engine, "sqlserver-"):
		return rdsInstanceState("RDS for SQL Server does not stop the Multi-AZ DB instance %s.", instance.Name)
	}
	return nil
}

func rdsStartGuard(_ *request, instance row, _ *row) error {
	if err := rdsStackOwned(instance); err != nil {
		return err
	}
	if rdsClusterInstance(instance.Document) {
		return invalid("The DB instance %s belongs to a DB cluster, which is started as a whole.", instance.Name)
	}
	if status := instance.Document["DBInstanceStatus"]; status != "stopped" {
		return rdsInstanceState("The DB instance %s is %v; only a stopped DB instance can be started.", instance.Name, status)
	}
	return nil
}

// rdsRebootGuard needs an available instance, which only the lifecycles of
// Aurora, DocumentDB and Neptune produce. The update transaction checks their
// state again.
func rdsRebootGuard(q *request, instance row, _ *row) error {
	if err := rdsStackOwned(instance); err != nil {
		return err
	}
	var status string
	var err error
	if auroraTracked(instance.Document) {
		status, err = auroraStatus(instance.Document, q.now())
	} else {
		status, err = docdbInstanceStatus(q.readStore(), instance, q.now())
	}
	if err == nil && status != "available" {
		return rdsInstanceState("The DB instance %s is %s; only an available DB instance can be rebooted.", instance.Name, status)
	}
	return err
}

func rdsModifyGuard(q *request, instance row, _ *row) error {
	if err := rdsStackOwned(instance); err != nil {
		return err
	}
	if protected, _ := q.input["DeletionProtection"].(bool); protected && rdsClusterInstance(instance.Document) {
		return rdsClusterProtection()
	}
	if name, renamed := q.input["NewDBInstanceIdentifier"].(string); renamed {
		if err := q.rdsRenameGuard(instance, name); err != nil {
			return err
		}
	}
	if instance.Document["DBInstanceStatus"] != "stopped" {
		return nil
	}
	for member := range q.input {
		if !slices.Contains(rdsStoppedMembers, member) {
			return rdsInstanceState("The DB instance %s is stopped; until it is started only its instance class, option group and DB parameter group can be modified.", instance.Name)
		}
	}
	return nil
}

// rdsRenameGuard also needs the action on the new ARN, so that a permission for
// some names cannot take another one; the service authorization reference does
// not say which db resource it means. The local PostgreSQL process is bound to
// the name of its instance.
func (q *request) rdsRenameGuard(instance row, name string) error {
	if err := q.authorizeAction("rds:ModifyDBInstance", q.docdbARN("dbInstance", name)); err != nil {
		return err
	}
	if name == instance.Name {
		return q.resource().exists(name)
	}
	if owner := q.e.ownedPrivateRDS; owner != nil && owner.owns(instance) {
		return rdsInstanceState("The DB instance %s runs the local PostgreSQL process, which keeps its name.", instance.Name)
	}
	return nil
}

// rdsModified reboots a renamed instance that has a lifecycle, as "Renaming a
// DB instance" describes. Another instance runs nothing that could reboot.
func rdsModified(q *request, tx *sql.Tx, instance *row) error {
	if _, renamed := q.input["NewDBInstanceIdentifier"]; !renamed || !auroraTracked(instance.Document) && !docdbTracked(instance.Document) {
		return nil
	}
	if err := q.rdsEvents(tx, *instance, "RebootDBInstance"); err != nil {
		return err
	}
	return rdsReboot(q, tx, instance)
}

func rdsClusterProtection() error {
	return invalid("DeletionProtection does not apply to an instance of a DB cluster: set it on the DB cluster.")
}

// rdsUnprotected refuses to delete an instance or a cluster with deletion
// protection. deleteRow calls it, so that no way of deleting one can miss it.
// The API reference gives the refusal no error code; this is the common error
// that callers of AWS report for it.
func rdsUnprotected(r row) error {
	if protected, _ := r.Document["DeletionProtection"].(bool); r.Service != "rds" || !protected {
		return nil
	}
	kind := map[string]string{"dbInstance": "DB Instance", "dbCluster": "Cluster"}[r.Kind]
	return &fault{kind: "missing", code: "InvalidParameterCombination", message: fmt.Sprintf("Cannot delete protected %s, please disable deletion protection and try again.", kind)}
}

// rdsDeleteGuard refuses a protected instance before its local PostgreSQL
// process is stopped, which happens ahead of the delete.
func rdsDeleteGuard(q *request, instance row, _ *row) error {
	if err := rdsStackOwned(instance); err != nil {
		return err
	}
	if err := rdsUnprotected(instance); err != nil {
		return err
	}
	return q.rdsFinalSnapshotGuard(instance, "FinalDBSnapshotIdentifier")
}

// rdsFinalSnapshotGuard checks the snapshot that a stop or a delete takes
// first. The service authorization reference makes both depend on
// rds:CreateDBSnapshot, which it lists for the instance and the snapshot.
func (q *request) rdsFinalSnapshotGuard(instance row, member string) error {
	name, given := q.input[member].(string)
	if !given {
		return nil
	}
	for _, arn := range []string{instance.ARN, q.docdbARN("dbSnapshot", name)} {
		if err := q.authorizeAction("rds:CreateDBSnapshot", arn); err != nil {
			return err
		}
	}
	return q.rdsSnapshottable(instance)
}

func (q *request) rdsSnapshottable(instance row) error {
	if err := rdsStackOwned(instance); err != nil {
		return err
	}
	if rdsClusterInstance(instance.Document) {
		return invalid("The DB instance %s belongs to a DB cluster, whose snapshots are DB cluster snapshots.", instance.Name)
	}
	if owner := q.e.ownedPrivateRDS; owner != nil && owner.owns(instance) {
		return rdsInstanceState("The DB instance %s runs the local PostgreSQL process, whose data the simulator cannot put into a snapshot.", instance.Name)
	}
	return nil
}

func rdsStop(q *request, tx *sql.Tx, instance *row) error {
	if err := q.rdsFinalSnapshot(tx, *instance, "DBSnapshotIdentifier"); err != nil {
		return err
	}
	instance.Document["DBInstanceStatus"] = "stopped"
	instance.Document["AutomaticRestartTime"] = q.now().Add(rdsStopLimit).Format(time.RFC3339Nano)
	return nil
}

func rdsStart(_ *request, _ *sql.Tx, instance *row) error {
	rdsMarkStarting(instance.Document)
	return nil
}

func rdsReboot(q *request, _ *sql.Tx, instance *row) error {
	if auroraTracked(instance.Document) {
		auroraMark(instance.Document, "rebooting", q.now())
	} else {
		docdbMark(instance.Document, "rebooting", q.now())
	}
	return nil
}

func rdsDeleteInstance(q *request, tx *sql.Tx, instance *row) error {
	return q.rdsFinalSnapshot(tx, *instance, "FinalDBSnapshotIdentifier")
}

// rdsFinalSnapshot stores the snapshot a stop or a delete names in the same
// transaction, so a snapshot that cannot be stored leaves the instance as it
// was. It is the row CreateDBSnapshot would create.
func (q *request) rdsFinalSnapshot(tx *sql.Tx, instance row, member string) error {
	name, given := q.input[member].(string)
	if !given {
		return nil
	}
	one := *q
	one.op = &Op{Name: "CreateDBSnapshot", Kind: Create, Resource: "dbSnapshot"}
	one.official = q.b.model.Operations[one.op.Name]
	one.input = map[string]any{"DBSnapshotIdentifier": name, "DBInstanceIdentifier": instance.Name}
	snapshot, _, err := one.prepareCreate(0)
	if err != nil {
		return err
	}
	rdsFillSnapshot(instance, &snapshot)
	if err := insertNewResource(tx, one.resource(), &snapshot, nil); err != nil {
		return err
	}
	return q.rdsEvents(tx, snapshot, one.op.Name)
}

// rdsFillSnapshot copies the configuration of an instance into its snapshot.
// An instance with CopyTagsToSnapshot gives its tags to the snapshot, unless
// the request names at least one tag ("Tagging Amazon RDS resources").
func rdsFillSnapshot(instance row, snapshot *row) {
	for _, member := range slices.Concat(rdsRestoredMembers, []string{"AvailabilityZone", "DbiResourceId", "IAMDatabaseAuthenticationEnabled", "InstanceCreateTime"}) {
		if value, ok := instance.Document[member]; ok {
			snapshot.Document[rdsSnapshotMember(member)] = value
		}
	}
	for _, name := range refValues(instance.Document, "OptionGroupMemberships[].OptionGroupName") {
		snapshot.Document["OptionGroupName"] = name
	}
	snapshot.Document[rdsSourceTags] = instance.Tags
	if copied, _ := instance.Document["CopyTagsToSnapshot"].(bool); copied && len(snapshot.Tags) == 0 {
		snapshot.Tags = maps.Clone(instance.Tags)
	}
}

func rdsCreateSnapshotInput(input map[string]any) error {
	lowerMember(input, "DBInstanceIdentifier")
	if err := docdbSnapshotName(input, "DBSnapshotIdentifier", 255); err != nil {
		return err
	}
	return rdsTags(input)
}

func rdsCreateSnapshot(q *request, tx *sql.Tx, snapshot *row) error {
	name, _ := q.input["DBInstanceIdentifier"].(string)
	instance, err := findBy(tx, "rds", q.region, "dbInstance", "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return &fault{kind: "notfound", code: "DBInstanceNotFoundFault", message: fmt.Sprintf("DBInstance %s not found.", name)}
	}
	if err != nil {
		return err
	}
	if err := q.rdsSnapshottable(instance); err != nil {
		return err
	}
	rdsFillSnapshot(instance, snapshot)
	return nil
}

// rdsAvailableSnapshot reads the snapshot a copy or a restore starts from.
func (q *request) rdsAvailableSnapshot(tx *sql.Tx, member string) (row, error) {
	identifier, _ := q.input[member].(string)
	if strings.HasPrefix(identifier, "arn:") && !strings.HasPrefix(identifier, q.docdbARN("dbSnapshot", "")) {
		return row{}, invalid("%s names no DB snapshot of this Region and account, and the simulator uses no other.", member)
	}
	snapshot, err := find(tx, "rds", q.region, "dbSnapshot", "", identifier)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "notfound", code: "DBSnapshotNotFoundFault", message: fmt.Sprintf("DBSnapshot %s not found.", identifier)}
	}
	if err != nil {
		return row{}, err
	}
	rdsSnapshotAt(snapshot.Document, q.now())
	return snapshot, rdsSnapshotAvailable(q, snapshot, nil)
}

// rdsSnapshotAvailable is also the Guard of DeleteDBSnapshot, which the API
// reference allows only for an available snapshot.
func rdsSnapshotAvailable(_ *request, snapshot row, _ *row) error {
	if status := snapshot.Document["Status"]; status != "available" {
		return &fault{kind: "conflict", code: "InvalidDBSnapshotStateFault", message: fmt.Sprintf("The DB snapshot %s is %v, not available.", snapshot.Name, status)}
	}
	return nil
}

func rdsCopySnapshotInput(input map[string]any) error {
	if err := refuseMembers(input, "InvalidParameterValue", "the simulator copies a DB snapshot only within its Region and account, with its encryption and option group.",
		"KmsKeyId", "PreSignedUrl", "OptionGroupName", "CopyOptionGroup", "SnapshotTarget", "SnapshotAvailabilityZone", "TargetCustomAvailabilityZone"); err != nil {
		return err
	}
	lowerMember(input, "SourceDBSnapshotIdentifier")
	if err := docdbSnapshotName(input, "TargetDBSnapshotIdentifier", 255); err != nil {
		return err
	}
	return rdsTags(input)
}

// rdsCopySnapshot takes over everything the copy does not state itself: its
// name, ARN, creation time and state are its own.
func rdsCopySnapshot(q *request, tx *sql.Tx, snapshot *row) error {
	source, err := q.rdsAvailableSnapshot(tx, "SourceDBSnapshotIdentifier")
	if err != nil {
		return err
	}
	delete(snapshot.Document, "OriginalSnapshotCreateTime")
	rdsMissing(snapshot.Document, source.Document)
	return q.rdsCopyTags(snapshot, source)
}

// rdsCopyTags gives a snapshot copy the tags of its source with CopyTags; a tag
// of the request replaces one with the same key.
func (q *request) rdsCopyTags(snapshot *row, source row) error {
	if copied, _ := q.input["CopyTags"].(bool); copied {
		tags := maps.Clone(source.Tags)
		maps.Copy(tags, snapshot.Tags)
		if len(tags) > q.tagLimit() {
			return &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", q.tagLimit())}
		}
		snapshot.Tags = tags
	}
	return nil
}

// rdsMissing copies the members a document does not hold yet.
func rdsMissing(document, from map[string]any) {
	for member, value := range from {
		if _, own := document[member]; !own {
			document[member] = value
		}
	}
}

func rdsDescribeSnapshotsInput(input map[string]any) error {
	if err := rdsDescribe("DBSnapshotIdentifier")(input); err != nil {
		return err
	}
	lowerMember(input, "DBInstanceIdentifier")
	if kind, ok := input["SnapshotType"].(string); ok && !slices.Contains(rdsSnapshotTypes, kind) {
		return invalid("SnapshotType must be one of %s.", strings.Join(rdsSnapshotTypes, ", "))
	}
	return nil
}

func rdsRestoreInput(input map[string]any) error {
	if _, named := input["DBSnapshotIdentifier"]; !named {
		return invalid("DBSnapshotIdentifier is required: the simulator restores a DB instance only from a DB snapshot.")
	}
	lowerMember(input, "DBSnapshotIdentifier")
	if err := refuseMembers(input, "InvalidParameterValue", "the simulator restores only a DB instance of its Region from a DB snapshot.",
		"DBClusterSnapshotIdentifier", "BackupTarget", "CustomIamInstanceProfile"); err != nil {
		return err
	}
	if zones, _ := input["MultiAZ"].(bool); zones && input["AvailabilityZone"] != nil {
		return invalid("AvailabilityZone cannot be specified for a Multi-AZ DB instance.")
	}
	return rdsCreateInstance(input)
}

func rdsStorage(value any) int64 {
	size, _ := bkInt(value)
	return size
}

// rdsRestoreInstance creates the instance from the configuration a snapshot
// kept. Like every instance without an engine it stays creating. The groups,
// zones and windows of the source are not restored, as the guide states.
func rdsRestoreInstance(q *request, tx *sql.Tx, instance *row) error {
	snapshot, err := q.rdsAvailableSnapshot(tx, "DBSnapshotIdentifier")
	if err != nil {
		return err
	}
	engine, _ := snapshot.Document["Engine"].(string)
	if given, ok := instance.Document["Engine"]; ok && given != engine {
		return invalid("The DB snapshot %s is of engine %s; the simulator restores it only to the same engine.", snapshot.Name, engine)
	}
	sqlServer := strings.HasPrefix(engine, "sqlserver-")
	if _, named := instance.Document["DBName"]; named && !sqlServer && !strings.HasPrefix(engine, "oracle-") {
		return invalid("DBName applies only to a restored Oracle or SQL Server DB instance.")
	}
	if storage, given := instance.Document["AllocatedStorage"]; given {
		if sqlServer {
			return invalid("AllocatedStorage isn't valid when a SQL Server DB instance is restored.")
		}
		if saved, ok := snapshot.Document["AllocatedStorage"]; ok && rdsStorage(storage) < rdsStorage(saved) {
			return invalid("AllocatedStorage cannot be less than the %v GiB of the DB snapshot.", saved)
		}
	}
	saved := map[string]any{}
	for _, member := range rdsRestoredMembers {
		if value, ok := snapshot.Document[rdsSnapshotMember(member)]; ok {
			saved[member] = value
		}
	}
	rdsMissing(instance.Document, saved)
	if tags, _ := snapshot.Document[rdsSourceTags].(map[string]any); len(instance.Tags) == 0 {
		for key, value := range tags {
			instance.Tags[key], _ = value.(string)
		}
	}
	rdsOmitUnappliedInstanceGroupStatuses(instance.Document)
	if err := q.rdsEvent(tx, snapshot, 0, "RDS-EVENT-0043", snapshot.Name); err != nil {
		return err
	}
	return q.checkRDSPrivatePostgresTopology(tx, *instance)
}
