package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// PCSReferences are the references of one PCS write that the native EC2 and
// IAM stores can check. The server composition resolves them in the
// transaction that commits the write.
type PCSReferences struct {
	Region string
	// SubnetIDs and SecurityGroupIDs are the networking of a cluster, or the
	// subnets of a compute node group.
	SubnetIDs, SecurityGroupIDs []string
	// ClusterSubnetIDs are the subnets of the cluster that owns a compute node
	// group; the group's subnets must lie in the same VPC.
	ClusterSubnetIDs []string
	// InstanceProfileARN is the profile of a compute node group, if checked.
	InstanceProfileARN string
}

// pcsSettleInterval is how long creation takes on the engine clock. AWS
// documents that creation takes time and no duration; this is a simulator
// choice, equal to the DSQL cluster step.
const pcsSettleInterval = 2 * time.Second

// Documented cluster sizes: SMALL 32 compute nodes and 256 jobs, MEDIUM 512
// and 8192, LARGE 2048 and 16384 (botocore 1.41.6, Cluster.size).
var pcsSizeLimits = map[string]struct{ Nodes, Jobs int }{
	"SMALL": {32, 256}, "MEDIUM": {512, 8192}, "LARGE": {2048, 16384},
}

// pcsSlurmAPIs has the Slurm versions that AWS PCS makes new clusters with (user
// guide, Slurm versions, December 2026) and the versions of the Slurm REST API
// that each serves. Slurm still has v0.0.42 too, which the simulator leaves out.
// The clusters that an earlier release stored have older versions and no API.
var pcsSlurmAPIs = map[string][]string{
	"25.11": {"v0.0.43", "v0.0.44"},
	"26.05": {"v0.0.43", "v0.0.44", "v0.0.45"},
}

func pcsSlurmVersion(cluster row) string {
	return dataText(lookupPath(cluster.Document, "scheduler.version"))
}

// pcsMaxCustomSettings is a simulator bound; AWS documents none.
const pcsMaxCustomSettings = 50

// pcsLifecycle marks a document written by a release whose rules (names,
// references, limits and the supported Slurm settings) it satisfied when it was
// stored. It is a private member: the official output shapes do not carry it.
const pcsLifecycle = "simulatorLifecycle"

func pcsInitLifecycle(document map[string]any) { document[pcsLifecycle] = int64(1) }

// pcsState is the status of a document for a message, and says when the row was
// stored by an earlier release.
func pcsState(document map[string]any) string {
	if document[pcsLifecycle] == nil {
		return fmt.Sprint(document["status"]) + " (stored by an earlier release)"
	}
	return fmt.Sprint(document["status"])
}

// pcsAdmits reports whether a document may take part in an admission: it was
// stored under the current rules and has one of the given statuses. A row of an
// earlier release never does, whatever its status says.
func pcsAdmits(document map[string]any, statuses ...string) bool {
	return document[pcsLifecycle] != nil && slices.Contains(statuses, fmt.Sprint(document["status"]))
}

// pcsQueueDetachOnly is an explicit empty association list with nothing else
// but the identifiers and a client token: the cleanup the console offers.
func pcsQueueDetachOnly(input map[string]any) bool {
	entries, ok := input["computeNodeGroupConfigurations"].([]any)
	if !ok || len(entries) != 0 {
		return false
	}
	for member := range input {
		switch member {
		case "clusterIdentifier", "queueIdentifier", "computeNodeGroupConfigurations", "clientToken":
		default:
			return false
		}
	}
	return true
}

