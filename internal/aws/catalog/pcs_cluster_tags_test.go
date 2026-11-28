package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
	"reflect"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func pcsClusterTagInput(name string) map[string]any {
	return map[string]any{"clusterName": name, "scheduler": map[string]any{"type": "SLURM", "version": "24.11"}, "size": "SMALL", "networking": map[string]any{"subnetIds": []any{"subnet-0a1b2c3d"}}, "tags": map[string]any{"team": "blue"}, "clientToken": "tagged-" + name}
}

func TestPCSTaggedClusterRequiresBothNativeActions(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	peerHost, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
	pcsContextGrant(t, peerHost)
	peerInput := pcsClusterTagInput("peer-pending")
	delete(peerInput, "tags")
	expect(t, peer.json1("pcs", "CreateCluster", peerInput), 200, "")
	other := pcsContextFrame(t, peer.db)
	identities := core.NewIdentities(owner)
	policies := []core.Statements{
		{{Effect: "Allow", Action: core.StringList{"pcs:CreateCluster"}, Resource: core.StringList{"*"}}},
		{{Effect: "Allow", Action: core.StringList{"pcs:TagResource"}, Resource: core.StringList{"*"}}},
		{{Effect: "Allow", Action: core.StringList{"pcs:*"}, Resource: core.StringList{"*"}}, {Effect: "Deny", Action: core.StringList{"pcs:TagResource"}, Resource: core.StringList{"*"}}},
		{{Effect: "Allow", Action: core.StringList{"pcs:*"}, Resource: core.StringList{"*"}}, {Effect: "Deny", Action: core.StringList{"pcs:CreateCluster"}, Resource: core.StringList{"*"}}},
	}
	for _, statements := range policies {
		if err := identities.Set("fixture", core.Policy{Version: "2012-10-17", Statement: statements}); err != nil {
			t.Fatal(err)
		}
		before := pcsContextFrame(t, h.db)
		got := h.json1("pcs", "CreateCluster", pcsClusterTagInput("denied-pending"))
		expect(t, got, 403, "AccessDeniedException")
		if got.body["cluster"] != nil || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(other, pcsContextFrame(t, peer.db)) {
			t.Fatal("denied tagged creation changed protected state")
		}
	}
}

func pcsClusterTagPolicy(resources ...string) core.Policy {
	return core.Policy{Version: "2012-10-17", Statement: core.Statements{
		{Effect: "Allow", Action: core.StringList{"pcs:CreateCluster"}, Resource: core.StringList{"*"}},
		{Effect: "Allow", Action: core.StringList{"pcs:TagResource"}, Resource: core.StringList(resources)},
		{Effect: "Allow", Action: core.StringList{"pcs:GetCluster", "pcs:DeleteCluster", "pcs:ListClusters", "pcs:ListTagsForResource"}, Resource: core.StringList{"*"}},
	}}
}

