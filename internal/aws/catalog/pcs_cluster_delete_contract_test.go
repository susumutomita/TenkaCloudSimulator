package catalog

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func pcsDeleteGrant(t *testing.T, owner *core.Store, arns ...string) {
	t.Helper()
	if err := core.NewIdentities(owner).Set("fixture", core.Policy{Version: "2012-10-17", Statement: core.Statements{
		{Effect: "Allow", Action: core.StringList{"pcs:CreateCluster", "pcs:TagResource", "pcs:GetCluster", "pcs:ListTagsForResource"}, Resource: core.StringList{"*"}},
		{Effect: "Allow", Action: core.StringList{"pcs:DeleteCluster"}, Resource: core.StringList(arns)},
	}}); err != nil {
		t.Fatal(err)
	}
}

func TestPCSDeleteClusterSavedAuthorityAndReopen(t *testing.T) {
	path := t.TempDir() + "/owner.sqlite"
	owner, h := pcsContextTeam(t, path)
	other, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
	pcsContextGrant(t, owner)
	pcsContextGrant(t, other)
	expect(t, peer.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-authority-peer")), 200, "")
	peerFrame := pcsContextFrame(t, peer.db)
	input := pcsClusterTagInput("delete-authority")
	created := h.json1("pcs", "CreateCluster", input)
	expect(t, created, 200, "")
	original := created.body["cluster"].(map[string]any)
	deletion := map[string]any{"clusterIdentifier": input["clusterName"], "clientToken": "delete-authority-token"}
	first := h.json1("pcs", "DeleteCluster", deletion)
	expect(t, first, 200, "")
	if first.raw != "" {
		t.Fatal("original body is not empty")
	}
	persisted := pcsContextFrame(t, h.db)
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	owner, h = pcsContextTeam(t, path)
	if !reflect.DeepEqual(persisted, pcsContextFrame(t, h.db)) {
		t.Fatal("reopen changed saved retirement")
	}
	replay := h.json1("pcs", "DeleteCluster", deletion)
	expect(t, replay, 200, "")
	if replay.raw != "" || !reflect.DeepEqual(persisted, pcsContextFrame(t, h.db)) {
		t.Fatal("replay after reopen changed state")
	}
	input["clientToken"] = "delete-authority-replacement"
	made := h.json1("pcs", "CreateCluster", input)
	expect(t, made, 200, "")
	replacement := made.body["cluster"].(map[string]any)
	originalARN := str(original["arn"])
	newARN := str(replacement["arn"])
	pcsDeleteGrant(t, owner, newARN)
	for _, identifier := range []any{input["clusterName"], replacement["id"]} {
		before := pcsContextFrame(t, h.db)
		denied := h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": identifier, "clientToken": deletion["clientToken"]})
		expect(t, denied, 403, "AccessDeniedException")
		if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
			t.Fatal("revoked saved-ARN replay changed owner or peer")
		}
	}
	if err := core.NewIdentities(owner).Set("fixture", core.Policy{Version: "2012-10-17", Statement: core.Statements{
		{Effect: "Allow", Action: core.StringList{"pcs:*"}, Resource: core.StringList{"*"}},
		{Effect: "Deny", Action: core.StringList{"pcs:DeleteCluster"}, Resource: core.StringList{originalARN}},
	}}); err != nil {
		t.Fatal(err)
	}
	deniedFrame := pcsContextFrame(t, h.db)
	for _, identifier := range []any{input["clusterName"], replacement["id"]} {
		expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": identifier, "clientToken": deletion["clientToken"]}), 403, "AccessDeniedException")
		if !reflect.DeepEqual(deniedFrame, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
			t.Fatal("explicit saved-target denial changed state")
		}
	}
	pcsDeleteGrant(t, owner, originalARN)
	before := pcsContextFrame(t, h.db)
	replay = h.json1("pcs", "DeleteCluster", deletion)
	expect(t, replay, 200, "")
	if replay.raw != "" || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("saved-only grant adopted replacement")
	}
	changed := h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": replacement["id"], "clientToken": deletion["clientToken"]})
	expect(t, changed, 400, "ConflictException")
	if changed.body["resourceId"] != original["id"] || changed.body["resourceType"] != "cluster" || str(changed.body["message"]) == "" || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("changed-token conflict lost original identity or changed state")
	}
	expect(t, h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": replacement["id"]}), 200, "")
	pcsDeleteGrant(t, owner, newARN)
	final := h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": replacement["id"], "clientToken": "delete-new-lifetime"})
	expect(t, final, 200, "")
	if final.raw != "" || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
		t.Fatal("fresh delete changed peer or returned a body")
	}
	expect(t, h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": replacement["id"]}), 400, "ResourceNotFoundException")
}

