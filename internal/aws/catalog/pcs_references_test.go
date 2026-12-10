package catalog

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The reference hook runs in the writing transaction with exactly the
// references the write carries; a refusal stores nothing, and without the hook
// nothing is admitted that names a reference.
func TestPCSReferencesAreCheckedInTheWritingTransaction(t *testing.T) {
	h := newPCSHarness(t)
	var seen []PCSReferences
	var refuse error
	h.engine.cfg.ValidatePCS = func(_ context.Context, tx *sql.Tx, refs PCSReferences) error {
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&n); err != nil {
			t.Fatal("the hook did not receive a usable transaction", err)
		}
		seen = append(seen, refs)
		return refuse
	}
	cluster := map[string]any{"clusterName": "refs", "scheduler": map[string]any{"type": "SLURM", "version": "24.11"}, "size": "SMALL",
		"networking": map[string]any{"subnetIds": []any{"subnet-0a1b2c3d"}, "securityGroupIds": []any{"sg-0a1b2c3d"}}}
	refuse = Failure("ValidationException", "The subnet subnet-0a1b2c3d does not exist in Region us-east-1.")
	before := groupCatalogFrame(t, h.db)
	refused := h.json1("pcs", "CreateCluster", cluster)
	expect(t, refused, 400, "ValidationException")
	if !reflect.DeepEqual(before, groupCatalogFrame(t, h.db)) {
		t.Fatal("a refused reference stored configuration")
	}
	refuse = nil
	expect(t, h.json1("pcs", "CreateCluster", cluster), 200, "")
	if want := (PCSReferences{Region: "us-east-1", SubnetIDs: []string{"subnet-0a1b2c3d"}, SecurityGroupIDs: []string{"sg-0a1b2c3d"}}); !reflect.DeepEqual(seen[len(seen)-1], want) {
		t.Fatalf("cluster references %+v", seen[len(seen)-1])
	}
	h.now = h.now.Add(pcsSettleInterval)

	seen = nil
	group := pcsGroupInput("refs", "refs-group")
	made := h.json1("pcs", "CreateComputeNodeGroup", group)
	expect(t, made, 200, "")
	want := PCSReferences{Region: "us-east-1", SubnetIDs: []string{"subnet-0a1b2c3d"}, ClusterSubnetIDs: []string{"subnet-0a1b2c3d"}, InstanceProfileARN: "arn:aws:iam::000000000000:instance-profile/pcs"}
	if len(seen) == 0 || !reflect.DeepEqual(seen[len(seen)-1], want) {
		t.Fatalf("group references %+v", seen)
	}
	h.now = h.now.Add(pcsSettleInterval)

	// An update checks only what it names.
	seen = nil
	update := map[string]any{"clusterIdentifier": "refs", "computeNodeGroupIdentifier": "refs-group", "amiId": "ami-0123"}
	expect(t, h.json1("pcs", "UpdateComputeNodeGroup", update), 200, "")
	if len(seen) != 0 {
		t.Fatalf("an update that names no reference checked %+v", seen)
	}
	update["subnetIds"] = []any{"subnet-0a1b2c3e"}
	expect(t, h.json1("pcs", "UpdateComputeNodeGroup", update), 200, "")
	if len(seen) != 1 || !reflect.DeepEqual(seen[0].SubnetIDs, []string{"subnet-0a1b2c3e"}) || seen[0].InstanceProfileARN != "" {
		t.Fatalf("update references %+v", seen)
	}
	update["iamInstanceProfileArn"] = "arn:aws:iam::000000000000:instance-profile/other"
	seen = nil
	expect(t, h.json1("pcs", "UpdateComputeNodeGroup", update), 200, "")
	if len(seen) != 1 || seen[0].InstanceProfileARN != "arn:aws:iam::000000000000:instance-profile/other" {
		t.Fatalf("profile update references %+v", seen)
	}
	// A refused update changes nothing.
	refuse = Failure("ValidationException", "The instance profile does not exist.")
	frame := groupCatalogFrame(t, h.db)
	expect(t, h.json1("pcs", "UpdateComputeNodeGroup", update), 400, "ValidationException")
	if !reflect.DeepEqual(frame, groupCatalogFrame(t, h.db)) {
		t.Fatal("a refused reference changed the group")
	}

	// Without the native stores no write that names a reference is admitted.
	refuse = nil
	h.engine.cfg.ValidatePCS = nil
	frame = groupCatalogFrame(t, h.db)
	expect(t, h.json1("pcs", "CreateComputeNodeGroup", pcsGroupInput("refs", "no-stores")), 400, "ValidationException")
	expect(t, h.json1("pcs", "UpdateComputeNodeGroup", map[string]any{"clusterIdentifier": "refs", "computeNodeGroupIdentifier": "refs-group", "subnetIds": []any{"subnet-0a1b2c3d"}}), 400, "ValidationException")
	// An update that names none is not affected.
	expect(t, h.json1("pcs", "UpdateComputeNodeGroup", map[string]any{"clusterIdentifier": "refs", "computeNodeGroupIdentifier": "refs-group", "amiId": "ami-0456"}), 200, "")
	if reflect.DeepEqual(frame, groupCatalogFrame(t, h.db)) {
		t.Fatal("the unreferenced update was not stored")
	}
}