func TestPCSTaggedClusterPhysicalReplayAndRetirement(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	peerHost, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
	pcsContextGrant(t, peerHost)
	peerInput := pcsClusterTagInput("peer-live")
	delete(peerInput, "tags")
	expect(t, peer.json1("pcs", "CreateCluster", peerInput), 200, "")
	other := pcsContextFrame(t, peer.db)
	identities := core.NewIdentities(owner)
	set := func(p core.Policy) {
		t.Helper()
		if err := identities.Set("fixture", p); err != nil {
			t.Fatal(err)
		}
	}
	set(pcsClusterTagPolicy("arn:aws:pcs:us-east-1:000000000000:cluster/*"))
	capture := h.engine.cfg.AuthorizeSnapshot
	captures := 0
	var checks [][2]string
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, name string) (func(string, string) string, error) {
		captures++
		decide, err := capture(ctx, name)
		if err != nil {
			return nil, err
		}
		return func(action, target string) string {
			checks = append(checks, [2]string{action, target})
			return decide(action, target)
		}, nil
	}
	input := pcsClusterTagInput("tagged-live")
	first := h.json1("pcs", "CreateCluster", input)
	expect(t, first, 200, "")
	cluster := first.body["cluster"].(map[string]any)
	id, arn := str(cluster["id"]), str(cluster["arn"])
	if cluster["status"] != "CREATING" || cluster["endpoints"] != nil || cluster["authKey"] != nil {
		t.Fatal("tag authorization claimed provisioning")
	}
	if captures != 1 || !reflect.DeepEqual(checks, [][2]string{{"pcs:CreateCluster", "*"}, {"pcs:TagResource", arn}}) {
		t.Fatalf("wrong policy capture/targets: %d %v", captures, checks)
	}
	tags := h.json1("pcs", "ListTagsForResource", map[string]any{"resourceArn": arn})
	expect(t, tags, 200, "")
	if !reflect.DeepEqual(tags.body["tags"], map[string]any{"team": "blue"}) {
		t.Fatal("tags not persisted", tags.body)
	}
	// Only the exact saved ARN is permitted now. The new random candidate for a
	// replay is not the authority target and must never cause a false denial.
	set(pcsClusterTagPolicy(arn))
	before := pcsContextFrame(t, h.db)
	replay := h.json1("pcs", "CreateCluster", input)
	expect(t, replay, 200, "")
	if !reflect.DeepEqual(first.body, replay.body) || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("exact replay changed its saved resource")
	}
	if checks[len(checks)-1] != [2]string{"pcs:TagResource", arn} {
		t.Fatal("replay checked a different resource")
	}
	denied := pcsClusterTagPolicy(arn)
	denied.Statement = append(denied.Statement, core.Statement{Effect: "Deny", Action: core.StringList{"pcs:TagResource"}, Resource: core.StringList{arn}})
	set(denied)
	before = pcsContextFrame(t, h.db)
	changed := pcsClusterTagInput("tagged-live")
	changed["size"] = "MEDIUM"
	for _, body := range []map[string]any{input, changed} {
		got := h.json1("pcs", "CreateCluster", body)
		expect(t, got, 403, "AccessDeniedException")
		if got.body["cluster"] != nil || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
			t.Fatal("revoked replay disclosed/published a receipt")
		}
	}
	set(pcsClusterTagPolicy(arn))
	expect(t, h.json1("pcs", "CreateCluster", input), 200, "")
	before = pcsContextFrame(t, h.db)
	mismatch := h.json1("pcs", "CreateCluster", changed)
	expect(t, mismatch, 400, "ConflictException")
	if mismatch.body["resourceId"] != id || mismatch.body["resourceType"] != "cluster" || str(mismatch.body["message"]) == "" {
		t.Fatal("token mismatch omitted modeled conflict resource", mismatch.body)
	}
	if mismatch.status != 400 || mismatch.body["cluster"] != nil || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("token mismatch changed state", mismatch.body)
	}
	expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": id}), 200, "")
	before = pcsContextFrame(t, h.db)
	retired := h.json1("pcs", "CreateCluster", input)
	expect(t, retired, 400, "ConflictException")
	if retired.body["resourceId"] != id || retired.body["resourceType"] != "cluster" || str(retired.body["message"]) == "" {
		t.Fatal("retired replay omitted modeled conflict resource", retired.body)
	}
	if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("retired token resurrected a cluster")
	}
	set(pcsClusterTagPolicy("arn:aws:pcs:us-east-1:000000000000:cluster/*"))
	input["clientToken"] = "fresh-tagged-lifetime"
	next := h.json1("pcs", "CreateCluster", input)
	expect(t, next, 200, "")
	nextID := str(next.body["cluster"].(map[string]any)["id"])
	if nextID == id {
		t.Fatal("same name adopted retired identity")
	}
	expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": nextID}), 200, "")
	if !reflect.DeepEqual(other, pcsContextFrame(t, peer.db)) {
		t.Fatal("tag/replay/deletion changed independent peer")
	}
}

func TestPCSTaggedClusterUsesOneNativePolicySnapshot(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	identities := core.NewIdentities(owner)
	allowed := pcsClusterTagPolicy("arn:aws:pcs:us-east-1:000000000000:cluster/*")
	denied := allowed
	denied.Statement = append(append(core.Statements(nil), allowed.Statement...), core.Statement{Effect: "Deny", Action: core.StringList{"pcs:TagResource"}, Resource: core.StringList{"*"}})
	if err := identities.Set("fixture", allowed); err != nil {
		t.Fatal(err)
	}
	capture := h.engine.cfg.AuthorizeSnapshot
	captures, checks := 0, 0
	replaced := false
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, name string) (func(string, string) string, error) {
		captures++
		decide, err := capture(ctx, name)
		if err != nil {
			return nil, err
		}
		return func(action, target string) string {
			checks++
			decision := decide(action, target)
			if action == "pcs:CreateCluster" && !replaced {
				replaced = true
				if err := identities.Set("fixture", denied); err != nil {
					t.Fatal(err)
				}
			}
			return decision
		}, nil
	}
	out := h.json1("pcs", "CreateCluster", pcsClusterTagInput("snapshot-pending"))
	expect(t, out, 200, "")
	if !replaced || captures != 1 || checks != 2 {
		t.Fatalf("mixed policy revisions: %v %d %d", replaced, captures, checks)
	}
	before := pcsContextFrame(t, h.db)
	expect(t, h.json1("pcs", "CreateCluster", pcsClusterTagInput("following-pending")), 403, "AccessDeniedException")
	if captures != 2 || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("following request ignored replacement or changed state")
	}
}

