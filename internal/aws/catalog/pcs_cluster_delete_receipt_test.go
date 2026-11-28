package catalog

import (
	"reflect"
	"strings"
	"testing"
)

func TestPCSDeleteClusterDamagedRetainedReceiptsAndRepair(t *testing.T) {
	for _, mode := range []string{"foreign-region", "child-arn", "wrong-live-target", "wrong-retired-target", "bad-fingerprint", "bad-timestamp"} {
		t.Run(mode, func(t *testing.T) {
			owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
			pcsContextGrant(t, owner)
			other, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
			pcsContextGrant(t, other)
			expect(t, peer.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-ledger-peer")), 200, "")
			peerFrame := pcsContextFrame(t, peer.db)
			made := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-ledger-original"))
			expect(t, made, 200, "")
			original := made.body["cluster"].(map[string]any)
			made = h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-ledger-other"))
			expect(t, made, 200, "")
			sibling := made.body["cluster"].(map[string]any)
			input := map[string]any{"clusterIdentifier": original["id"], "clientToken": "delete-ledger-original-token"}
			expect(t, h.json1("pcs", "DeleteCluster", input), 200, "")
			if mode == "wrong-retired-target" {
				expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": sibling["id"], "clientToken": "delete-ledger-other-token"}), 200, "")
			}
			var fingerprint, arn string
			var created int64
			if err := h.db.QueryRow("SELECT fingerprint,arn,created FROM aws_catalog_idempotency WHERE operation='DeleteCluster' AND token=?", input["clientToken"]).Scan(&fingerprint, &arn, &created); err != nil {
				t.Fatal(err)
			}
			brokenARN, brokenFingerprint := arn, fingerprint
			var brokenCreated any = created
			expectedCode, expectedStatus := "InternalServerException", 500
			switch mode {
			case "foreign-region":
				brokenARN = strings.Replace(arn, "us-east-1", "us-west-2", 1)
			case "child-arn":
				brokenARN = arn + "/queue/pcs_abcdefghij"
			case "wrong-live-target", "wrong-retired-target":
				brokenARN = str(sibling["arn"])
				expectedCode, expectedStatus = "ConflictException", 400
			case "bad-fingerprint":
				brokenFingerprint = "not-a-hash"
			case "bad-timestamp":
				brokenCreated = "not-an-integer"
			}
			if _, err := h.db.Exec("UPDATE aws_catalog_idempotency SET fingerprint=?,arn=?,created=? WHERE operation='DeleteCluster' AND token=?", brokenFingerprint, brokenARN, brokenCreated, input["clientToken"]); err != nil {
				t.Fatal(err)
			}
			if mode == "bad-fingerprint" {
				pcsDeleteGrant(t, owner, str(sibling["arn"]))
				deniedFrame := pcsContextFrame(t, h.db)
				expect(t, h.json1("pcs", "DeleteCluster", input), 403, "AccessDeniedException")
				if !reflect.DeepEqual(deniedFrame, pcsContextFrame(t, h.db)) {
					t.Fatal("denied caller learned or changed corrupt receipt data")
				}
				pcsContextGrant(t, owner)
			}
			before := pcsContextFrame(t, h.db)
			refused := h.json1("pcs", "DeleteCluster", input)
			expect(t, refused, expectedStatus, expectedCode)
			if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
				t.Fatal("damaged retained receipt changed owner or peer")
			}
			if _, err := h.db.Exec("UPDATE aws_catalog_idempotency SET fingerprint=?,arn=?,created=? WHERE operation='DeleteCluster' AND token=?", fingerprint, arn, created, input["clientToken"]); err != nil {
				t.Fatal(err)
			}
			repairedBefore := pcsContextFrame(t, h.db)
			replay := h.json1("pcs", "DeleteCluster", input)
			expect(t, replay, 200, "")
			if replay.raw != "" || !reflect.DeepEqual(repairedBefore, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
				t.Fatal("repaired receipt failed genuine read-only replay")
			}
		})
	}
}