// A row written before the Slurm configuration was stored still takes an
// update that names members it never had; a damaged size is refused as a
// stored-state error and nothing is written.
func TestPCSUpdateClusterOnSparseAndDamagedRows(t *testing.T) {
	h := newPCSHarness(t)
	cluster := pcsNativeCluster(t, h, "sparse")
	h.now = h.now.Add(pcsSettleInterval)
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_remove(document,'$.slurmConfiguration') WHERE service='pcs' AND id=?", cluster); err != nil {
		t.Fatal(err)
	}
	done := h.json1("pcs", "UpdateCluster", map[string]any{"clusterIdentifier": cluster, "slurmConfiguration": map[string]any{"accounting": map[string]any{"mode": "NONE"}}})
	expect(t, done, 200, "")
	if lookupPath(done.body["cluster"].(map[string]any), "slurmConfiguration.accounting.mode") != "NONE" {
		t.Fatalf("accounting not stored: %v", done.body)
	}
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_set(document,'$.size','HUGE') WHERE service='pcs' AND id=?", cluster); err != nil {
		t.Fatal(err)
	}
	frame := groupCatalogFrame(t, h.db)
	expect(t, h.json1("pcs", "CreateComputeNodeGroup", pcsGroupInput(cluster, "damaged")), 500, "InternalServerException")
	if !reflect.DeepEqual(frame, groupCatalogFrame(t, h.db)) {
		t.Fatal("a refused write changed the damaged cluster")
	}
}