func TestPCSTaggedClusterUnavailableSnapshotAndUntaggedCompatibility(t *testing.T) {
	for _, mode := range []string{"missing", "empty", "error"} {
		t.Run(mode, func(t *testing.T) {
			owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
			if err := core.NewIdentities(owner).Set("fixture", pcsClusterTagPolicy("*")); err != nil {
				t.Fatal(err)
			}
			original := h.engine.cfg.AuthorizeSnapshot
			switch mode {
			case "missing":
				h.engine.cfg.AuthorizeSnapshot = nil
			case "empty":
				h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, nil }
			case "error":
				h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
					return nil, fmt.Errorf("policy snapshot unavailable")
				}
			}
			before := pcsContextFrame(t, h.db)
			expect(t, h.json1("pcs", "CreateCluster", pcsClusterTagInput("unavailable-tags")), 500, "InternalServerException")
			if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
				t.Fatal("unavailable policy changed state")
			}
			// Omitted tags retain the original primary-action-only contract even
			// when the new snapshot provider is unavailable.
			primaryOnly := pcsClusterTagPolicy("*")
			primaryOnly.Statement = append(primaryOnly.Statement[:1], primaryOnly.Statement[2:]...)
			if err := core.NewIdentities(owner).Set("fixture", primaryOnly); err != nil {
				t.Fatal(err)
			}
			for _, empty := range []bool{false, true} {
				input := pcsClusterTagInput(fmt.Sprintf("untagged-%v", empty))
				if empty {
					input["tags"] = map[string]any{}
				} else {
					delete(input, "tags")
				}
				beforeEmpty := pcsContextFrame(t, h.db)
				out := h.json1("pcs", "CreateCluster", input)
				if empty {
					expect(t, out, 400, "ValidationException")
					if !reflect.DeepEqual(beforeEmpty, pcsContextFrame(t, h.db)) {
						t.Fatal("invalid empty tag map changed state")
					}
					continue
				}
				expect(t, out, 200, "")
				expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": out.body["cluster"].(map[string]any)["id"]}), 200, "")
			}
			h.engine.cfg.AuthorizeSnapshot = original
			if err := core.NewIdentities(owner).Set("fixture", pcsClusterTagPolicy("*")); err != nil {
				t.Fatal(err)
			}
			repairedInput := pcsClusterTagInput("repaired-tags")
			delete(repairedInput, "clientToken")
			out := h.json1("pcs", "CreateCluster", repairedInput)
			expect(t, out, 200, "")
			expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": out.body["cluster"].(map[string]any)["id"]}), 200, "")
		})
	}
}

