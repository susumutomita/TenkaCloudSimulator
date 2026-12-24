package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Amazon ElastiCache lifecycle: the status of cache clusters, replication
// groups and snapshots is evaluated on every read against the engine clock,
// and no timer ever writes a row. A snapshot is the stored configuration of
// its source at the moment it was taken, without the keys.

const (
	// elastiCacheTransitionMS is how long creating, modifying and
	// snapshotting last. It is a simulator choice, not an AWS duration.
	elastiCacheTransitionMS = 3000
	// elastiCacheNodeQuota is "Nodes per Region" of the Amazon ElastiCache
	// endpoints and quotas page.
	elastiCacheNodeQuota = 300
	// Simulator choices: the quotas page states no number for these.
	elastiCacheGroupLimit    = 50
	elastiCacheSnapshotLimit = 100

	// Stored beside the official members and never projected: the transition
	// a write started and when it started.
	elastiCacheTransition = "SimulatorTransition"
	elastiCacheSince      = "SimulatorTransitionSince"
)

// elastiCacheStatus names the status member of each kind with a lifecycle,
// elastiCacheCreated the stored creation time that starts it.
var (
	elastiCacheStatus  = map[string]string{"cacheCluster": "CacheClusterStatus", "replicationGroup": "Status", "snapshot": "SnapshotStatus"}
	elastiCacheCreated = map[string]string{"cacheCluster": "CacheClusterCreateTime", "replicationGroup": "ReplicationGroupCreateTime"}
	elastiCacheBusy    = map[string]string{"cacheCluster": "InvalidCacheClusterStateFault", "replicationGroup": "InvalidReplicationGroupStateFault", "snapshot": "InvalidSnapshotStateFault"}
	elastiCacheMissing = map[string]string{"cacheCluster": "CacheClusterNotFoundFault", "replicationGroup": "ReplicationGroupNotFoundFault"}
)

func elastiCacheTime(value any) (time.Time, error) {
	text, _ := value.(string)
	return time.Parse(time.RFC3339Nano, text)
}

// elastiCacheState evaluates the lifecycle of a stored document at a time.
// A document whose timestamps or transition cannot be read is reported, not
// guessed.
func elastiCacheState(kind string, document map[string]any, now time.Time) (string, error) {
	if member := elastiCacheCreated[kind]; member != "" {
		created, err := elastiCacheTime(document[member])
		if err != nil {
			return "", errors.New("stored ElastiCache " + kind + " has no readable creation time")
		}
		if now.Sub(created) < elastiCacheTransitionMS*time.Millisecond {
			return "creating", nil
		}
	}
	transition, present := document[elastiCacheTransition]
	if !present {
		if kind == "snapshot" {
			return "", errors.New("stored ElastiCache snapshot has no creation record")
		}
		return "available", nil
	}
	since, err := elastiCacheTime(document[elastiCacheSince])
	if err != nil || transition != "creating" && transition != "modifying" && transition != "snapshotting" {
		return "", errors.New("stored ElastiCache " + kind + " has an unreadable transition")
	}
	if now.Sub(since) < elastiCacheTransitionMS*time.Millisecond {
		return transition.(string), nil
	}
	return "available", nil
}

// elastiCacheView writes the evaluated status into a response document. A
// delete answers with the resource as it leaves: deleting.
func (q *request) elastiCacheView(kind string, r row, document map[string]any) {
	member := elastiCacheStatus[kind]
	if member == "" {
		return
	}
	if q.op.Kind == Delete {
		document[member] = "deleting"
		return
	}
	state, err := elastiCacheState(kind, document, q.now())
	if err != nil {
		q.cacheErr = err
		return
	}
	document[member] = state
	q.elastiCacheEndpoint(kind, r, document)
}

// elastiCacheGuarded runs a generic read and fails it when a listed row
// could not be evaluated, so a damaged row is never shown with a made-up
// status.
func elastiCacheGuarded(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err == nil && q.cacheErr != nil {
		return nil, q.cacheErr
	}
	// DescribeSnapshots models two not-found faults; a missing SnapshotName
	// is the snapshot one.
	var f *fault
	if errors.As(err, &f) && f.kind == "notfound" && q.op.Resource == "snapshot" {
		f.code = "SnapshotNotFoundFault"
	}
	return out, err
}

// elastiCacheModify runs the generic update. A request that lost a race for
// the row sees what the winner left: a resource that is not available.
func elastiCacheModify(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	var f *fault
	if errors.As(err, &f) && f.kind == "conflict" && f.code == "" {
		f.code = elastiCacheBusy[q.op.Resource]
	}
	return out, err
}

