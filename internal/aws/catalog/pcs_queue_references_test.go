package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func pcsAssociationSeed(t *testing.T, h *harness, name string) (string, string) {
	t.Helper()
	c := h.json1("pcs", "CreateCluster", map[string]any{"clusterName": name, "scheduler": map[string]any{"type": "SLURM", "version": "24.11"}, "size": "SMALL", "networking": map[string]any{"subnetIds": []any{"subnet-0a1b2c3d"}}})
	expect(t, c, 200, "")
	id := str(c.body["cluster"].(map[string]any)["id"])
	g := pcsStoredConfiguration(t, h, "CreateComputeNodeGroup", map[string]any{"clusterIdentifier": id, "computeNodeGroupName": "compute", "subnetIds": []any{"subnet-0a1b2c3d"}, "instanceConfigs": []any{map[string]any{"instanceType": "c6i.large"}}, "scalingConfiguration": map[string]any{"minInstanceCount": 0, "maxInstanceCount": 2}, "customLaunchTemplate": map[string]any{"id": "lt-0123456789abcdef0", "version": "1"}, "iamInstanceProfileArn": "arn:aws:iam::000000000000:instance-profile/pcs"})
	return id, str(g["computeNodeGroup"].(map[string]any)["id"])
}

func TestPCSQueueReferenceOwnershipAndDeletion(t *testing.T) {
	h := newPCSHarness(t)
	cluster, group := pcsAssociationSeed(t, h, "first")
	_, other := pcsAssociationSeed(t, h, "second")
	refs := func(ids ...string) []any {
		out := []any{}
		for _, id := range ids {
			out = append(out, map[string]any{"computeNodeGroupId": id})
		}
		return out
	}
	queue := func(name string, ids ...string) reply {
		return h.json1("pcs", "CreateQueue", map[string]any{"clusterIdentifier": cluster, "queueName": name, "computeNodeGroupConfigurations": refs(ids...)})
	}
	for _, id := range []string{"pcs_missing", other, "compute"} {
		expect(t, queue("rejected", id), 400, "ResourceNotFoundException")
	}
	pcsStoredConfiguration(t, h, "CreateQueue", map[string]any{"clusterIdentifier": cluster, "queueName": "firstqueue", "computeNodeGroupConfigurations": refs(group)})
	pcsStoredConfiguration(t, h, "CreateQueue", map[string]any{"clusterIdentifier": cluster, "queueName": "secondqueue", "computeNodeGroupConfigurations": refs(group)})
	get := func() reply {
		return h.json1("pcs", "GetQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": "firstqueue"})
	}
	before := get().body
	expect(t, h.json1("pcs", "UpdateQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": "firstqueue", "computeNodeGroupConfigurations": []any{map[string]any{}}}), 400, "ValidationException")
	if !reflect.DeepEqual(before, get().body) {
		t.Fatal("missing ID changed queue")
	}
	expect(t, h.json1("pcs", "UpdateQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": "firstqueue", "computeNodeGroupConfigurations": refs(group, other)}), 400, "ResourceNotFoundException")
	if !reflect.DeepEqual(before, get().body) {
		t.Fatal("failed multi-reference update changed queue")
	}
	del := func() reply {
		return h.json1("pcs", "DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group})
	}
	expect(t, del(), 400, "ConflictException")
	expect(t, h.json1("pcs", "UpdateQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": "firstqueue", "computeNodeGroupConfigurations": []any{}}), 200, "")
	expect(t, del(), 400, "ConflictException")
	expect(t, h.json1("pcs", "DeleteQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": "secondqueue"}), 200, "")
	expect(t, del(), 200, "")
	expect(t, queue("afterdelete", group), 400, "ResourceNotFoundException")
	expect(t, h.json1("pcs", "DeleteQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": "firstqueue"}), 200, "")
	expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": cluster}), 200, "")
}