func TestPCSTaggedClusterRefusesDamagedReplayBeforeAdoption(t *testing.T) {
	for _, target := range []string{"arn:aws:pcs:ap-northeast-1:000000000000:cluster/pcs_abcdefghij", "arn:aws:pcs:us-east-1:000000000000:queue/pcs_abcdefghij"} {
		t.Run(target, func(t *testing.T) {
			owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
			identities := core.NewIdentities(owner)
			if err := identities.Set("fixture", pcsClusterTagPolicy("*")); err != nil {
				t.Fatal(err)
			}
			input := pcsClusterTagInput("receipt-pending")
			out := h.json1("pcs", "CreateCluster", input)
			expect(t, out, 200, "")
			cluster := out.body["cluster"].(map[string]any)
			arn := str(cluster["arn"])
			if _, err := h.db.Exec("UPDATE aws_catalog_idempotency SET arn=? WHERE service='pcs' AND operation='CreateCluster'", target); err != nil {
				t.Fatal(err)
			}
			before := pcsContextFrame(t, h.db)
			bad := h.json1("pcs", "CreateCluster", input)
			expect(t, bad, 500, "InternalServerException")
			if bad.body["cluster"] != nil || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
				t.Fatal("damaged receipt adopted or changed state")
			}
			if _, err := h.db.Exec("UPDATE aws_catalog_idempotency SET arn=? WHERE service='pcs' AND operation='CreateCluster'", arn); err != nil {
				t.Fatal(err)
			}
			expect(t, h.json1("pcs", "CreateCluster", input), 200, "")
		})
	}
	// A real damaged native policy must refuse without silently falling back to
	// the direct authorizer, and the repaired policy must allow a saved result.
	owner, h := pcsContextTeam(t, t.TempDir()+"/policy.sqlite")
	identities := core.NewIdentities(owner)
	policy := pcsClusterTagPolicy("*")
	if err := identities.Set("fixture", policy); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("UPDATE identity_policies SET document='{' WHERE name='fixture'"); err != nil {
		t.Fatal(err)
	}
	before := pcsContextFrame(t, h.db)
	expect(t, h.json1("pcs", "CreateCluster", pcsClusterTagInput("policy-pending")), 500, "InternalServerException")
	if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) {
		t.Fatal("damaged policy became a tagged write")
	}
	if err := identities.Set("fixture", policy); err != nil {
		t.Fatal(err)
	}
	expect(t, h.json1("pcs", "CreateCluster", pcsClusterTagInput("policy-pending")), 200, "")
}