// pcsEffective is the stored row as the engine clock sees it: a resource whose
// creation interval has elapsed is ACTIVE. The stored row is not rewritten by a
// read; a write that follows stores what the read showed. A row stored by an
// earlier release carries no mark, was never checked against these rules and
// stays CREATING: it can be read, tagged and deleted, and is never promoted.
func pcsEffective(r row, now time.Time) row {
	if r.Service != "pcs" || r.Document["status"] != "CREATING" || r.Document[pcsLifecycle] == nil {
		return r
	}
	created, err := time.Parse(time.RFC3339Nano, fmt.Sprint(r.Document["createdAt"]))
	if err != nil || now.Before(created.Add(pcsSettleInterval)) {
		return r
	}
	document := make(map[string]any, len(r.Document))
	for key, value := range r.Document {
		document[key] = value
	}
	document["status"] = "ACTIVE"
	document["modifiedAt"] = created.Add(pcsSettleInterval).UTC().Format(time.RFC3339Nano)
	r.Document = document
	return r
}

func (q *request) pcsRows(db querier, kind string) ([]row, error) {
	rows, err := listKind(db, "pcs", kind)
	for i := range rows {
		rows[i] = pcsEffective(rows[i], q.now())
	}
	return rows, err
}

func pcsInitCluster(document map[string]any) {
	pcsInitLifecycle(document)
	// Documented defaults: scaleDownIdleTimeInSeconds 600, networkType IPV4.
	slurm, _ := document["slurmConfiguration"].(map[string]any)
	if slurm == nil {
		slurm = map[string]any{}
		document["slurmConfiguration"] = slurm
	}
	if _, ok := slurm["scaleDownIdleTimeInSeconds"]; !ok {
		slurm["scaleDownIdleTimeInSeconds"] = int64(600)
	}
	networking, _ := document["networking"].(map[string]any)
	if networking != nil {
		if _, ok := networking["networkType"]; !ok {
			networking["networkType"] = "IPV4"
		}
	}
}

// pcsSlurmSettings validates the Slurm settings of a create or update request.
// Accounting needs a daemon the simulator does not run, so only its NONE mode is
// admitted.
func pcsSlurmSettings(slurm map[string]any) error {
	if accounting, ok := slurm["accounting"].(map[string]any); ok {
		// The model documents STANDARD as the default of mode, so an accounting
		// object without a mode would mean STANDARD, which is not supported.
		if accounting["mode"] != "NONE" {
			return invalid("Slurm accounting needs slurmdbd, which the simulator does not run; send mode NONE.")
		}
		if days, ok := Number(accounting["defaultPurgeTimeInDays"]); ok && days == 0 {
			return invalid("defaultPurgeTimeInDays must not be 0.")
		}
	}
	if rest, ok := slurm["slurmRest"].(map[string]any); ok && rest["mode"] != "NONE" && rest["mode"] != "STANDARD" {
		return invalid("slurmRest needs the mode STANDARD or NONE.")
	}
	return pcsCustomSettings(slurm["slurmCustomSettings"])
}

// pcsCustomSettings validates a list of slurmCustomSettings. AWS publishes
// the supported Slurm parameter names only in its user guide, so names are not
// checked against it; the simulator stores them and runs no Slurm.
func pcsCustomSettings(value any) error {
	settings, ok := value.([]any)
	if !ok {
		return nil
	}
	if len(settings) > pcsMaxCustomSettings {
		return invalid("slurmCustomSettings holds at most %d settings in the simulator.", pcsMaxCustomSettings)
	}
	seen := map[string]bool{}
	for _, entry := range settings {
		setting, _ := entry.(map[string]any)
		name, _ := setting["parameterName"].(string)
		if strings.TrimSpace(name) == "" || seen[name] {
			return invalid("Each slurmCustomSettings entry needs a distinct, non-empty parameterName.")
		}
		seen[name] = true
	}
	return nil
}

