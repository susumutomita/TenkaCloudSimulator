package catalog

import (
	"reflect"
	"testing"
)

func TestPCSDeleteClusterOriginalEmptyBody(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	pcsContextGrant(t, owner)
	created := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-empty-body"))
	expect(t, created, 200, "")
	cluster := created.body["cluster"].(map[string]any)
	deleted := h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": cluster["id"], "clientToken": "delete-empty-body-token"})
	expect(t, deleted, 200, "")
	if deleted.raw != "" {
		t.Fatalf("DeleteCluster must have zero success body octets, got %q", deleted.raw)
	}
}

func TestPCSDeleteClusterRetainedTokenDoesNotDeleteReplacement(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	peerOwner, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
	pcsContextGrant(t, owner)
	pcsContextGrant(t, peerOwner)
	expect(t, peer.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-peer")), 200, "")
	peerBefore := pcsContextFrame(t, peer.db)
	input := pcsClusterTagInput("delete-same-name")
	created := h.json1("pcs", "CreateCluster", input)
	expect(t, created, 200, "")
	original := created.body["cluster"].(map[string]any)
	deletion := map[string]any{"clusterIdentifier": input["clusterName"], "clientToken": "delete-original-lifetime"}
	expect(t, h.json1("pcs", "DeleteCluster", deletion), 200, "")
	input["clientToken"] = "create-replacement-lifetime"
	created = h.json1("pcs", "CreateCluster", input)
	expect(t, created, 200, "")
	replacement := created.body["cluster"].(map[string]any)
	if replacement["id"] == original["id"] {
		t.Fatal("replacement reused the old physical identity")
	}
	before := pcsContextFrame(t, h.db)
	replayed := h.json1("pcs", "DeleteCluster", deletion)
	expect(t, replayed, 200, "")
	stillSaved := h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": replacement["id"]})
	expect(t, stillSaved, 200, "")
	if replayed.raw != "" || !reflect.DeepEqual(stillSaved.body["cluster"], replacement) || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerBefore, pcsContextFrame(t, peer.db)) {
		t.Fatal("retained delete replay changed the replacement or peer")
	}
}