func TestPCSTaggedClusterPhysicalWriteFailureAndRepair(t *testing.T) {
	for _, mode := range []string{"abort", "remove-row", "rewrite-tags", "mutate-existing", "remove-token", "readback", "commit", "zero-sequence", "overflow-sequence"} {
		t.Run(mode, func(t *testing.T) {
			owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
			peerHost, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
			identities := core.NewIdentities(owner)
			if err := identities.Set("fixture", pcsClusterTagPolicy("*")); err != nil {
				t.Fatal(err)
			}
			pcsContextGrant(t, peerHost)
			retained := pcsClusterTagInput("saved-owner")
			delete(retained, "tags")
			expect(t, h.json1("pcs", "CreateCluster", retained), 200, "")
			seed := pcsClusterTagInput("saved-peer")
			delete(seed, "tags")
			expect(t, peer.json1("pcs", "CreateCluster", seed), 200, "")
			var repairedSequence int64
			if err := h.db.QueryRow("SELECT next FROM aws_catalog_sequence WHERE id=1").Scan(&repairedSequence); err != nil {
				t.Fatal(err)
			}
			if mode == "zero-sequence" {
				if _, err := h.db.Exec("UPDATE aws_catalog_sequence SET next=0"); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "overflow-sequence" {
				if _, err := h.db.Exec("UPDATE aws_catalog_sequence SET next=9223372036854775807"); err != nil {
					t.Fatal(err)
				}
			}
			before, other := pcsContextFrame(t, h.db), pcsContextFrame(t, peer.db)
			staged, hits, readHits, commitHits := false, 0, 0, 0
			conn, err := h.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = conn.Raw(func(raw any) error {
				c := raw.(sqlitedriver.Conn).Raw()
				if err := c.CreateFunction("observe_tagged_row", 3, 0, func(result sqlite3.Context, args ...sqlite3.Value) {
					var tags map[string]string
					e := json.Unmarshal([]byte(args[1].Text()), &tags)
					hits++
					staged = args[0].Text() != "" && e == nil && tags["team"] == "blue" && args[2].Int64() == 1
					result.ResultNull()
				}); err != nil {
					return err
				}
				return c.SetAuthorizer(func(action sqlite3.AuthorizerActionCode, table, field, _, _ string) sqlite3.AuthorizerReturnCode {
					if staged && mode == "readback" && action == sqlite3.AUTH_READ && table == "aws_catalog_resources" && field == "document" {
						readHits++
						if readHits == 2 {
							return sqlite3.AUTH_DENY
						}
					}
					if staged && mode == "commit" && action == sqlite3.AUTH_TRANSACTION && table == "COMMIT" {
						commitHits++
						return sqlite3.AUTH_DENY
					}
					return sqlite3.AUTH_OK
				})
			})
			action := ""
			switch mode {
			case "abort":
				action = "SELECT RAISE(ABORT,'fixture tagged write abort');"
			case "remove-row":
				action = "DELETE FROM aws_catalog_resources WHERE service=NEW.service AND region=NEW.region AND kind=NEW.kind AND parent=NEW.parent AND id=NEW.id;"
			case "rewrite-tags":
				action = `UPDATE aws_catalog_resources SET tags='{"team":"altered"}' WHERE arn=NEW.arn;`
			case "mutate-existing":
				action = `UPDATE aws_catalog_resources SET tags='{"team":"altered"}' WHERE service='pcs' AND kind='cluster' AND name='saved-owner';`
			}
			if err == nil {
				_, err = conn.ExecContext(t.Context(), `CREATE TEMP TRIGGER tagged_observer AFTER INSERT ON aws_catalog_resources WHEN NEW.service='pcs' AND NEW.kind='cluster' AND NEW.name='failed-tags' BEGIN
   SELECT observe_tagged_row(NEW.id,NEW.tags,(SELECT count(*) FROM aws_catalog_resources WHERE arn=NEW.arn)); `+action+` END`)
			}
			if err == nil && mode == "remove-token" {
				_, err = conn.ExecContext(t.Context(), `CREATE TEMP TRIGGER tagged_token_removal AFTER INSERT ON aws_catalog_idempotency WHEN NEW.service='pcs' AND NEW.operation='CreateCluster' BEGIN DELETE FROM aws_catalog_idempotency WHERE service=NEW.service AND region=NEW.region AND operation=NEW.operation AND token=NEW.token; END`)
			}
			conn.Close()
			if err != nil {
				t.Fatal(err)
			}
			got := h.json1("pcs", "CreateCluster", pcsClusterTagInput("failed-tags"))
			expect(t, got, 500, "InternalServerException")
			if !staged || hits != 1 || mode == "readback" && readHits != 2 || mode == "commit" && commitHits != 1 {
				t.Fatalf("fault did not reach intended physical stage: %v %d %d %d", staged, hits, readHits, commitHits)
			}
			conn, err = h.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = conn.Raw(func(raw any) error { return raw.(sqlitedriver.Conn).Raw().SetAuthorizer(nil) })
			if err == nil {
				_, err = conn.ExecContext(t.Context(), "DROP TRIGGER tagged_observer")
			}
			if err == nil && mode == "remove-token" {
				_, err = conn.ExecContext(t.Context(), "DROP TRIGGER tagged_token_removal")
			}
			conn.Close()
			if err != nil {
				t.Fatal(err)
			}
			if got.body["cluster"] != nil || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(other, pcsContextFrame(t, peer.db)) {
				t.Fatal("failed tagged creation changed physical owner/peer frame")
			}
			if mode == "zero-sequence" || mode == "overflow-sequence" {
				if _, err := h.db.Exec("UPDATE aws_catalog_sequence SET next=?", repairedSequence); err != nil {
					t.Fatal(err)
				}
			}
			input := pcsClusterTagInput("failed-tags")
			repaired := h.json1("pcs", "CreateCluster", input)
			expect(t, repaired, 200, "")
			cluster := repaired.body["cluster"].(map[string]any)
			fresh := h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": cluster["id"]})
			expect(t, fresh, 200, "")
			if !reflect.DeepEqual(fresh.body, repaired.body) {
				t.Fatal("repair did not persist actual returned cluster")
			}
			tags := h.json1("pcs", "ListTagsForResource", map[string]any{"resourceArn": cluster["arn"]})
			expect(t, tags, 200, "")
			if !reflect.DeepEqual(tags.body["tags"], map[string]any{"team": "blue"}) {
				t.Fatal("repair did not persist requested tags")
			}
			expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": cluster["id"]}), 200, "")
			if !reflect.DeepEqual(other, pcsContextFrame(t, peer.db)) {
				t.Fatal("repair/cleanup changed peer")
			}
		})
	}
}

func TestPCSTaggedClusterRealStagedCancellationAndDeadline(t *testing.T) {
	for _, phase := range []string{"resource", "token"} {
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(phase+"/"+cause.Error(), func(t *testing.T) {
				path := t.TempDir() + "/owner.sqlite"
				owner, h := pcsContextTeam(t, path)
				peerHost, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
				if err := core.NewIdentities(owner).Set("fixture", pcsClusterTagPolicy("*")); err != nil {
					t.Fatal(err)
				}
				pcsContextGrant(t, peerHost)
				for _, team := range []*harness{h, peer} {
					seed := pcsClusterTagInput("retained-pending")
					delete(seed, "tags")
					expect(t, team.json1("pcs", "CreateCluster", seed), 200, "")
				}
				before, other := pcsContextFrame(t, h.db), pcsContextFrame(t, peer.db)
				var ctx context.Context
				var stop context.CancelFunc
				staged, active, hits := false, false, 0
				conn, err := h.db.Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				err = conn.Raw(func(raw any) error {
					return raw.(sqlitedriver.Conn).Raw().CreateFunction("interrupt_tagged_stage", 3, 0, func(result sqlite3.Context, args ...sqlite3.Value) {
						hits++
						active = ctx.Err() == nil
						staged = strings.HasPrefix(args[0].Text(), "arn:aws:pcs:us-east-1:000000000000:cluster/pcs_") && args[1].Int64() == 1 && args[2].Int64() == 1
						if cause == context.Canceled {
							stop()
						}
						<-ctx.Done()
						result.ResultNull()
					})
				})
				if err == nil {
					if phase == "resource" {
						_, err = conn.ExecContext(t.Context(), `CREATE TEMP TRIGGER tagged_interrupt AFTER INSERT ON aws_catalog_resources WHEN NEW.service='pcs' AND NEW.kind='cluster' AND NEW.name='interrupted-tags' BEGIN
     SELECT interrupt_tagged_stage(NEW.arn,(SELECT count(*) FROM aws_catalog_resources WHERE arn=NEW.arn),CASE WHEN json_extract(NEW.tags,'$.team')='blue' AND NEW.generation=1 THEN 1 ELSE 0 END); END`)
					} else {
						_, err = conn.ExecContext(t.Context(), `CREATE TEMP TRIGGER tagged_interrupt AFTER INSERT ON aws_catalog_idempotency WHEN NEW.service='pcs' AND NEW.operation='CreateCluster' AND NEW.token='tagged-interrupted-tags' BEGIN
     SELECT interrupt_tagged_stage(NEW.arn,(SELECT count(*) FROM aws_catalog_resources WHERE arn=NEW.arn AND json_extract(tags,'$.team')='blue'),(SELECT count(*) FROM aws_catalog_idempotency WHERE service=NEW.service AND region=NEW.region AND operation=NEW.operation AND token=NEW.token)); END`)
					}
				}
				conn.Close()
				if err != nil {
					t.Fatal(err)
				}
				if cause == context.Canceled {
					ctx, stop = context.WithCancel(t.Context())
				} else {
					ctx, stop = context.WithTimeout(t.Context(), time.Second)
				}
				defer stop()
				input := pcsClusterTagInput("interrupted-tags")
				data, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequestWithContext(ctx, "POST", "/", bytes.NewReader(data))
				req.Header.Set("X-Amz-Target", h.binding("pcs").model.Metadata.TargetPrefix+".CreateCluster")
				req.Header.Set("Content-Type", "application/x-amz-json-1.0")
				sign(req, "pcs", "us-east-1")
				started := time.Now()
				got := h.do(req)
				if !staged || !active || hits != 1 || !errors.Is(ctx.Err(), cause) {
					t.Fatalf("did not interrupt actual active staged %s: %v %v %d %v", phase, staged, active, hits, ctx.Err())
				}
				if cause == context.DeadlineExceeded && time.Since(started) < 900*time.Millisecond {
					t.Fatal("deadline did not genuinely elapse")
				}
				if got.status < 400 || got.body["cluster"] != nil {
					t.Fatal("interrupted tagged write acknowledged a resource")
				}
				if err := owner.Close(); err != nil {
					t.Fatal(err)
				}
				_, resumed := pcsContextTeam(t, path)
				if !reflect.DeepEqual(before, pcsContextFrame(t, resumed.db)) || !reflect.DeepEqual(other, pcsContextFrame(t, peer.db)) {
					t.Fatal("staged interruption changed reopened owner/peer frame")
				}
				repaired := resumed.json1("pcs", "CreateCluster", input)
				expect(t, repaired, 200, "")
				cluster := repaired.body["cluster"].(map[string]any)
				tags := resumed.json1("pcs", "ListTagsForResource", map[string]any{"resourceArn": cluster["arn"]})
				expect(t, tags, 200, "")
				if !reflect.DeepEqual(tags.body["tags"], map[string]any{"team": "blue"}) {
					t.Fatal("fresh retry did not persist actual tags")
				}
				expect(t, resumed.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": cluster["id"]}), 200, "")
				if !reflect.DeepEqual(other, pcsContextFrame(t, peer.db)) {
					t.Fatal("repaired retry changed peer")
				}
			})
		}
	}
}

func TestPCSTaggedClusterRejectsCrossLinkedReceipt(t *testing.T) {
	owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
	peerOwner, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
	for _, store := range []*core.Store{owner, peerOwner} {
		if err := core.NewIdentities(store).Set("fixture", pcsClusterTagPolicy("*")); err != nil {
			t.Fatal(err)
		}
	}
	peerOut := peer.json1("pcs", "CreateCluster", pcsClusterTagInput("receipt-peer"))
	expect(t, peerOut, 200, "")
	peerBefore := pcsContextFrame(t, peer.db)
	input := pcsClusterTagInput("receipt-original")
	original := h.json1("pcs", "CreateCluster", input)
	expect(t, original, 200, "")
	other := h.json1("pcs", "CreateCluster", pcsClusterTagInput("receipt-other"))
	expect(t, other, 200, "")
	originalCluster := original.body["cluster"].(map[string]any)
	otherCluster := other.body["cluster"].(map[string]any)
	if _, err := h.db.Exec("UPDATE aws_catalog_idempotency SET arn=? WHERE service='pcs' AND operation='CreateCluster' AND token=?", otherCluster["arn"], input["clientToken"]); err != nil {
		t.Fatal(err)
	}
	before := pcsContextFrame(t, h.db)
	bad := h.json1("pcs", "CreateCluster", input)
	expect(t, bad, 500, "InternalServerException")
	if bad.body["cluster"] != nil || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerBefore, pcsContextFrame(t, peer.db)) {
		t.Fatal("cross-linked canonical receipt acknowledged or changed state")
	}
	if _, err := h.db.Exec("UPDATE aws_catalog_idempotency SET arn=? WHERE service='pcs' AND operation='CreateCluster' AND token=?", originalCluster["arn"], input["clientToken"]); err != nil {
		t.Fatal(err)
	}
	for _, damage := range []string{"name", "document"} {
		var savedName, savedDocument string
		if err := h.db.QueryRow("SELECT name,document FROM aws_catalog_resources WHERE arn=?", originalCluster["arn"]).Scan(&savedName, &savedDocument); err != nil {
			t.Fatal(err)
		}
		name, document := savedName, savedDocument
		if damage == "name" {
			name = "unrelated-name"
		} else {
			var value map[string]any
			if err := json.Unmarshal([]byte(document), &value); err != nil {
				t.Fatal(err)
			}
			value["name"] = "unrelated-name"
			encoded, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			document = string(encoded)
		}
		if _, err := h.db.Exec("UPDATE aws_catalog_resources SET name=?,document=? WHERE arn=?", name, document, originalCluster["arn"]); err != nil {
			t.Fatal(err)
		}
		before = pcsContextFrame(t, h.db)
		bad = h.json1("pcs", "CreateCluster", input)
		expect(t, bad, 500, "InternalServerException")
		if bad.body["cluster"] != nil || !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerBefore, pcsContextFrame(t, peer.db)) {
			t.Fatal("damaged immutable receipt name acknowledged or changed state")
		}
		if _, err := h.db.Exec("UPDATE aws_catalog_resources SET name=?,document=? WHERE arn=?", savedName, savedDocument, originalCluster["arn"]); err != nil {
			t.Fatal(err)
		}
	}
	// Mutable tag edits do not invalidate the immutable create identity.
	expect(t, h.json1("pcs", "TagResource", map[string]any{"resourceArn": originalCluster["arn"], "tags": map[string]any{"later": "green"}}), 200, "")
	repaired := h.json1("pcs", "CreateCluster", input)
	expect(t, repaired, 200, "")
	if !reflect.DeepEqual(original.body, repaired.body) || !reflect.DeepEqual(peerBefore, pcsContextFrame(t, peer.db)) {
		t.Fatal("repaired receipt did not return its original cluster")
	}
	for _, cluster := range []map[string]any{originalCluster, otherCluster} {
		expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": cluster["id"]}), 200, "")
	}
	expect(t, peer.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": peerOut.body["cluster"].(map[string]any)["id"]}), 200, "")
}