// pcsPatchCluster merges an UpdateCluster slurmConfiguration into the stored
// one: nested members the request does not mention keep their values, and a
// slurmCustomSettings list replaces the stored list as a whole.
func pcsPatchCluster(previous, document map[string]any) error {
	patch, _ := document["slurmConfiguration"].(map[string]any)
	merged, _ := previous["slurmConfiguration"].(map[string]any)
	if merged == nil {
		merged = map[string]any{}
	}
	for key, value := range patch {
		if nested, ok := value.(map[string]any); ok {
			base, _ := merged[key].(map[string]any)
			if base == nil {
				base = map[string]any{}
			}
			for member, v := range nested {
				base[member] = v
			}
			merged[key] = base
			continue
		}
		merged[key] = value
	}
	document["slurmConfiguration"] = merged
	return nil
}

func pcsUpdateCluster(input map[string]any) error {
	slurm, _ := input["slurmConfiguration"].(map[string]any)
	if len(slurm) == 0 {
		return invalid("UpdateCluster needs a non-empty slurmConfiguration; the simulator does not update networking.")
	}
	return pcsSlurmSettings(slurm)
}

func pcsConflict(kind, id, format string, args ...any) error {
	return &pcsAvailabilityError{message: fmt.Sprintf(format, args...), resourceID: id, resourceType: kind}
}

// checkPCSLifecycle applies the status rules and the documented limits of a PCS
// write, and checks its references in the native EC2 and IAM stores. It runs
// before the write for an early answer and again in the writing transaction.
func (q *request) checkPCSLifecycle(db querier, res *Resource, document map[string]any) error {
	if q.b.spec.Model != "pcs" || q.op == nil {
		return nil
	}
	if stored := (row{Document: document}); res.Kind == "cluster" && pcsSlurmRest(stored) && pcsSlurmAPIs[pcsSlurmVersion(stored)] == nil {
		return invalid("The Slurm REST API needs Slurm 25.05 or higher, and the scheduler of the cluster is %s.", pcsSlurmVersion(stored))
	}
	create := q.op.Kind == Create
	tx, _ := db.(*sql.Tx)
	var cluster row
	if res.Kind == "cluster" {
		if create && tx != nil {
			active, err := q.countCreatingClusters(db)
			if err != nil {
				return err
			}
			if active > 0 {
				return &fault{kind: "limit", message: "A cluster is already in the CREATING state in this Region; only 1 cluster can be created at a time."}
			}
		}
		if create {
			cluster = row{Document: document}
		} else {
			cluster = row{ID: fmt.Sprint(document["id"]), Document: document}
		}
	} else {
		identifier, _ := q.input[q.op.Parent].(string)
		found, err := find(db, "pcs", q.region, "cluster", "", identifier)
		if errors.Is(err, sql.ErrNoRows) {
			return q.missingResource("cluster", identifier, "The cluster "+identifier+" does not exist.")
		}
		if err != nil {
			return err
		}
		cluster = pcsEffective(found, q.now())
	}
	switch {
	case q.op.Name == "UpdateCluster":
		if !pcsAdmits(document, "ACTIVE", "UPDATE_FAILED", "SUSPENDED") {
			return pcsConflict("cluster", cluster.ID, "The cluster is %s; only ACTIVE, UPDATE_FAILED or SUSPENDED clusters can be updated.", pcsState(document))
		}
		for _, kind := range []string{"computeNodeGroup", "queue"} {
			children, err := q.pcsRows(db, kind)
			if err != nil {
				return err
			}
			for _, child := range children {
				if child.Region == q.region && child.Parent == cluster.ID && !pcsAdmits(child.Document, "ACTIVE") {
					return pcsConflict(kind, child.ID, "The %s %s is %s; all compute node groups and queues must be ACTIVE before the cluster is updated.", kind, child.ID, pcsState(child.Document))
				}
			}
		}
	case res.Kind != "cluster" && create:
		if !pcsAdmits(cluster.Document, "ACTIVE") {
			return pcsConflict("cluster", cluster.ID, "The cluster is %s; compute node groups and queues are admitted only while it is ACTIVE.", pcsState(cluster.Document))
		}
	case res.Kind != "cluster":
		// Detaching every group from a queue of an earlier release stays
		// possible: the console offered it, and nothing else clears the
		// association before the group is deleted.
		detach := q.op.Name == "UpdateQueue" && document[pcsLifecycle] == nil && pcsQueueDetachOnly(q.input)
		if !detach && !pcsAdmits(document, "ACTIVE") {
			return pcsConflict(res.Kind, fmt.Sprint(document["id"]), "The %s is %s; it can be updated only while it is ACTIVE.", res.Kind, pcsState(document))
		}
	}
	if res.Kind == "computeNodeGroup" && tx != nil {
		if err := q.pcsNodeCapacity(db, cluster, document); err != nil {
			return err
		}
	}
	if tx == nil {
		return nil
	}
	return q.pcsNativeReferences(tx, res, cluster, document)
}

