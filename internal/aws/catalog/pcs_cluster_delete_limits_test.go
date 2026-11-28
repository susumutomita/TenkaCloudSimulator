package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func pcsDeleteRegion(t *testing.T, h *harness, region, operation string, input map[string]any) reply {
	t.Helper()
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", h.binding("pcs").model.Metadata.TargetPrefix+"."+operation)
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	sign(req, "pcs", region)
	return h.do(req)
}

func TestPCSDeleteClusterTokenNamespacesAreIndependent(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	pcsContextGrant(t, owner)
	peerOwner, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
	pcsContextGrant(t, peerOwner)
	input := pcsClusterTagInput("delete-scope")
	token := "same-lexical-native-token"
	// The same lexical create token does not conflict with a delete receipt.
	input["clientToken"] = token
	for _, call := range []struct {
		team   *harness
		region string
	}{{h, "us-east-1"}, {h, "us-west-2"}, {peer, "us-east-1"}} {
		made := pcsDeleteRegion(t, call.team, call.region, "CreateCluster", input)
		expect(t, made, 200, "")
	}
	beforePeer := pcsContextFrame(t, peer.db)
	first := h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": input["clusterName"], "clientToken": token})
	expect(t, first, 200, "")
	if !reflect.DeepEqual(beforePeer, pcsContextFrame(t, peer.db)) {
		t.Fatal("owner imported peer state")
	}
	west := pcsDeleteRegion(t, h, "us-west-2", "GetCluster", map[string]any{"clusterIdentifier": input["clusterName"]})
	expect(t, west, 200, "")
	// Another owned Region/team has a genuinely fresh request, not an imported
	// replay or a mandatory denial. Each must retire its own existing resource.
	for _, call := range []struct {
		team   *harness
		region string
	}{{h, "us-west-2"}, {peer, "us-east-1"}} {
		result := pcsDeleteRegion(t, call.team, call.region, "DeleteCluster", map[string]any{"clusterIdentifier": input["clusterName"], "clientToken": token})
		expect(t, result, 200, "")
		if result.raw != "" {
			t.Fatal("scoped fresh delete returned a body")
		}
		expect(t, pcsDeleteRegion(t, call.team, call.region, "GetCluster", map[string]any{"clusterIdentifier": input["clusterName"]}), 400, "ResourceNotFoundException")
	}
}

func TestPCSDeleteClusterUnavailableSnapshotAndValidation(t *testing.T) {
	for _, mode := range []string{"missing", "empty", "error"} {
		t.Run(mode, func(t *testing.T) {
			owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
			pcsContextGrant(t, owner)
			made := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-snapshot"))
			expect(t, made, 200, "")
			cluster := made.body["cluster"].(map[string]any)
			switch mode {
			case "missing":
				h.engine.cfg.AuthorizeSnapshot = nil
			case "empty":
				h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, nil }
			case "error":
				h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
					return nil, fmt.Errorf("owned snapshot unavailable")
				}
			}
			before := pcsContextFrame(t, h.db)
			expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": cluster["id"], "clientToken": "delete-snapshot-token"}), 500, "InternalServerException")
			if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
				t.Fatal("unavailable snapshot became a token write")
			}
			// Raw omission keeps the original single-action adapter even when the
			// newly required receipt snapshot cannot be obtained.
			omitted := h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": cluster["id"]})
			expect(t, omitted, 200, "")
			if omitted.raw != "" {
				t.Fatal("omitted token success returned a body")
			}
		})
	}
	owner, h := pcsContextTeam(t, t.TempDir()+"/validation.sqlite")
	pcsContextGrant(t, owner)
	made := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-validation"))
	expect(t, made, 200, "")
	cluster := made.body["cluster"].(map[string]any)
	for _, input := range []map[string]any{
		{"clusterIdentifier": cluster["id"], "clientToken": "short"},
		{"clusterIdentifier": cluster["id"], "clientToken": string(bytes.Repeat([]byte{'x'}, 101))},
		{"clusterIdentifier": cluster["arn"], "clientToken": "delete-invalid-arn"},
		{"clusterIdentifier": cluster["id"], "clientToken": "delete-unknown-field", "unknown": true},
	} {
		before := pcsContextFrame(t, h.db)
		expect(t, h.json1("pcs", "DeleteCluster", input), 400, "ValidationException")
		if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
			t.Fatal("invalid delete input changed state")
		}
	}
	// The official identifier accepts unknown physical IDs of other lengths;
	// don't mistake the local generator's length for a wire-input requirement.
	missing := h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": "pcs_missing", "clientToken": "delete-missing-target"})
	expect(t, missing, 400, "ResourceNotFoundException")
	if missing.body["resourceId"] != "pcs_missing" || missing.body["resourceType"] != "cluster" {
		t.Fatal("missing target omitted modeled fields")
	}
}

func TestPCSDeleteClusterSharedReceiptCapAndLiveReplay(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	pcsContextGrant(t, owner)
	peerOwner, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
	pcsContextGrant(t, peerOwner)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	h.engine.cfg.Now = func() time.Time { return now }
	input := pcsClusterTagInput("delete-cap-live")
	delete(input, "clientToken")
	made := h.json1("pcs", "CreateCluster", input)
	expect(t, made, 200, "")
	original := made.body["cluster"].(map[string]any)
	deletion := map[string]any{"clusterIdentifier": original["id"], "clientToken": "delete-cap-retained"}
	expect(t, h.json1("pcs", "DeleteCluster", deletion), 200, "")
	input["clusterName"] = "delete-cap-fresh"
	made = h.json1("pcs", "CreateCluster", input)
	expect(t, made, 200, "")
	fresh := made.body["cluster"].(map[string]any)
	expect(t, peer.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-cap-peer")), 200, "")
	peerFrame := pcsContextFrame(t, peer.db)
	// A physically populated historical receipt fixture tests the shared budget;
	// this is not a claim that this test executed 10,000 native retirements.
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	statement, err := tx.Prepare("INSERT INTO aws_catalog_idempotency(service,region,operation,token,fingerprint,arn,created) VALUES('pcs','us-east-1','DeleteCluster',?,?,?,?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxIdempotencyRows-1; i++ {
		id := fmt.Sprintf("pcs_%010d", i)
		arn := "arn:aws:pcs:us-east-1:000000000000:cluster/" + id
		canonical, err := json.Marshal(map[string]any{"physicalARN": arn, "request": map[string]any{"clusterIdentifier": id}})
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(canonical)
		if _, err := statement.Exec(fmt.Sprintf("retained-history-%05d", i), hex.EncodeToString(digest[:]), arn, now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if err := statement.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	before := pcsContextFrame(t, h.db)
	replay := h.json1("pcs", "DeleteCluster", deletion)
	expect(t, replay, 200, "")
	if replay.raw != "" || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("live replay depended on free capacity")
	}
	request := map[string]any{"clusterIdentifier": fresh["id"], "clientToken": "delete-cap-new-request"}
	expect(t, h.json1("pcs", "DeleteCluster", request), 400, "ValidationException")
	if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
		t.Fatal("capacity refusal deleted resource or peer")
	}
	expect(t, h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": fresh["id"]}), 200, "")
	now = now.Add(24 * time.Hour)
	repaired := h.json1("pcs", "DeleteCluster", request)
	expect(t, repaired, 200, "")
	if repaired.raw != "" {
		t.Fatal("reclaimed-cap delete returned a body")
	}
	var count int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
		t.Fatal("expiration reclaimed live/peer state or omitted new receipt")
	}
}
