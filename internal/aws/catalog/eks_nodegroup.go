package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// eksNodegroupName is the rule of "Create a managed node group for your
// cluster": at most 63 characters, starting with a letter or digit, then
// letters, digits, hyphens and underscores.
func eksNodegroupName(name string) bool {
	return len(name) <= 63 && eksName.MatchString(name)
}

// eksCapacity is a kind of compute that a cluster has under names of its own: a
// managed node group or a Fargate profile. Its ARN has the kind in lowercase.
type eksCapacity struct{ kind, member, label string }

var (
	eksNodegroups      = eksCapacity{"nodegroup", "nodegroupName", "node group"}
	eksFargateProfiles = eksCapacity{"fargateProfile", "fargateProfileName", "Fargate profile"}
)

func (q *request) eksCapacityARN(c eksCapacity, cluster, name, id string) string {
	return fmt.Sprintf("arn:aws:eks:%s:%s:%s/%s/%s/%s", q.region, q.e.cfg.Account, strings.ToLower(c.kind), cluster, name, id)
}

func (c eksCapacity) missing(cluster, name string) *fault {
	f := eksMissing(cluster, "", "No %s found for name: %s.", c.label, name)
	f.fields[c.member] = name
	return f
}

// eksCreateNodegroupInput validates CreateNodegroup and returns the stored
// document without the members that depend on the cluster.
func (q *request) eksCreateNodegroupInput() (map[string]any, error) {
	in := q.input
	cluster, _ := in["clusterName"].(string)
	name, _ := in["nodegroupName"].(string)
	if !eksNodegroupName(name) {
		return nil, eksInvalid(cluster, "The node group name can't be longer than 63 characters. It must start with a letter or digit, then hyphens, underscores, letters and digits.")
	}
	for _, member := range []string{"launchTemplate", "remoteAccess", "releaseVersion", "nodeRepairConfig"} {
		if _, ok := in[member]; ok {
			return nil, eksInvalid(cluster, "%s is not simulated: the simulator launches no EC2 instances and keeps no AMI release catalog.", member)
		}
	}
	ami, _ := in["amiType"].(string)
	if ami == "CUSTOM" {
		return nil, eksInvalid(cluster, "amiType CUSTOM needs a launch template, which is not simulated.")
	}
	capacity, _ := in["capacityType"].(string)
	if capacity == "CAPACITY_BLOCK" {
		return nil, eksInvalid(cluster, "capacityType CAPACITY_BLOCK needs a launch template, which is not simulated.")
	}
	scaling, _ := in["scalingConfig"].(map[string]any)
	minSize, hasMin := scaling["minSize"].(int64)
	maxSize, hasMax := scaling["maxSize"].(int64)
	desired, hasDesired := scaling["desiredSize"].(int64)
	if !hasMin || !hasMax || !hasDesired {
		return nil, eksInvalid(cluster, "Specify minSize, maxSize and desiredSize in scalingConfig: AWS requires all or none and does not publish the defaults, so the simulator does not choose them.")
	}
	if minSize > desired || desired > maxSize {
		return nil, eksInvalid(cluster, "scalingConfig must satisfy minSize <= desiredSize <= maxSize.")
	}
	if maxSize > eksNodesQuota {
		return nil, eksLimit(cluster, "maxSize exceeds the Amazon EKS quota of %d nodes per managed node group.", eksNodesQuota)
	}
	subnets := eksStrings(in["subnets"])
	if len(subnets) == 0 {
		return nil, eksInvalid(cluster, "Specify at least one subnet.")
	}
	types := eksStrings(in["instanceTypes"])
	if _, given := in["instanceTypes"]; !given {
		types = []string{"t3.medium"}
	}
	for _, text := range append(append([]string{}, subnets...), types...) {
		if text == "" {
			return nil, eksInvalid(cluster, "Subnet IDs and instance types must not be empty.")
		}
		if err := eksText(cluster, "subnets and instanceTypes", text); err != nil {
			return nil, err
		}
	}
	role, _ := in["nodeRole"].(string)
	if !eksRoleARN.MatchString(role) {
		return nil, eksInvalid(cluster, "nodeRole must be the ARN of an IAM role.")
	}
	disk, ok := in["diskSize"].(int64)
	if !ok {
		disk = 20
		if strings.HasPrefix(ami, "WINDOWS_") {
			disk = 50
		}
	} else if disk < 1 {
		return nil, eksInvalid(cluster, "diskSize must be at least 1 GiB.")
	}
	labels, _ := in["labels"].(map[string]any)
	for k, v := range labels {
		if err := eksText(cluster, "labels", k+fmt.Sprint(v)); err != nil {
			return nil, err
		}
	}
	taints, _ := in["taints"].([]any)
	for _, item := range taints {
		taint, _ := item.(map[string]any)
		key, _ := taint["key"].(string)
		value, _ := taint["value"].(string)
		if key == "" || taint["effect"] == nil {
			return nil, eksInvalid(cluster, "Each taint needs a key and an effect.")
		}
		if err := eksText(cluster, "taints", key+value); err != nil {
			return nil, err
		}
	}
	doc := map[string]any{
		"nodegroupName": name, "clusterName": cluster,
		"scalingConfig": map[string]any{"minSize": minSize, "maxSize": maxSize, "desiredSize": desired},
		"instanceTypes": eksAnyStrings(types), "subnets": eksAnyStrings(subnets), "nodeRole": role, "diskSize": disk,
	}
	if update, ok := in["updateConfig"].(map[string]any); ok {
		count, hasCount := update["maxUnavailable"].(int64)
		_, hasPercent := update["maxUnavailablePercentage"].(int64)
		if hasCount == hasPercent {
			return nil, eksInvalid(cluster, "updateConfig needs exactly one of maxUnavailable and maxUnavailablePercentage.")
		}
		if hasCount && count > 100 {
			return nil, eksInvalid(cluster, "maxUnavailable can be at most 100.")
		}
		doc["updateConfig"] = update
	}
	for _, member := range []string{"amiType", "capacityType", "labels", "taints"} {
		if value, ok := in[member]; ok {
			doc[member] = value
		}
	}
	return doc, nil
}