func elastiCacheRequireAvailable(kind string, document map[string]any, now time.Time) error {
	state, err := elastiCacheState(kind, document, now)
	if err != nil {
		return err
	}
	if state != "available" {
		return &fault{kind: "conflict", code: elastiCacheBusy[kind], message: fmt.Sprintf("The resource is %s; this operation requires available.", state)}
	}
	return nil
}

func elastiCacheNodesOf(document map[string]any) int {
	if n, ok := Number(document["NumCacheNodes"]); ok {
		return int(n)
	}
	return 1
}

// elastiCacheNodeBudget applies the documented Nodes per Region quota inside
// the write transaction. A cluster that names no NumCacheNodes counts as one.
func elastiCacheNodeBudget(tx querier, r row) error {
	rows, err := list(tx, r.Service, r.Region, "cacheCluster", "")
	if err != nil {
		return err
	}
	total := elastiCacheNodesOf(r.Document)
	for _, other := range rows {
		if other.ARN != r.ARN {
			total += elastiCacheNodesOf(other.Document)
		}
	}
	if total > elastiCacheNodeQuota {
		return &fault{kind: "limit", code: "NodeQuotaForCustomerExceededFault", message: fmt.Sprintf("The Region would hold %d cache nodes; the quota is %d nodes per Region.", total, elastiCacheNodeQuota)}
	}
	return nil
}

func elastiCacheGroupBudget(tx querier, r row) error {
	rows, err := list(tx, r.Service, r.Region, "replicationGroup", "")
	if err != nil {
		return err
	}
	if len(rows) >= elastiCacheGroupLimit {
		return &fault{kind: "limit", code: "ClusterQuotaForCustomerExceededFault", message: fmt.Sprintf("The simulator holds at most %d replication groups per Region.", elastiCacheGroupLimit)}
	}
	return nil
}

// elastiCacheModifiable is the CheckUpdate of the Modify operations: the row
// that is about to be replaced must be available at the time the update
// stamped, and a cluster must stay inside the node quota.
func elastiCacheModifiable(kind string) func(querier, row, row) error {
	return func(tx querier, previous, next row) error {
		// The update stamped this member itself, so it always parses.
		now, _ := elastiCacheTime(next.Document[elastiCacheSince])
		if err := elastiCacheRequireAvailable(kind, previous.Document, now); err != nil {
			return err
		}
		// A request that adds no node cannot exceed the quota, so a Region
		// that an earlier release left above it can still be modified or shrunk.
		if kind == "cacheCluster" && elastiCacheNodesOf(next.Document) > elastiCacheNodesOf(previous.Document) {
			return elastiCacheNodeBudget(tx, next)
		}
		return nil
	}
}

func elastiCacheSnapshotDeletable(q *request, _ querier, r row) error {
	return elastiCacheRequireAvailable("snapshot", r.Document, q.now())
}

// elastiCacheSnapshotName applies the simulator's snapshot name rule. The
// pinned model states no constraint for SnapshotName, so the rule of the
// other ElastiCache identifiers is used with a length of 255, case kept.
func elastiCacheSnapshotName(input map[string]any, member string) error {
	name, present := input[member].(string)
	if !present {
		return nil
	}
	if len(name) > 255 || !elastiCacheNamePattern.MatchString(name) || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
		return Failure("InvalidParameterValueException", member+" must be 1 to 255 letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens.")
	}
	return nil
}

// elastiCacheKnownID validates an identifier that names an existing record
// and lowercases it; anything else can name no stored record.
func elastiCacheKnownID(input map[string]any, member string, most int) error {
	if _, present := input[member]; !present {
		return nil
	}
	return elastiCacheIdentifier(input, member, most)
}

func elastiCacheCreateSnapshotInput(input map[string]any) error {
	_, cluster := input["CacheClusterId"]
	_, group := input["ReplicationGroupId"]
	if cluster == group {
		return Failure("InvalidParameterCombinationException", "Specify exactly one of CacheClusterId and ReplicationGroupId.")
	}
	if _, ok := input["KmsKeyId"]; ok {
		return Failure("InvalidParameterValueException", "KmsKeyId is not supported by the simulator: a snapshot holds no data to encrypt and no key is checked.")
	}
	if err := elastiCacheKnownID(input, "CacheClusterId", 50); err != nil {
		return err
	}
	if err := elastiCacheKnownID(input, "ReplicationGroupId", 40); err != nil {
		return err
	}
	if err := elastiCacheSnapshotName(input, "SnapshotName"); err != nil {
		return err
	}
	return elastiCacheTags(input)
}