func TestPCSDeleteClusterRemovedReceiptIsFreshIntent(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	pcsContextGrant(t, owner)
	input := pcsClusterTagInput("delete-lost-ledger")
	made := h.json1("pcs", "CreateCluster", input)
	expect(t, made, 200, "")
	original := made.body["cluster"].(map[string]any)
	deletion := map[string]any{"clusterIdentifier": input["clusterName"], "clientToken": "delete-lost-ledger-token"}
	expect(t, h.json1("pcs", "DeleteCluster", deletion), 200, "")
	input["clientToken"] = "delete-lost-ledger-replacement"
	made = h.json1("pcs", "CreateCluster", input)
	expect(t, made, 200, "")
	replacement := made.body["cluster"].(map[string]any)
	if original["id"] == replacement["id"] {
		t.Fatal("replacement reused identity")
	}
	// One ledger cannot detect removal of its only historical witness. This
	// explicit limit must not be reported as a fail-closed or permanent guarantee.
	if _, err := h.db.Exec("DELETE FROM aws_catalog_idempotency WHERE operation='DeleteCluster' AND token=?", deletion["clientToken"]); err != nil {
		t.Fatal(err)
	}
	fresh := h.json1("pcs", "DeleteCluster", deletion)
	expect(t, fresh, 200, "")
	if fresh.raw != "" {
		t.Fatal("fresh intent returned a body")
	}
	expect(t, h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": replacement["id"]}), 400, "ResourceNotFoundException")
	var arn string
	if err := h.db.QueryRow("SELECT arn FROM aws_catalog_idempotency WHERE operation='DeleteCluster' AND token=?", deletion["clientToken"]).Scan(&arn); err != nil {
		t.Fatal(err)
	}
	if arn != replacement["arn"] {
		t.Fatal("missing receipt was silently treated as original replay")
	}
}

func TestPCSDeleteClusterConcurrentOrdinaryCalls(t *testing.T) {
	for _, sameToken := range []bool{true, false} {
		t.Run(map[bool]string{true: "identical-token", false: "distinct-tokens"}[sameToken], func(t *testing.T) {
			owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
			pcsContextGrant(t, owner)
			peerOwner, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
			pcsContextGrant(t, peerOwner)
			expect(t, peer.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-concurrent-peer")), 200, "")
			peerBefore := pcsContextFrame(t, peer.db)
			made := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-concurrent"))
			expect(t, made, 200, "")
			cluster := made.body["cluster"].(map[string]any)
			start := make(chan struct{})
			results := make(chan reply, 2)
			for i := 0; i < 2; i++ {
				token := "delete-concurrent-first"
				if !sameToken && i == 1 {
					token = "delete-concurrent-second"
				}
				go func(token string) {
					<-start
					results <- h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": cluster["id"], "clientToken": token})
				}(token)
			}
			close(start)
			success, missing := 0, 0
			for i := 0; i < 2; i++ {
				result := <-results
				if result.status == 200 {
					success++
					if result.raw != "" {
						t.Fatal("concurrent success returned a body")
					}
				} else {
					expect(t, result, 400, "ResourceNotFoundException")
					missing++
				}
			}
			if sameToken && (success != 2 || missing != 0) || !sameToken && (success != 1 || missing != 1) {
				t.Fatal("ordinary concurrent result count does not match retained intent", success, missing)
			}
			var receipts int
			if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency WHERE service='pcs' AND operation='DeleteCluster'").Scan(&receipts); err != nil {
				t.Fatal(err)
			}
			if receipts != 1 || !reflect.DeepEqual(peerBefore, pcsContextFrame(t, peer.db)) {
				t.Fatal("concurrent retirement duplicated receipt or changed peer")
			}
			expect(t, h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": cluster["id"]}), 400, "ResourceNotFoundException")
			// These start-gated native calls do not claim forced SQL interleaving.
		})
	}
}

func TestPCSDeleteClusterReceiptCannotAcknowledgeRestoredPhysicalRow(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	pcsContextGrant(t, owner)
	peerOwner, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
	pcsContextGrant(t, peerOwner)
	expect(t, peer.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-restore-peer")), 200, "")
	peerFrame := pcsContextFrame(t, peer.db)
	made := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-restore-original"))
	expect(t, made, 200, "")
	cluster := made.body["cluster"].(map[string]any)
	var document, tags string
	var seq, generation int64
	if err := h.db.QueryRow("SELECT document,tags,seq,generation FROM aws_catalog_resources WHERE arn=?", cluster["arn"]).Scan(&document, &tags, &seq, &generation); err != nil {
		t.Fatal(err)
	}
	input := map[string]any{"clusterIdentifier": cluster["id"], "clientToken": "delete-restore-receipt"}
	expect(t, h.json1("pcs", "DeleteCluster", input), 200, "")
	// Simulate a damaged store that restores the exact retired row while retaining
	// its committed deletion receipt. Do not silently delete or acknowledge it.
	if _, err := h.db.Exec("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('pcs','us-east-1','cluster','',?,?,?,?,?,?,?)", cluster["id"], cluster["name"], cluster["arn"], document, tags, seq, generation); err != nil {
		t.Fatal(err)
	}
	before := pcsContextFrame(t, h.db)
	expect(t, h.json1("pcs", "DeleteCluster", input), 500, "InternalServerException")
	if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
		t.Fatal("inconsistent receipt silently changed the restored resource")
	}
	// Targeted fixture repair restores the known committed physical absence.
	if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE service='pcs' AND arn=?", cluster["arn"]); err != nil {
		t.Fatal(err)
	}
	repairedFrame := pcsContextFrame(t, h.db)
	replay := h.json1("pcs", "DeleteCluster", input)
	expect(t, replay, 200, "")
	if replay.raw != "" || !reflect.DeepEqual(repairedFrame, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerFrame, pcsContextFrame(t, peer.db)) {
		t.Fatal("repaired retained receipt did not replay read-only")
	}
}