func TestPCSQueueAssociationIAMResources(t *testing.T) {
	h := newPCSHarness(t)
	cluster, group := pcsAssociationSeed(t, h, "authorize")
	clusterARN := "arn:aws:pcs:us-east-1:000000000000:cluster/" + cluster
	groupARN := "arn:aws:pcs:us-east-1:000000000000:cluster/" + cluster + "/computenodegroup/" + group
	input := map[string]any{"clusterIdentifier": cluster, "queueName": "workqueue", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}}
	h.policy.deny["pcs:CreateQueue "+clusterARN] = true
	expect(t, h.json1("pcs", "CreateQueue", input), 403, "AccessDeniedException")
	delete(h.policy.deny, "pcs:CreateQueue "+clusterARN)
	expect(t, h.json1("pcs", "CreateQueue", input), 400, "ConflictException")
	made := pcsStoredConfiguration(t, h, "CreateQueue", input)
	queueARN := str(made["queue"].(map[string]any)["arn"])
	for _, target := range []string{clusterARN, queueARN} {
		h.policy.deny["pcs:UpdateQueue "+target] = true
		expect(t, h.json1("pcs", "UpdateQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": "workqueue", "computeNodeGroupConfigurations": []any{}}), 403, "AccessDeniedException")
		delete(h.policy.deny, "pcs:UpdateQueue "+target)
		expect(t, h.json1("pcs", "DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group}), 400, "ConflictException")
	}
	expect(t, h.json1("pcs", "UpdateQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": "workqueue", "computeNodeGroupConfigurations": []any{}}), 200, "")
	for _, target := range []string{clusterARN, groupARN} {
		h.policy.deny["pcs:DeleteComputeNodeGroup "+target] = true
		expect(t, h.json1("pcs", "DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group}), 403, "AccessDeniedException")
		delete(h.policy.deny, "pcs:DeleteComputeNodeGroup "+target)
		expect(t, h.json1("pcs", "GetComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group}), 200, "")
	}
	expect(t, h.json1("pcs", "DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group}), 200, "")
}

func TestPCSQueueReferencesAreRecheckedInTransaction(t *testing.T) {
	h := newPCSHarness(t)
	cluster, group := pcsAssociationSeed(t, h, "transaction")
	b := h.binding("pcs")
	q := request{e: h.engine, b: b, region: "us-east-1"}
	document := map[string]any{"clusterId": cluster, "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}}
	if err := q.checkRefs(b.spec.resource("queue"), document); err != nil {
		t.Fatal(err)
	}
	expect(t, h.json1("pcs", "DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group}), 200, "")
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := q.checkRefsIn(tx, b.spec.resource("queue"), document); err == nil {
		t.Fatal("stale preflight admitted deleted group")
	}
}

func TestPCSAssociationIndependentStoreAndRegion(t *testing.T) {
	h := newPCSHarness(t)
	cluster, group := pcsAssociationSeed(t, h, "isolate")
	peer := newPCSHarness(t)
	peerCluster, _ := pcsAssociationSeed(t, peer, "isolate")
	expect(t, peer.json1("pcs", "CreateQueue", map[string]any{"clusterIdentifier": peerCluster, "queueName": "missingpeer", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}}), 400, "ResourceNotFoundException")
	b := h.binding("pcs")
	q := request{e: h.engine, b: b, region: "ap-northeast-1"}
	if err := q.checkRefs(b.spec.resource("queue"), map[string]any{"clusterId": cluster, "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}}); err == nil {
		t.Fatal("cross-region group admitted")
	}
	expect(t, h.json1("pcs", "GetComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group}), 200, "")
}

func TestPCSStorageQueueCanceledAndFailedWritePreservesRows(t *testing.T) {
	h := newPCSHarness(t)
	cluster, group := pcsAssociationSeed(t, h, "rollback")
	input := map[string]any{"clusterIdentifier": cluster, "queueName": "cancelqueue", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}}
	before, err := listKind(h.db, "pcs", "computeNodeGroup")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := pcsStorageMutation(h, ctx, "CreateQueue", input); err == nil {
		t.Fatal("canceled storage create succeeded")
	}

	queues, err := listKind(h.db, "pcs", "queue")
	if err != nil || len(queues) != 0 {
		t.Fatalf("canceled create persisted: %v %v", queues, err)
	}
	if _, err := h.db.Exec(`CREATE TRIGGER pcs_reject_queue BEFORE INSERT ON aws_catalog_resources WHEN NEW.service='pcs' AND NEW.kind='queue' BEGIN SELECT RAISE(ABORT,'fixture rejected queue'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := pcsStorageMutation(h, t.Context(), "CreateQueue", input); err == nil || !strings.Contains(err.Error(), "fixture rejected queue") {
		t.Fatalf("expected actual storage trigger refusal: %v", err)
	}
	after, err := listKind(h.db, "pcs", "computeNodeGroup")
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("failed writes changed existing group")
	}
	if _, err := h.db.Exec("DROP TRIGGER pcs_reject_queue"); err != nil {
		t.Fatal(err)
	}
	pcsStoredConfiguration(t, h, "CreateQueue", input)
	// Recompose the real engine over the persisted SQLite rows.
	restarted, err := New(h.db, h.engine.cfg, []*Service{pcs})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	expect(t, h.json1("pcs", "DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group}), 400, "ConflictException")
}

func TestPCSStorageCompetingAssociationOrders(t *testing.T) {
	for _, deleteFirst := range []bool{true, false} {
		t.Run(fmt.Sprint(deleteFirst), func(t *testing.T) {
			h := newPCSHarness(t)
			cluster, group := pcsAssociationSeed(t, h, "ordering")
			original := h.engine.cfg.Authorize
			originalSnapshot := h.engine.cfg.AuthorizeSnapshot
			intervened := false
			attach := func() error {
				_, err := pcsStorageMutation(h, t.Context(), "CreateQueue", map[string]any{"clusterIdentifier": cluster, "queueName": "competing", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}})
				return err
			}
			remove := func() reply {
				return h.json1("pcs", "DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group})
			}
			h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
				target := "pcs:CreateQueue"
				if !deleteFirst {
					target = "pcs:DeleteComputeNodeGroup"
				}
				if action == target && !intervened {
					intervened = true
					if deleteFirst {
						expect(t, remove(), 200, "")
					} else {
						if err := attach(); err != nil {
							t.Fatal(err)
						}
					}
				}
				return original(ctx, principal, action, resource)
			}
			h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
				decide, err := originalSnapshot(ctx, principal)
				if err != nil {
					return nil, err
				}
				return func(action, resource string) string {
					if !deleteFirst && action == "pcs:DeleteComputeNodeGroup" && !intervened {
						intervened = true
						if err := attach(); err != nil {
							t.Fatal(err)
						}
					}
					return decide(action, resource)
				}, nil
			}
			if deleteFirst {
				var missing *fault
				if err := attach(); !errors.As(err, &missing) || missing.kind != "notfound" {
					t.Fatalf("expected missing current group: %v", err)
				}
			} else {
				expect(t, remove(), 400, "ConflictException")
			}
			if !intervened {
				t.Fatal("competing authorized operation did not execute")
			}
		})
	}
}

func TestPCSQueueAssociationRejectsCorruptParentIdentity(t *testing.T) {
	h := newPCSHarness(t)
	cluster, group := pcsAssociationSeed(t, h, "canonical")
	other, _ := pcsAssociationSeed(t, h, "different")
	made := pcsStoredConfiguration(t, h, "CreateQueue", map[string]any{"clusterIdentifier": cluster, "queueName": "canonicalqueue", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}})
	queueARN := str(made["queue"].(map[string]any)["arn"])
	for _, kind := range []string{"queue", "computeNodeGroup"} {
		t.Run(kind, func(t *testing.T) {
			arn := queueARN
			if kind == "computeNodeGroup" {
				arn = "arn:aws:pcs:us-east-1:000000000000:cluster/" + cluster + "/computenodegroup/" + group
			}
			saved, err := findARN(h.db, "pcs", arn)
			if err != nil {
				t.Fatal(err)
			}
			original, _ := json.Marshal(saved.Document)
			saved.Document["clusterId"] = other
			corrupt, _ := json.Marshal(saved.Document)
			if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=? WHERE arn=?", string(corrupt), arn); err != nil {
				t.Fatal(err)
			}
			result := h.json1("pcs", "UpdateQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": "canonicalqueue", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}})
			if result.status != 500 {
				t.Fatalf("corrupt identity admitted: %d", result.status)
			}
			var after string
			if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE arn=?", arn).Scan(&after); err != nil || after != string(corrupt) {
				t.Fatal("corrupt state rewritten", err)
			}
			if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=? WHERE arn=?", string(original), arn); err != nil {
				t.Fatal(err)
			}
		})
	}
}
