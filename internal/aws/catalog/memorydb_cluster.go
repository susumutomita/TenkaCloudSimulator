package catalog

import (
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// memDBNodeTypes are the node types of "Supported node types"; the r6gd types
// are the data tiering types.
var memDBNodeTypes = []string{
	"db.r7g.large", "db.r7g.xlarge", "db.r7g.2xlarge", "db.r7g.4xlarge", "db.r7g.8xlarge", "db.r7g.12xlarge", "db.r7g.16xlarge",
	"db.r6g.large", "db.r6g.xlarge", "db.r6g.2xlarge", "db.r6g.4xlarge", "db.r6g.8xlarge", "db.r6g.12xlarge", "db.r6g.16xlarge",
	"db.r6gd.xlarge", "db.r6gd.2xlarge", "db.r6gd.4xlarge", "db.r6gd.8xlarge",
	"db.t4g.small", "db.t4g.medium",
}

// memDBVersions are the MAJOR.MINOR engine versions of "Engine versions" that a
// single-Region cluster can use. Version 7.3 is documented for Multi-Region
// clusters, which the simulator does not provide.
var memDBVersions = map[string][]string{"redis": {"6.2", "7.0", "7.1"}, "valkey": {"7.2"}}

// memDBDefaultVersion is the default the getting-started guide documents for
// each engine ("with Valkey the default is 7.2.6, and with Redis OSS the
// default is 6.2"); the API reference states none.
var memDBDefaultVersion = map[string]string{"redis": "6.2", "valkey": "7.2"}

// memDBFamily is the parameter group family the engine-specific parameters
// page documents for a version; versions without a documented family are not
// checked.
var memDBFamily = map[string]string{"redis 6.2": "memorydb_redis6", "valkey 7.2": "memorydb_valkey7"}

var memDBWindow = regexp.MustCompile(`^(sun|mon|tue|wed|thu|fri|sat):([01][0-9]|2[0-3]):([0-5][0-9])-(sun|mon|tue|wed|thu|fri|sat):([01][0-9]|2[0-3]):([0-5][0-9])$`)

var memDBDays = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// memDBCluster is the stored document of a cluster row.
type memDBCluster struct {
	Description             string   `json:"Description,omitempty"`
	NodeType                string   `json:"NodeType"`
	Engine                  string   `json:"Engine"`
	EngineVersion           string   `json:"EngineVersion"`
	ParameterGroupName      string   `json:"ParameterGroupName,omitempty"`
	SubnetGroupName         string   `json:"SubnetGroupName,omitempty"`
	SecurityGroupIds        []string `json:"SecurityGroupIds,omitempty"`
	MaintenanceWindow       string   `json:"MaintenanceWindow,omitempty"`
	TLSEnabled              bool     `json:"TLSEnabled"`
	ACLName                 string   `json:"ACLName"`
	AutoMinorVersionUpgrade *bool    `json:"AutoMinorVersionUpgrade,omitempty"`
	NetworkType             string   `json:"NetworkType"`
	IpDiscovery             string   `json:"IpDiscovery,omitempty"`
	SnapshotRetentionLimit  *int64   `json:"SnapshotRetentionLimit,omitempty"`
	NumShards               int64    `json:"NumShards"`
	NumReplicasPerShard     int64    `json:"NumReplicasPerShard"`
	memDBPhase
}

func (c memDBCluster) nodes() int64 { return c.NumShards * (1 + c.NumReplicasPerShard) }

func memDBClusterOf(r row) (memDBCluster, error) {
	var c memDBCluster
	if err := decodeDoc(r.Document, &c); err != nil || c.Phase == "" || c.NumShards < 1 || c.ACLName == "" {
		return c, errors.New("stored Amazon MemoryDB cluster is invalid")
	}
	return c, nil
}

func (q *request) memDBClusterView(r row, c memDBCluster, status string) map[string]any {
	out := map[string]any{"Name": r.Name, "ARN": r.ARN, "Status": status, "NodeType": c.NodeType, "Engine": c.Engine,
		"EngineVersion": c.EngineVersion, "NumberOfShards": c.NumShards, "TLSEnabled": c.TLSEnabled, "ACLName": c.ACLName,
		"NetworkType": c.NetworkType, "DataTiering": strconv.FormatBool(strings.HasPrefix(c.NodeType, "db.r6gd."))}
	set := func(k string, v any, ok bool) {
		if ok {
			out[k] = v
		}
	}
	set("Description", c.Description, c.Description != "")
	set("ParameterGroupName", c.ParameterGroupName, c.ParameterGroupName != "")
	set("SubnetGroupName", c.SubnetGroupName, c.SubnetGroupName != "")
	set("MaintenanceWindow", c.MaintenanceWindow, c.MaintenanceWindow != "")
	set("IpDiscovery", c.IpDiscovery, c.IpDiscovery != "")
	set("AutoMinorVersionUpgrade", c.AutoMinorVersionUpgrade, c.AutoMinorVersionUpgrade != nil)
	set("SnapshotRetentionLimit", c.SnapshotRetentionLimit, c.SnapshotRetentionLimit != nil)
	if len(c.SecurityGroupIds) > 0 {
		groups := []any{}
		for _, g := range c.SecurityGroupIds {
			groups = append(groups, map[string]any{"SecurityGroupId": g})
		}
		out["SecurityGroups"] = groups
	}
	if endpoint := q.e.redisAddress(r); endpoint != nil && status != "creating" && status != "deleting" {
		out["ClusterEndpoint"] = endpoint
	}
	return out
}

func memDBMinutes(day, hour, minute string) int {
	h, _ := strconv.Atoi(hour)
	m, _ := strconv.Atoi(minute)
	return slices.Index(memDBDays, day)*24*60 + h*60 + m
}

// memDBCheckWindow applies the documented ddd:hh24:mi-ddd:hh24:mi format and
// the documented minimum of 60 minutes; a window may wrap around the week.
func memDBCheckWindow(window string) error {
	m := memDBWindow.FindStringSubmatch(window)
	if m == nil {
		return memDBInvalid("MaintenanceWindow must use the format ddd:hh24:mi-ddd:hh24:mi, for example sun:23:00-mon:01:30.")
	}
	length := (memDBMinutes(m[4], m[5], m[6]) - memDBMinutes(m[1], m[2], m[3]) + 7*24*60) % (7 * 24 * 60)
	if length < 60 {
		return memDBInvalid("The minimum maintenance window is a 60 minute period.")
	}
	return nil
}

// memDBRefuse refuses members whose effect needs a resource the simulator does
// not provide (snapshots, notifications, KMS keys, Multi-Region clusters, node
// endpoints and their port).
func (q *request) memDBRefuse(members ...string) error {
	for _, m := range members {
		if _, ok := q.input[m]; ok {
			return memDBUnsupported(m)
		}
	}
	if n, ok := q.input["SnapshotRetentionLimit"].(int64); ok && n != 0 {
		return &fault{kind: "unsupported", code: "InvalidParameterValueException", message: "Automatic snapshots are not supported: SnapshotRetentionLimit must be 0."}
	}
	return nil
}

func memDBVersionLess(a, b string) bool {
	pa, pb := strings.SplitN(a, ".", 2), strings.SplitN(b, ".", 2)
	ma, _ := strconv.Atoi(pa[0])
	mb, _ := strconv.Atoi(pb[0])
	na, _ := strconv.Atoi(pa[1])
	nb, _ := strconv.Atoi(pb[1])
	return ma < mb || ma == mb && na < nb
}

func memDBCheckEngine(engine, version string) error {
	versions, ok := memDBVersions[engine]
	if !ok {
		return memDBInvalid("Engine must be redis or valkey.")
	}
	if !slices.Contains(versions, version) {
		return memDBInvalid("EngineVersion %s is not supported for %s; use one of %s (MAJOR.MINOR only).", version, engine, strings.Join(versions, ", "))
	}
	return nil
}

func memDBNodeType(nodeType string) error {
	if !slices.Contains(memDBNodeTypes, nodeType) {
		return memDBInvalid("NodeType %s is not a supported MemoryDB node type.", nodeType)
	}
	return nil
}

// memDBNetwork checks that IpDiscovery is compatible with NetworkType: an
// ipv4 cluster discovers ipv4 addresses, an ipv6 cluster ipv6 addresses, and a
// dual_stack cluster either.
func memDBNetwork(network, discovery string) error {
	if discovery != "" && network != "dual_stack" && network != discovery {
		return memDBCombination("IpDiscovery %s is not compatible with NetworkType %s.", discovery, network)
	}
	return nil
}

func (c *memDBCluster) checkACLTLS() error {
	if !c.TLSEnabled && c.ACLName != memDBOpenAccess {
		return memDBCombination("Clusters that do not have TLS enabled must use the open-access ACL.")
	}
	return nil
}

func (q *request) memDBCheckShape(c *memDBCluster) error {
	if c.NumShards < 1 {
		return memDBInvalid("NumShards must be at least 1.")
	}
	if c.NumReplicasPerShard < 0 || c.NumReplicasPerShard > memDBMaxReplicas {
		return memDBInvalid("NumReplicasPerShard must be from 0 to %d.", memDBMaxReplicas)
	}
	if c.NumShards > memDBClusterNodes || c.nodes() > memDBClusterNodes {
		return memDBFault("limit", "NodeQuotaForClusterExceededFault", "A cluster has at most %d nodes.", memDBClusterNodes)
	}
	return nil
}

// memDBReferences checks inside the write transaction the ACL, subnet group and
// parameter group a cluster names.
func (q *request) memDBReferences(tx *sql.Tx, c *memDBCluster, checkACL bool) error {
	if checkACL && c.ACLName != memDBOpenAccess {
		r, found, err := q.memDBRow(tx, "acl", c.ACLName)
		if err != nil {
			return err
		}
		if !found {
			return memDBFault("notfound", "ACLNotFoundFault", "ACL %s was not found.", c.ACLName)
		}
		a, err := memDBACLOf(r)
		if err != nil {
			return err
		}
		if status := a.status(q.now(), "active"); status != "active" {
			return memDBFault("conflict", "InvalidACLStateFault", "ACL %s is %s; it must be active.", c.ACLName, status)
		}
	}
	if c.ParameterGroupName != "" {
		r, found, err := q.memDBRow(tx, "parameterGroup", c.ParameterGroupName)
		if err != nil {
			return err
		}
		if !found {
			return memDBFault("notfound", "ParameterGroupNotFoundFault", "Parameter group %s was not found.", c.ParameterGroupName)
		}
		family, _ := r.Document["Family"].(string)
		if want, ok := memDBFamily[c.Engine+" "+c.EngineVersion]; ok && family != want {
			return memDBCombination("Parameter group %s has family %s; %s %s requires %s.", c.ParameterGroupName, family, c.Engine, c.EngineVersion, want)
		}
	}
	return nil
}

func (q *request) memDBRegionNodes(tx *sql.Tx, skip string) (int64, error) {
	rows, err := list(tx, "memorydb", q.region, "cluster", "")
	if err != nil {
		return 0, err
	}
	var total int64
	for _, r := range rows {
		if r.Name == skip {
			continue
		}
		c, err := memDBClusterOf(r)
		if err != nil {
			return 0, err
		}
		total += c.nodes()
	}
	return total, nil
}

func (q *request) memDBNodeQuota(tx *sql.Tx, c *memDBCluster, skip string) error {
	used, err := q.memDBRegionNodes(tx, skip)
	if err != nil {
		return err
	}
	if used+c.nodes() > memDBRegionNodes {
		return memDBFault("limit", "NodeQuotaForCustomerExceededFault", "A Region has at most %d nodes; %d are in use.", memDBRegionNodes, used)
	}
	return nil
}

func memDBCreateCluster(q *request) (map[string]any, error) {
	if err := q.memDBRefuse("MultiRegionClusterName", "SnapshotArns", "SnapshotName", "SnapshotWindow", "SnsTopicArn", "KmsKeyId", "Port"); err != nil {
		return nil, err
	}
	raw, _ := q.input["ClusterName"].(string)
	if err := memDBValidName("ClusterName", raw); err != nil {
		return nil, err
	}
	// "This value is stored as a lowercase string."
	name := strings.ToLower(raw)
	c := memDBCluster{NumShards: 1, NumReplicasPerShard: 1, TLSEnabled: true, NetworkType: "ipv4"}
	c.NodeType, _ = q.input["NodeType"].(string)
	c.ACLName, _ = q.input["ACLName"].(string)
	c.Description, _ = q.input["Description"].(string)
	c.ParameterGroupName, _ = q.input["ParameterGroupName"].(string)
	c.SubnetGroupName, _ = q.input["SubnetGroupName"].(string)
	c.MaintenanceWindow, _ = q.input["MaintenanceWindow"].(string)
	c.Engine, _ = q.input["Engine"].(string)
	c.EngineVersion, _ = q.input["EngineVersion"].(string)
	if v, ok := q.input["NetworkType"].(string); ok {
		c.NetworkType = v
	}
	c.IpDiscovery, _ = q.input["IpDiscovery"].(string)
	if v, ok := q.input["TLSEnabled"].(bool); ok {
		c.TLSEnabled = v
	}
	if v, ok := q.input["AutoMinorVersionUpgrade"].(bool); ok {
		c.AutoMinorVersionUpgrade = &v
	}
	if v, ok := q.input["SnapshotRetentionLimit"].(int64); ok {
		c.SnapshotRetentionLimit = &v
	}
	if v, ok := q.input["NumShards"].(int64); ok {
		c.NumShards = v
	}
	if v, ok := q.input["NumReplicasPerShard"].(int64); ok {
		c.NumReplicasPerShard = v
	}
	c.SecurityGroupIds = memDBStrings(q.input["SecurityGroupIds"])
	if err := memDBNodeType(c.NodeType); err != nil {
		return nil, err
	}
	switch {
	case c.Engine == "" && c.EngineVersion == "":
		c.Engine = "valkey"
	case c.Engine == "":
		for engine, versions := range memDBVersions {
			if slices.Contains(versions, c.EngineVersion) {
				c.Engine = engine
			}
		}
		if c.Engine == "" {
			return nil, memDBInvalid("EngineVersion %s is not a supported MemoryDB engine version.", c.EngineVersion)
		}
	}
	if c.EngineVersion == "" {
		c.EngineVersion = memDBDefaultVersion[c.Engine]
	}
	if err := memDBCheckEngine(c.Engine, c.EngineVersion); err != nil {
		return nil, err
	}
	tiering, tieringSet := q.input["DataTiering"].(bool)
	if r6gd := strings.HasPrefix(c.NodeType, "db.r6gd."); r6gd && !tiering {
		return nil, memDBCombination("DataTiering must be true for r6gd node types.")
	} else if !r6gd && tieringSet && tiering {
		return nil, memDBCombination("Data tiering is only supported for r6gd node types.")
	}
	if err := memDBNetwork(c.NetworkType, c.IpDiscovery); err != nil {
		return nil, err
	}
	if c.MaintenanceWindow != "" {
		if err := memDBCheckWindow(c.MaintenanceWindow); err != nil {
			return nil, err
		}
	}
	for _, g := range c.SecurityGroupIds {
		if g == "" {
			return nil, memDBInvalid("A security group ID must not be empty.")
		}
	}
	if err := q.memDBCheckShape(&c); err != nil {
		return nil, err
	}
	if err := c.checkACLTLS(); err != nil {
		return nil, err
	}
	tags, err := q.memDBTags()
	if err != nil {
		return nil, err
	}
	// CreateCluster lists the acl, parametergroup and subnetgroup resource
	// types (snapshot and multiregioncluster inputs are refused above).
	targets := []string{q.memDBARN("acl", c.ACLName)}
	if c.ParameterGroupName != "" {
		targets = append(targets, q.memDBARN("parametergroup", c.ParameterGroupName))
	}
	if c.SubnetGroupName != "" {
		targets = append(targets, q.memDBARN("subnetgroup", c.SubnetGroupName))
	}
	for _, target := range targets {
		if err := q.authorize(target); err != nil {
			return nil, err
		}
	}
	arn := q.memDBARN("cluster", name)
	if err := q.memDBTagOnCreate(arn, tags); err != nil {
		return nil, err
	}
	c.memDBPhase = memDBPhase{Phase: "creating", Since: q.now().UnixMilli()}
	r := row{Service: "memorydb", Region: q.region, Kind: "cluster", ID: name, Name: name, ARN: arn, Tags: tags}
	err = q.commit(func(tx *sql.Tx) error {
		if taken, err := nameTaken(tx, "memorydb", q.region, "cluster", "", name); err != nil || taken {
			if err == nil {
				err = memDBFault("conflict", "ClusterAlreadyExistsFault", "Cluster %s already exists.", name)
			}
			return err
		}
		if err := q.memDBReferences(tx, &c, true); err != nil {
			return err
		}
		if c.SubnetGroupName != "" {
			if _, found, err := q.memDBRow(tx, "subnetGroup", c.SubnetGroupName); err != nil || !found {
				if err == nil {
					err = memDBFault("notfound", "SubnetGroupNotFoundFault", "Subnet group %s was not found.", c.SubnetGroupName)
				}
				return err
			}
		}
		if err := q.memDBNodeQuota(tx, &c, ""); err != nil {
			return err
		}
		var err error
		r.Document, _ = encodeDoc(c)
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.memDBProject(q.official.Output, map[string]any{"Cluster": q.memDBClusterView(r, c, "creating")})
}

func (q *request) memDBClusterName() string {
	name, _ := q.input["ClusterName"].(string)
	return strings.ToLower(name)
}

func memDBClusterMissing(name string) error {
	return memDBFault("notfound", "ClusterNotFoundFault", "Cluster %s was not found.", name)
}

func memDBDescribeClusters(q *request) (map[string]any, error) {
	if show, _ := q.input["ShowShardDetails"].(bool); show {
		return nil, &fault{kind: "unsupported", code: "InvalidParameterValueException", message: "Shard details are not supported: the simulator creates no shards or nodes."}
	}
	_, named := q.input["ClusterName"].(string)
	name := q.memDBClusterName()
	limit, after, _, err := q.memDBPage("cluster")
	if err != nil {
		return nil, err
	}
	target := q.memDBARN("cluster", "*")
	if named {
		target = q.memDBARN("cluster", name)
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	db := q.readStore()
	view := func(r row) (map[string]any, error) {
		c, err := memDBClusterOf(r)
		if err != nil {
			return nil, err
		}
		return q.memDBClusterView(r, c, c.status(q.now(), "available")), nil
	}
	if named {
		r, found, err := q.memDBRow(db, "cluster", name)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, memDBClusterMissing(name)
		}
		v, err := view(r)
		if err != nil {
			return nil, err
		}
		return q.memDBProject(q.official.Output, map[string]any{"Clusters": []any{v}})
	}
	rows, err := list(db, "memorydb", q.region, "cluster", "")
	if err != nil {
		return nil, err
	}
	items := []any{}
	out := map[string]any{}
	last := after
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(items) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, "cluster", last)
			break
		}
		v, err := view(r)
		if err != nil {
			return nil, err
		}
		items = append(items, v)
		last = r.Seq
	}
	out["Clusters"] = items
	return q.memDBProject(q.official.Output, out)
}