func elastiCacheDescribeSnapshotsInput(input map[string]any) error {
	if show, ok := input["ShowNodeGroupConfig"].(bool); ok {
		if show {
			return Failure("InvalidParameterValueException", "ShowNodeGroupConfig is not supported: no node group exists in the simulator.")
		}
		delete(input, "ShowNodeGroupConfig")
	}
	if source, ok := input["SnapshotSource"].(string); ok {
		// The request says user or system; the description says manual or automated.
		stored, known := map[string]string{"user": "manual", "system": "automated"}[source]
		if !known {
			return Failure("InvalidParameterValueException", "SnapshotSource must be user or system.")
		}
		input["SnapshotSource"] = stored
	}
	if err := elastiCacheKnownID(input, "CacheClusterId", 50); err != nil {
		return err
	}
	if err := elastiCacheKnownID(input, "ReplicationGroupId", 40); err != nil {
		return err
	}
	if err := elastiCacheSnapshotName(input, "SnapshotName"); err != nil {
		return err
	}
	return queryMaxRecords(input, 20, 50)
}

func elastiCacheDeleteSnapshotInput(input map[string]any) error {
	return elastiCacheSnapshotName(input, "SnapshotName")
}

// elastiCacheDeleteInput validates a delete of a cluster or a replication
// group. RetainPrimaryCluster true would keep a primary cluster that the
// simulator does not have.
func elastiCacheDeleteInput(member string, most int) func(map[string]any) error {
	return func(input map[string]any) error {
		if err := elastiCacheKnownID(input, member, most); err != nil {
			return err
		}
		if retain, ok := input["RetainPrimaryCluster"].(bool); ok && retain {
			return Failure("InvalidParameterValueException", "RetainPrimaryCluster true is not supported: a replication group has no primary cluster to retain in the simulator.")
		}
		return elastiCacheSnapshotName(input, "FinalSnapshotIdentifier")
	}
}

func (q *request) elastiCacheARN(kind, name string) string {
	return q.formatARN(q.b.spec.resource(kind), name, name, nil)
}

// elastiCacheSource reads the source of a snapshot or the target of a delete
// by its identifier, inside the transaction that will change it.
func (q *request) elastiCacheSource(tx querier, kind, id string) (row, error) {
	r, err := findBy(tx, q.b.spec.Model, q.region, kind, "", id, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "notfound", code: elastiCacheMissing[kind], message: fmt.Sprintf("The %s %s does not exist.", kind, id)}
	}
	return r, err
}

// elastiCacheTakeSnapshot stores the configuration of an available Valkey or
// Redis OSS source as a snapshot row, in the caller's transaction.
func (q *request) elastiCacheTakeSnapshot(tx *sql.Tx, name string, tags map[string]string, source row) (row, error) {
	if err := elastiCacheRequireAvailable(source.Kind, source.Document, q.now()); err != nil {
		return row{}, err
	}
	engine, _ := source.Document["Engine"].(string)
	if engine == "memcached" || source.Document["CacheNodeType"] == "cache.t1.micro" {
		return row{}, &fault{kind: "unsupported", code: "SnapshotFeatureNotSupportedFault", message: "Snapshots are not supported for Memcached clusters or cache.t1.micro nodes."}
	}
	if source.Kind == "cacheCluster" && engine == "" {
		return row{}, Failure("InvalidParameterValueException", "The cluster names no engine, so the simulator cannot tell that it runs Valkey or Redis OSS.")
	}
	res := q.b.spec.resource("snapshot")
	document := map[string]any{"SnapshotName": name, "SnapshotSource": "manual", elastiCacheTransition: "creating", elastiCacheSince: q.now().Format(time.RFC3339Nano)}
	copied := []string{"CacheNodeType", "Engine", "AutoMinorVersionUpgrade", "SnapshotRetentionLimit", "SnapshotWindow"}
	if source.Kind == "cacheCluster" {
		document["CacheClusterId"] = source.Name
		copied = append(copied, "EngineVersion", "NumCacheNodes", "PreferredAvailabilityZone", "CacheClusterCreateTime", "PreferredMaintenanceWindow", "CacheSubnetGroupName")
		if group, ok := source.Document["CacheParameterGroup"].(map[string]any); ok {
			document["CacheParameterGroupName"] = group["CacheParameterGroupName"]
		}
		if topic, ok := source.Document["NotificationConfiguration"].(map[string]any); ok {
			document["TopicArn"] = topic["TopicArn"]
		}
	} else {
		document["ReplicationGroupId"] = source.Name
		if description, ok := source.Document["Description"]; ok {
			document["ReplicationGroupDescription"] = description
		}
		copied = append(copied, "AutomaticFailover", "DataTiering")
	}
	for _, member := range copied {
		if value, ok := source.Document[member]; ok {
			document[member] = value
		}
	}
	r := row{Service: q.b.spec.Model, Region: q.region, Kind: "snapshot", ID: name, Name: name, ARN: q.elastiCacheARN("snapshot", name), Document: document, Tags: tags}
	document["ARN"] = r.ARN
	// insertNewResource applies the simulator's snapshot limit first and then
	// the unique name; every operation that takes a snapshot reports them as
	// SnapshotQuotaExceededFault and SnapshotAlreadyExistsFault.
	return r, insertNewResource(tx, res, &r, nil)
}