// A cluster stored by an earlier release may hold settings the current rules
// refuse (an unknown scheduler version, accounting STANDARD, two subnets). It
// carries no lifecycle mark, so no time makes it ACTIVE: reads show CREATING,
// no update or child is admitted, and it can be tagged and deleted.
func TestPCSClusterOfAnEarlierReleaseIsNeverPromoted(t *testing.T) {
	h := newPCSHarness(t)
	cluster := pcsNativeCluster(t, h, "earlier")
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(json_remove(document,'$.simulatorLifecycle'),
		'$.scheduler.version','23.02','$.networking.subnetIds',json('["subnet-0a1b2c3d","subnet-0a1b2c3e"]'),
		'$.networking.networkType','IPV6','$.slurmConfiguration.accounting',json('{"mode":"STANDARD"}')) WHERE service='pcs' AND id=?`, cluster); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(48 * time.Hour)
	got := h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": cluster})
	expect(t, got, 200, "")
	if got.body["cluster"].(map[string]any)["status"] != "CREATING" {
		t.Fatalf("a cluster of an earlier release was promoted: %v", got.body)
	}
	if list := h.json1("pcs", "ListClusters", map[string]any{}).body["clusters"].([]any); list[0].(map[string]any)["status"] != "CREATING" {
		t.Fatal("the list promoted it")
	}
	frame := groupCatalogFrame(t, h.db)
	expect(t, h.json1("pcs", "UpdateCluster", map[string]any{"clusterIdentifier": cluster, "slurmConfiguration": map[string]any{"scaleDownIdleTimeInSeconds": 60}}), 400, "ConflictException")
	expect(t, h.json1("pcs", "CreateComputeNodeGroup", pcsGroupInput(cluster, "child")), 400, "ConflictException")
	if !reflect.DeepEqual(frame, groupCatalogFrame(t, h.db)) {
		t.Fatal("a refused request changed the cluster")
	}
	arn := str(got.body["cluster"].(map[string]any)["arn"])
	expect(t, h.json1("pcs", "TagResource", map[string]any{"resourceArn": arn, "tags": map[string]any{"k": "v"}}), 200, "")
	expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": cluster}), 200, "")
}

// A retry of CreateCluster with the same client token while the cluster is
// still CREATING returns that cluster, not a refusal for the CREATING quota.
func TestPCSCreateClusterTokenReplayWhileCreating(t *testing.T) {
	h := newPCSHarness(t)
	input := map[string]any{"clusterName": "replay", "scheduler": map[string]any{"type": "SLURM", "version": "24.11"}, "size": "SMALL",
		"networking": map[string]any{"subnetIds": []any{"subnet-0a1b2c3d"}}, "clientToken": "replay-token-1"}
	first := h.json1("pcs", "CreateCluster", input)
	expect(t, first, 200, "")
	again := h.json1("pcs", "CreateCluster", input)
	expect(t, again, 200, "")
	if first.body["cluster"].(map[string]any)["id"] != again.body["cluster"].(map[string]any)["id"] || again.body["cluster"].(map[string]any)["status"] != "CREATING" {
		t.Fatalf("replay %v", again.body)
	}
	other := map[string]any{"clusterName": "another", "scheduler": input["scheduler"], "size": "SMALL", "networking": input["networking"], "clientToken": "replay-token-2"}
	expect(t, h.json1("pcs", "CreateCluster", other), 400, "ServiceQuotaExceededException")
}

// A cluster of an earlier release that is still CREATING does not count against
// the limit of one CREATING cluster per Region, whatever the clock says.
func TestPCSEarlierReleaseClusterDoesNotBlockCreation(t *testing.T) {
	h := newPCSHarness(t)
	old := pcsNativeCluster(t, h, "earlier")
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_remove(document,'$.simulatorLifecycle') WHERE service='pcs' AND id=?", old); err != nil {
		t.Fatal(err)
	}
	for _, elapsed := range []time.Duration{0, 48 * time.Hour} {
		h.now = h.now.Add(elapsed)
		created := h.json1("pcs", "CreateCluster", map[string]any{"clusterName": "fresh" + elapsed.String()[:1], "scheduler": map[string]any{"type": "SLURM", "version": "24.11"}, "size": "SMALL",
			"networking": map[string]any{"subnetIds": []any{"subnet-0a1b2c3d"}}})
		expect(t, created, 200, "")
		expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": created.body["cluster"].(map[string]any)["id"]}), 200, "")
	}
}

// A row that says ACTIVE but carries no lifecycle mark was not stored under the
// current rules, so it admits no child and no update either.
func TestPCSUnmarkedActiveRowAdmitsNothing(t *testing.T) {
	h := newPCSHarness(t)
	cluster := pcsNativeCluster(t, h, "handmade")
	h.now = h.now.Add(pcsSettleInterval)
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_set(json_remove(document,'$.simulatorLifecycle'),'$.status','ACTIVE','$.scheduler.version','23.02') WHERE service='pcs' AND id=?", cluster); err != nil {
		t.Fatal(err)
	}
	frame := groupCatalogFrame(t, h.db)
	refused := h.json1("pcs", "CreateComputeNodeGroup", pcsGroupInput(cluster, "child"))
	expect(t, refused, 400, "ConflictException")
	if !strings.Contains(str(refused.body["message"]), "earlier release") {
		t.Fatalf("the refusal does not say why: %v", refused.body)
	}
	expect(t, h.json1("pcs", "UpdateCluster", map[string]any{"clusterIdentifier": cluster, "slurmConfiguration": map[string]any{"scaleDownIdleTimeInSeconds": 60}}), 400, "ConflictException")
	if !reflect.DeepEqual(frame, groupCatalogFrame(t, h.db)) {
		t.Fatal("a refused request changed the row")
	}
}