func TestPCSDeleteClusterReceiptWindowBoundary(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	pcsContextGrant(t, owner)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	h.engine.cfg.Now = func() time.Time { return now }
	input := pcsClusterTagInput("delete-window")
	made := h.json1("pcs", "CreateCluster", input)
	expect(t, made, 200, "")
	old := made.body["cluster"].(map[string]any)
	deletion := map[string]any{"clusterIdentifier": input["clusterName"], "clientToken": "delete-window-token"}
	expect(t, h.json1("pcs", "DeleteCluster", deletion), 200, "")
	input["clientToken"] = "delete-window-replacement"
	made = h.json1("pcs", "CreateCluster", input)
	expect(t, made, 200, "")
	replacement := made.body["cluster"].(map[string]any)
	pcsDeleteGrant(t, owner, str(old["arn"]))
	now = now.Add(24*time.Hour - time.Second)
	before := pcsContextFrame(t, h.db)
	replay := h.json1("pcs", "DeleteCluster", deletion)
	expect(t, replay, 200, "")
	if replay.raw != "" || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("live receipt expired early")
	}
	now = now.Add(time.Second)
	expect(t, h.json1("pcs", "DeleteCluster", deletion), 403, "AccessDeniedException")
	if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("expired fresh intent bypassed current target permission")
	}
	pcsDeleteGrant(t, owner, str(replacement["arn"]))
	deleted := h.json1("pcs", "DeleteCluster", deletion)
	expect(t, deleted, 200, "")
	if deleted.raw != "" {
		t.Fatal("expired fresh deletion returned a body")
	}
	expect(t, h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": replacement["id"]}), 400, "ResourceNotFoundException")
	var arn string
	if err := h.db.QueryRow("SELECT arn FROM aws_catalog_idempotency WHERE service='pcs' AND operation='DeleteCluster' AND token=?", deletion["clientToken"]).Scan(&arn); err != nil {
		t.Fatal(err)
	}
	if arn != replacement["arn"] {
		t.Fatal("expiry did not establish the actual fresh physical intent")
	}
}

func TestPCSDeleteClusterEachChildKindBlocksWithoutCascade(t *testing.T) {
	for _, kind := range []string{"queue", "computeNodeGroup"} {
		t.Run(kind, func(t *testing.T) {
			owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
			pcsContextGrant(t, owner)
			other, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
			pcsContextGrant(t, other)
			expect(t, peer.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-child-peer")), 200, "")
			peerFrame := pcsContextFrame(t, peer.db)
			// Historical component fixture: no claim of current scheduler admission.
			cluster, group := pcsAssociationSeed(t, h, "delete-with-child")
			var queue string
			if kind == "queue" {
				saved := pcsStoredConfiguration(t, h, "CreateQueue", map[string]any{"clusterIdentifier": cluster, "queueName": "remaining-queue", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}})
				queue = str(saved["queue"].(map[string]any)["id"])
				expect(t, h.json1("pcs", "UpdateQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": queue, "computeNodeGroupConfigurations": []any{}}), 200, "")
				expect(t, h.json1("pcs", "DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group}), 200, "")
			}
			before := pcsContextFrame(t, h.db)
			input := map[string]any{"clusterIdentifier": cluster, "clientToken": "delete-child-guard"}
			blocked := h.json1("pcs", "DeleteCluster", input)
			expect(t, blocked, 400, "ConflictException")
			if blocked.body["resourceId"] != cluster || blocked.body["resourceType"] != "cluster" || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
				t.Fatal("child guard changed state or omitted modeled target")
			}
			if kind == "queue" {
				expect(t, h.json1("pcs", "DeleteQueue", map[string]any{"clusterIdentifier": cluster, "queueIdentifier": queue}), 200, "")
			} else {
				expect(t, h.json1("pcs", "DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": cluster, "computeNodeGroupIdentifier": group}), 200, "")
			}
			repaired := h.json1("pcs", "DeleteCluster", input)
			expect(t, repaired, 200, "")
			if repaired.raw != "" || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
				t.Fatal("child cleanup did not permit genuine scoped retirement")
			}
		})
	}
}

func TestPCSDeleteClusterUsesOneCapturedPolicyRevision(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	pcsContextGrant(t, owner)
	made := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-captured-policy"))
	expect(t, made, 200, "")
	cluster := made.body["cluster"].(map[string]any)
	original := h.engine.cfg.AuthorizeSnapshot
	captures, decisions := 0, 0
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
		captures++
		decide, err := original(ctx, principal)
		if err != nil {
			return nil, err
		}
		// This real replacement occurs after the policy was captured and before
		// the catalog owns its transaction connection, never under the Tx.
		if err := core.NewIdentities(owner).Set("fixture", core.Policy{Version: "2012-10-17", Statement: core.Statements{
			{Effect: "Allow", Action: core.StringList{"pcs:*"}, Resource: core.StringList{"*"}},
			{Effect: "Deny", Action: core.StringList{"pcs:DeleteCluster"}, Resource: core.StringList{str(cluster["arn"])}},
		}}); err != nil {
			return nil, err
		}
		return func(action, arn string) string {
			decisions++
			if action != "pcs:DeleteCluster" || arn != cluster["arn"] {
				t.Error("captured authority used a different action or target")
			}
			return decide(action, arn)
		}, nil
	}
	input := map[string]any{"clusterIdentifier": cluster["id"], "clientToken": "delete-captured-policy-token"}
	deleted := h.json1("pcs", "DeleteCluster", input)
	expect(t, deleted, 200, "")
	if captures != 1 || decisions != 1 || deleted.raw != "" {
		t.Fatal("retirement did not use one captured policy decision", captures, decisions)
	}
	h.engine.cfg.AuthorizeSnapshot = original
	before := pcsContextFrame(t, h.db)
	expect(t, h.json1("pcs", "DeleteCluster", input), 403, "AccessDeniedException")
	if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("following denied replay changed state")
	}
}