// elastiCacheCreateSnapshot authorizes the source and the new snapshot by
// their ARNs, which the request fully determines, before anything is read.
func elastiCacheCreateSnapshot(q *request) (map[string]any, error) {
	kind, id := "replicationGroup", ""
	if value, ok := q.input["CacheClusterId"].(string); ok {
		kind, id = "cacheCluster", value
	} else {
		id, _ = q.input["ReplicationGroupId"].(string)
	}
	name, _ := q.input["SnapshotName"].(string)
	tags := map[string]string{}
	if value, ok := q.input["Tags"]; ok {
		tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members["Tags"].Shape, value)
	}
	target := q.elastiCacheARN("snapshot", name)
	for _, arn := range []string{q.elastiCacheARN(kind, id), target} {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	if len(tags) > 0 {
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":AddTagsToResource", target); err != nil {
			return nil, err
		}
	}
	var snapshot row
	err := q.commit(func(tx *sql.Tx) error {
		source, err := q.elastiCacheSource(tx, kind, id)
		if err != nil {
			return err
		}
		if snapshot, err = q.elastiCacheTakeSnapshot(tx, name, tags, source); err != nil {
			return err
		}
		source.Document[elastiCacheTransition] = "snapshotting"
		source.Document[elastiCacheSince] = q.now().Format(time.RFC3339Nano)
		return updateRow(tx, source)
	})
	if err != nil {
		return nil, err
	}
	return q.output(snapshot, nil), nil
}

// elastiCacheDelete removes an available cluster or replication group at
// once and, when FinalSnapshotIdentifier is given, stores the final snapshot
// in the same transaction. The service authorization reference lists the
// snapshot resource and elasticache:CreateSnapshot for that case.
func elastiCacheDelete(kind, member string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		id, _ := q.input[member].(string)
		arn := q.elastiCacheARN(kind, id)
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
		final, snapshots := q.input["FinalSnapshotIdentifier"].(string)
		if snapshots {
			target := q.elastiCacheARN("snapshot", final)
			if err := q.authorize(target); err != nil {
				return nil, err
			}
			for _, resource := range []string{arn, target} {
				if err := q.authorizeAction(q.b.spec.IAMPrefix+":CreateSnapshot", resource); err != nil {
					return nil, err
				}
			}
		}
		var removed row
		err := q.commit(func(tx *sql.Tx) error {
			var err error
			if removed, err = q.elastiCacheSource(tx, kind, id); err != nil {
				return err
			}
			if err := elastiCacheRequireAvailable(kind, removed.Document, q.now()); err != nil {
				return err
			}
			if snapshots {
				if _, err := q.elastiCacheTakeSnapshot(tx, final, map[string]string{}, removed); err != nil {
					return err
				}
			}
			return deleteRow(tx, removed)
		})
		if err != nil {
			return nil, err
		}
		return q.output(removed, nil), nil
	}
}

// elastiCacheTags applies the tag restrictions of the ElastiCache user guide
// ("Tagging your ElastiCache resources"): at most 50 tags, unique keys of at
// most 128 characters that do not start with aws:, values of at most 256.
func elastiCacheTags(input map[string]any) error {
	if err := queryTags(input, "InvalidParameterValueException", "TagQuotaPerResourceExceeded"); err != nil {
		return err
	}
	tags, _ := input["Tags"].([]any)
	seen := map[string]bool{}
	for _, tag := range tags {
		pair := tag.(map[string]any)
		key, _ := pair["Key"].(string)
		value, _ := pair["Value"].(string)
		if utf8.RuneCountInString(key) > 128 || utf8.RuneCountInString(value) > 256 {
			return Failure("InvalidParameterValueException", "A tag key is at most 128 characters and a tag value at most 256.")
		}
		if seen[key] {
			return Failure("InvalidParameterValueException", "Tag key "+key+" is listed twice.")
		}
		seen[key] = true
	}
	return nil
}