func memDBUpdateCluster(q *request) (map[string]any, error) {
	if err := q.memDBRefuse("SnsTopicArn", "SnsTopicStatus", "SnapshotWindow"); err != nil {
		return nil, err
	}
	name := q.memDBClusterName()
	// UpdateCluster lists the cluster, acl and parametergroup resource types.
	targets := []string{q.memDBARN("cluster", name)}
	if v, ok := q.input["ACLName"].(string); ok {
		targets = append(targets, q.memDBARN("acl", v))
	}
	if v, ok := q.input["ParameterGroupName"].(string); ok {
		targets = append(targets, q.memDBARN("parametergroup", v))
	}
	for _, target := range targets {
		if err := q.authorize(target); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := q.memDBRow(tx, "cluster", name)
		if err != nil {
			return err
		}
		if !found {
			return memDBClusterMissing(name)
		}
		old, err := memDBClusterOf(r)
		if err != nil {
			return err
		}
		if status := old.status(q.now(), "available"); status != "available" {
			return memDBFault("conflict", "InvalidClusterStateFault", "Cluster %s is %s; it must be available.", name, status)
		}
		c, err := q.memDBApplyUpdate(old)
		if err != nil {
			return err
		}
		if err := q.memDBReferences(tx, &c, c.ACLName != old.ACLName); err != nil {
			return err
		}
		if c.nodes() > old.nodes() {
			if err := q.memDBNodeQuota(tx, &c, name); err != nil {
				return err
			}
		}
		status := "available"
		if before, after := memDBJSON(old), memDBJSON(c); before != after {
			c.memDBPhase = memDBPhase{Phase: "updating", Since: q.now().UnixMilli()}
			status = "updating"
			r.Document, _ = encodeDoc(c)
			if err := updateRow(tx, r); err != nil {
				return err
			}
		}
		out = q.memDBClusterView(r, c, status)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.memDBProject(q.official.Output, map[string]any{"Cluster": out})
}

func memDBJSON(v any) string {
	raw, _ := jsonMarshal(v)
	return string(raw)
}

// memDBApplyUpdate returns the cluster with the request's changes applied and
// validated; references to other resources are checked by the caller.
func (q *request) memDBApplyUpdate(c memDBCluster) (memDBCluster, error) {
	c.SecurityGroupIds = slices.Clone(c.SecurityGroupIds)
	if v, ok := q.input["Description"].(string); ok {
		c.Description = v
	}
	if _, ok := q.input["SecurityGroupIds"]; ok {
		c.SecurityGroupIds = memDBStrings(q.input["SecurityGroupIds"])
		for _, g := range c.SecurityGroupIds {
			if g == "" {
				return c, memDBInvalid("A security group ID must not be empty.")
			}
		}
	}
	if v, ok := q.input["MaintenanceWindow"].(string); ok {
		if err := memDBCheckWindow(v); err != nil {
			return c, err
		}
		c.MaintenanceWindow = v
	}
	if v, ok := q.input["ParameterGroupName"].(string); ok {
		c.ParameterGroupName = v
	}
	if v, ok := q.input["SnapshotRetentionLimit"].(int64); ok {
		c.SnapshotRetentionLimit = &v
	}
	if v, ok := q.input["NodeType"].(string); ok {
		if err := memDBNodeType(v); err != nil {
			return c, err
		}
		if strings.HasPrefix(v, "db.r6gd.") != strings.HasPrefix(c.NodeType, "db.r6gd.") {
			return c, memDBCombination("A cluster cannot move between data tiering (r6gd) and other node types.")
		}
		c.NodeType = v
	}
	engine, engineSet := q.input["Engine"].(string)
	version, versionSet := q.input["EngineVersion"].(string)
	if engineSet || versionSet {
		if !engineSet {
			engine = c.Engine
		}
		if !versionSet {
			version = c.EngineVersion
		}
		if err := memDBCheckEngine(engine, version); err != nil {
			return c, err
		}
		// "You can upgrade to a newer engine version, but you can't downgrade";
		// a Redis OSS cluster can be upgraded to Valkey, not the reverse.
		if c.Engine == "valkey" && engine == "redis" {
			return c, memDBInvalid("A Valkey cluster cannot be changed to the Redis OSS engine.")
		}
		if memDBVersionLess(version, c.EngineVersion) {
			return c, memDBInvalid("EngineVersion %s is older than %s; engine versions cannot be downgraded.", version, c.EngineVersion)
		}
		c.Engine, c.EngineVersion = engine, version
	}
	// ReplicaCount and ShardCount are optional members, so a configuration
	// without its count names no change.
	if m, ok := q.input["ReplicaConfiguration"].(map[string]any); ok {
		if n, ok := m["ReplicaCount"].(int64); ok {
			c.NumReplicasPerShard = n
		}
	}
	if m, ok := q.input["ShardConfiguration"].(map[string]any); ok {
		if n, ok := m["ShardCount"].(int64); ok {
			c.NumShards = n
		}
	}
	if err := q.memDBCheckShape(&c); err != nil {
		return c, err
	}
	if v, ok := q.input["ACLName"].(string); ok {
		c.ACLName = v
	}
	if err := c.checkACLTLS(); err != nil {
		return c, err
	}
	if v, ok := q.input["IpDiscovery"].(string); ok {
		c.IpDiscovery = v
	}
	if err := memDBNetwork(c.NetworkType, c.IpDiscovery); err != nil {
		return c, err
	}
	return c, nil
}

// memDBDeleteCluster deletes the cluster at once and answers with its last
// description and the status deleting; no final snapshot can be taken.
func memDBDeleteCluster(q *request) (map[string]any, error) {
	if err := q.memDBRefuse("MultiRegionClusterName", "FinalSnapshotName"); err != nil {
		return nil, err
	}
	name := q.memDBClusterName()
	if err := q.authorize(q.memDBARN("cluster", name)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := q.memDBRow(tx, "cluster", name)
		if err != nil {
			return err
		}
		if !found {
			return memDBClusterMissing(name)
		}
		c, err := memDBClusterOf(r)
		if err != nil {
			return err
		}
		out = q.memDBClusterView(r, c, "deleting")
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.memDBProject(q.official.Output, map[string]any{"Cluster": out})
}