func eksCreateNodegroup(q *request) (map[string]any, error) {
	doc, err := q.eksCreateNodegroupInput()
	if err != nil {
		return nil, err
	}
	cluster := doc["clusterName"].(string)
	if err := eksReservedTags(cluster, q.input); err != nil {
		return nil, err
	}
	name := doc["nodegroupName"].(string)
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	arn := q.eksCapacityARN(eksNodegroups, cluster, name, id)
	if err := q.authorize(q.eksClusterARN(cluster)); err != nil {
		return nil, err
	}
	tags, err := q.eksTagsOnCreate(arn)
	if err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", doc["nodeRole"].(string)); err != nil {
		return nil, err
	}
	now := q.now()
	doc["nodegroupArn"] = arn
	doc["createdAt"] = eksStamp(now)
	doc["modifiedAt"] = eksStamp(now)
	doc["status"] = "CREATING"
	doc[eksReadyAt] = eksStamp(now.Add(eksSettle))
	out, err := q.eksAdd(eksNodegroups, eksNodegroupQuota, row{Parent: cluster, ID: id, Name: name, ARN: arn, Document: doc, Tags: tags}, func(_ *sql.Tx, parent row) error {
		version, _ := parent.Document["version"].(string)
		if given, ok := q.input["version"].(string); ok && given != version {
			return eksInvalid(cluster, "The node group version must equal the cluster version %s.", version)
		}
		doc["version"] = version
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.eksOutput("nodegroup", out), nil
}

// eksAdd stores a new node group or Fargate profile of an ACTIVE cluster that
// passes check, or finds the one that the same request created before.
func (q *request) eksAdd(c eksCapacity, quota int, created row, check func(*sql.Tx, row) error) (row, error) {
	cluster, name := created.Parent, created.Name
	created.Service, created.Region, created.Kind = "eks", q.region, c.kind
	err := q.commit(func(tx *sql.Tx) error {
		if err := q.eksPurge(tx); err != nil {
			return err
		}
		if replay, ok, err := q.eksTokenReplay(tx, cluster); err != nil || ok {
			created = replay
			return err
		}
		parent, err := q.eksCluster(tx, cluster)
		if err != nil {
			return err
		}
		if status, _ := eksPhase(parent.Document, q.now()); status != "ACTIVE" {
			return eksState(cluster, "Cluster %s is %s; a %s can be created only on an ACTIVE cluster.", cluster, status, c.label)
		}
		if err := check(tx, parent); err != nil {
			return err
		}
		if _, err := q.eksLive(tx, c.kind, cluster, name); err == nil {
			if slices.Contains(q.official.Errors, "ResourceInUseException") {
				return eksInUse(cluster, name, "NodeGroup already exists with name %s and cluster name %s.", name, cluster)
			}
			return eksState(cluster, "A %s named %s already exists in cluster %s.", c.label, name, cluster)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		n, err := q.eksLiveCount(tx, c.kind, cluster)
		if err != nil {
			return err
		}
		if n >= quota {
			return eksLimit(cluster, "Cluster %s already has %d of its %ss, the Amazon EKS quota.", cluster, quota, c.label)
		}
		if created.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, created); err != nil {
			return err
		}
		return q.eksRecordToken(tx, created.ARN)
	})
	return created, err
}

// eksFind reads a live node group or Fargate profile and authorizes the caller
// on its ARN, or on the ARN pattern of the requested name when it does not
// exist, before saying whether it exists.
func (q *request) eksFind(c eksCapacity) (row, error) {
	cluster, _ := q.input["clusterName"].(string)
	name, _ := q.input[c.member].(string)
	r, err := q.eksLive(q.e.store.db, c.kind, cluster, name)
	if errors.Is(err, sql.ErrNoRows) {
		if err := q.authorize(q.eksCapacityARN(c, cluster, name, "*")); err != nil {
			return row{}, err
		}
		if _, err := q.eksCluster(q.e.store.db, cluster); err != nil {
			return row{}, err
		}
		return row{}, c.missing(cluster, name)
	}
	if err != nil {
		return row{}, err
	}
	return r, q.authorize(r.ARN)
}

// eksStillThere reads the row that eksFind authorized again inside a write
// transaction. It may have been deleted or replaced meanwhile.
func (q *request) eksStillThere(tx *sql.Tx, c eksCapacity, found row) (row, error) {
	r, err := q.eksLive(tx, c.kind, found.Parent, found.Name)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.ID != found.ID {
		return row{}, c.missing(found.Parent, found.Name)
	}
	return r, err
}

func eksDescribeNodegroup(q *request) (map[string]any, error) {
	r, err := q.eksFind(eksNodegroups)
	if err != nil {
		return nil, err
	}
	return q.eksOutput("nodegroup", r), nil
}

func eksDeleteNodegroup(q *request) (map[string]any, error) {
	found, err := q.eksFind(eksNodegroups)
	if err != nil {
		return nil, err
	}
	var out row
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.eksStillThere(tx, eksNodegroups, found)
		if err != nil {
			return err
		}
		if status, _ := eksPhase(r.Document, q.now()); status == "DELETING" {
			return eksInUse(r.Parent, r.Name, "Nodegroup %s is already being deleted.", r.Name)
		}
		r.Document[eksDeleteAt] = eksStamp(q.now())
		r.Document["modifiedAt"] = eksStamp(q.now())
		r.Document["status"] = "DELETING"
		if err := updateRow(tx, r); err != nil {
			return err
		}
		out = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.eksOutput("nodegroup", out), nil
}

func eksListNodegroups(q *request) (map[string]any, error) {
	return q.eksNames(eksNodegroups, "nodegroups")
}

// eksNames lists the names of what a cluster has of one kind.
func (q *request) eksNames(c eksCapacity, member string) (map[string]any, error) {
	cluster, _ := q.input["clusterName"].(string)
	if err := q.authorize(q.eksClusterARN(cluster)); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := q.eksCluster(tx, cluster); err != nil {
		return nil, err
	}
	rows, err := list(tx, "eks", q.region, c.kind, cluster)
	if err != nil {
		return nil, err
	}
	var live []row
	var seqs []int64
	for _, r := range rows {
		if _, gone := eksPhase(r.Document, q.now()); !gone {
			live, seqs = append(live, r), append(seqs, r.Seq)
		}
	}
	from, to, next, err := q.eksPage(seqs, cluster)
	if err != nil {
		return nil, err
	}
	names := []any{}
	for _, r := range live[from:to] {
		names = append(names, r.Name)
	}
	out := map[string]any{member: names}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}
