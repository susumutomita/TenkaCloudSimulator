package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// eksNodegroupName is the rule of "Create a managed node group for your
// cluster": at most 63 characters, starting with a letter or digit, then
// letters, digits, hyphens and underscores.
func eksNodegroupName(name string) bool {
	return len(name) <= 63 && eksName.MatchString(name)
}

func (q *request) eksNodegroupARN(cluster, name, id string) string {
	return fmt.Sprintf("arn:aws:eks:%s:%s:nodegroup/%s/%s/%s", q.region, q.e.cfg.Account, cluster, name, id)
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
	arn := q.eksNodegroupARN(cluster, name, id)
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
	var out row
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.eksPurge(tx); err != nil {
			return err
		}
		if replay, ok, err := q.eksTokenReplay(tx, cluster); err != nil || ok {
			out = replay
			return err
		}
		parent, err := q.eksCluster(tx, cluster)
		if err != nil {
			return err
		}
		if status, _ := eksPhase(parent.Document, q.now()); status != "ACTIVE" {
			return eksState(cluster, "Cluster %s is %s; node groups can be created only on an ACTIVE cluster.", cluster, status)
		}
		version, _ := parent.Document["version"].(string)
		if given, ok := q.input["version"].(string); ok && given != version {
			return eksInvalid(cluster, "The node group version must equal the cluster version %s.", version)
		}
		doc["version"] = version
		if _, err := q.eksLive(tx, "nodegroup", cluster, name); err == nil {
			return eksInUse(cluster, name, "NodeGroup already exists with name %s and cluster name %s.", name, cluster)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		n, err := q.eksLiveCount(tx, "nodegroup", cluster)
		if err != nil {
			return err
		}
		if n >= eksNodegroupQuota {
			return eksLimit(cluster, "Cluster %s already has %d managed node groups, the Amazon EKS quota.", cluster, eksNodegroupQuota)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		out = row{Service: "eks", Region: q.region, Kind: "nodegroup", Parent: cluster, ID: id, Name: name, ARN: arn, Document: doc, Tags: tags, Seq: seq}
		if err := insertRow(tx, out); err != nil {
			return err
		}
		return q.eksRecordToken(tx, arn)
	})
	if err != nil {
		return nil, err
	}
	return q.eksOutput("nodegroup", out), nil
}

// eksFindNodegroup reads a live node group and authorizes the caller on its
// ARN, or on the ARN pattern of the requested name when it does not exist,
// before saying whether it exists.
func (q *request) eksFindNodegroup() (row, error) {
	cluster, _ := q.input["clusterName"].(string)
	name, _ := q.input["nodegroupName"].(string)
	r, err := q.eksLive(q.e.store.db, "nodegroup", cluster, name)
	if errors.Is(err, sql.ErrNoRows) {
		if err := q.authorize(q.eksNodegroupARN(cluster, name, "*")); err != nil {
			return row{}, err
		}
		if _, err := q.eksCluster(q.e.store.db, cluster); err != nil {
			return row{}, err
		}
		return row{}, eksMissing(cluster, name, "No node group found for name: %s.", name)
	}
	if err != nil {
		return row{}, err
	}
	return r, q.authorize(r.ARN)
}

func eksDescribeNodegroup(q *request) (map[string]any, error) {
	r, err := q.eksFindNodegroup()
	if err != nil {
		return nil, err
	}
	return q.eksOutput("nodegroup", r), nil
}

func eksDeleteNodegroup(q *request) (map[string]any, error) {
	found, err := q.eksFindNodegroup()
	if err != nil {
		return nil, err
	}
	var out row
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.eksLive(tx, "nodegroup", found.Parent, found.Name)
		if errors.Is(err, sql.ErrNoRows) || err == nil && r.ID != found.ID {
			// The authorized node group was deleted or replaced meanwhile.
			return eksMissing(found.Parent, found.Name, "No node group found for name: %s.", found.Name)
		}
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
	rows, err := list(tx, "eks", q.region, "nodegroup", cluster)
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
	out := map[string]any{"nodegroups": names}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}