func (q *request) countCreatingClusters(db querier) (int, error) {
	rows, err := q.pcsRows(db, "cluster")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range rows {
		if r.Region == q.region && r.Document["status"] == "CREATING" && r.Document[pcsLifecycle] != nil {
			n++
		}
	}
	return n, nil
}

// pcsNodeCapacity keeps the sum of the maximum instance counts of a cluster's
// compute node groups within the node count documented for its size. AWS
// documents the node count of each size; that it bounds this sum is the
// simulator's reading of it.
func (q *request) pcsNodeCapacity(db querier, cluster row, document map[string]any) error {
	limit, ok := pcsSizeLimits[fmt.Sprint(cluster.Document["size"])]
	if !ok {
		return fmt.Errorf("PCS cluster size is inconsistent; saved state preserved")
	}
	total, _ := Number(lookupPath(document, "scalingConfiguration.maxInstanceCount"))
	groups, err := q.pcsRows(db, "computeNodeGroup")
	if err != nil {
		return err
	}
	for _, g := range groups {
		if g.Region == q.region && g.Parent == cluster.ID && g.ID != fmt.Sprint(document["id"]) {
			n, _ := Number(lookupPath(g.Document, "scalingConfiguration.maxInstanceCount"))
			total += n
		}
	}
	if total > float64(limit.Nodes) {
		return &fault{kind: "limit", message: fmt.Sprintf("The compute node groups of a %s cluster can scale to at most %d instances in total; this request makes it %.0f.", cluster.Document["size"], limit.Nodes, total)}
	}
	return nil
}

func (q *request) pcsNativeReferences(tx *sql.Tx, res *Resource, cluster row, document map[string]any) error {
	refs := PCSReferences{Region: q.region}
	switch {
	case res.Kind == "cluster" && q.op.Kind == Create:
		networking, _ := document["networking"].(map[string]any)
		refs.SubnetIDs = pcsStrings(networking["subnetIds"])
		refs.SecurityGroupIDs = pcsStrings(networking["securityGroupIds"])
	case res.Kind == "computeNodeGroup":
		if q.op.Kind != Create {
			if _, ok := q.input["subnetIds"]; ok {
				refs.SubnetIDs = pcsStrings(document["subnetIds"])
			}
			if _, ok := q.input["iamInstanceProfileArn"]; ok {
				refs.InstanceProfileARN, _ = document["iamInstanceProfileArn"].(string)
			}
		} else {
			refs.SubnetIDs = pcsStrings(document["subnetIds"])
			refs.InstanceProfileARN, _ = document["iamInstanceProfileArn"].(string)
		}
		networking, _ := cluster.Document["networking"].(map[string]any)
		refs.ClusterSubnetIDs = pcsStrings(networking["subnetIds"])
	default:
		return nil
	}
	if len(refs.SubnetIDs) == 0 && refs.InstanceProfileARN == "" {
		return nil
	}
	if q.e.cfg.ValidatePCS == nil {
		return invalid("The native EC2 and IAM stores that PCS references are checked against are not connected.")
	}
	return q.e.cfg.ValidatePCS(q.ctx, tx, refs)
}

func pcsStrings(value any) []string {
	var out []string
	items, _ := value.([]any)
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}
